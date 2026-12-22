package usecase

import (
	"fmt"
	"io/fs"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// permissionChange describes a change of permission bits between two sides of a file, or returns nil when the bits are the same or either side is unknown. Zero means unknown: a missing file, a link, or a record without permissions.
func permissionChange(beforeMode, afterMode string, before, after fs.FileMode) *store.PermissionChange {
	if before == 0 || after == 0 || before == after {
		return nil
	}
	// A patch encodes 100644 and 100755 only, so it holds the whole change only when both sides use exactly those bits.
	exact := func(mode string, permission fs.FileMode) bool {
		return mode == "100644" && permission == 0o644 || mode == "100755" && permission == 0o755
	}
	return &store.PermissionChange{
		Before:  fmt.Sprintf("%04o", uint32(before)),
		After:   fmt.Sprintf("%04o", uint32(after)),
		InPatch: beforeMode != afterMode && exact(beforeMode, before) && exact(afterMode, after),
	}
}

// recordedPermission returns the permission bits of one recorded side of a change, or zero when they are unknown.
func recordedPermission(record *store.PathRecord) fs.FileMode {
	if record == nil {
		return 0
	}
	return fs.FileMode(record.Perm) & fs.ModePerm
}

// recordedMode returns the Git mode of one recorded side of a change, or empty when it is unknown.
func recordedMode(record *store.PathRecord) string {
	if record == nil {
		return ""
	}
	return record.Mode
}

// nameList is the --name-only text of a diff. It comes from the selected changes rather than from Git, because Git does not see a change of permission bits that keeps the executable bit.
func nameList(files []store.FileChange) string {
	var text strings.Builder
	for _, file := range files {
		text.WriteString(snapshot.QuoteName(file.Path) + "\n")
	}
	return text.String()
}

// nameListNull is the --name-only -z text of a diff: raw unquoted path bytes followed by a NUL byte for each changed file.
func nameListNull(files []store.FileChange) string {
	var text strings.Builder
	for _, file := range files {
		text.WriteString(file.Path)
		text.WriteByte(0)
	}
	return text.String()
}

// uncertaintyWarnings turns the reasons of a store.RestoreAssessment into sentences for people. detailed says the report lists the overlapping runs itself, so the general overlap sentence is left out.
func uncertaintyWarnings(reasons []string, detailed bool) []string {
	var warnings []string
	for _, reason := range reasons {
		switch reason {
		case store.ReasonOverlappingRun:
			if !detailed {
				warnings = append(warnings, "another conversation ran in this project at the same time, so the snapshots can include its work")
			}
		case store.ReasonOverlapExpired:
			warnings = append(warnings, "another conversation ran in this project at the same time; its record has since been deleted, but the snapshots can still include its work")
		case store.ReasonRecovered:
			warnings = append(warnings, "recovery took the final snapshot after the run stopped, so it can include later work")
		}
	}
	return warnings
}

// notePermissions tells a person on stderr about permission changes that the patch on stdout leaves out, so stdout stays a patch that git apply accepts.
func notePermissions(presentation *output.Presentation, format string, files []store.FileChange) {
	if format != snapshot.FormatPatch {
		return
	}
	for _, file := range files {
		if file.Permissions != nil && !file.Permissions.InPatch {
			_ = presentation.Line(output.Metadata, fmt.Sprintf("uio: the patch does not show that the permissions of %s changed from %s to %s", file.Path, file.Permissions.Before, file.Permissions.After))
		}
	}
}
