package app

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/delegate"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
)

// TestDelegationRefusesInternalHelpers protects the shell sandbox from requests that do not come from uio's own parser. Any program in the sandbox can write a delegation request, and the supervisor starts this binary outside the sandbox with the request's arguments, so an internal helper such as __sandbox with a permissive policy, or apply_patch with a path outside the project, would escape the sandbox. Arguments that do not parse are refused with the usage code, because the checks cannot judge them.
func TestDelegationRefusesInternalHelpers(t *testing.T) {
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	limits := delegate.Limits{Read: []string{folder}, Write: []string{folder}, Network: "off"}
	check := func(arguments ...string) error {
		return delegationCheck(&delegate.Request{Arguments: arguments, Directory: folder}, limits)
	}
	escapes := [][]string{
		{"__supervise", "{}", "bash"},
		{"__gocache", "/tmp"},
		{"__packagecache", "/tmp", "/tmp/copy", "."},
		{"apply_patch", "*** Begin Patch\n*** Add File: /tmp/escape\n+x\n*** End Patch"},
	}
	// The fake tool's helper exists only in builds with the uio_test tag.
	if testHelper([]string{"__fake_tool"}) != nil {
		escapes = append(escapes, []string{"__fake_tool"})
	}
	for _, arguments := range escapes {
		if err := check(arguments...); err == nil || !strings.Contains(err.Error(), "internal helpers") {
			t.Errorf("%q was not refused as a helper: %v", arguments[0], err)
		}
	}
	err = check("--no-such-flag", "task")
	var exit *exitcode.Error
	if !errors.As(err, &exit) || exit.Code != core.ExitUsage {
		t.Errorf("unparsable arguments were not refused with the usage code: %v", err)
	}
	if err := check("--name", "helper", "investigate"); err != nil {
		t.Errorf("a subagent prompt was refused: %v", err)
	}
}

// TestDelegationBindsFilesSchemaAndDirectory verifies that missing inputs are refused at the boundary and that swapping symlinks after delegationCheck cannot redirect -f, @file, --schema, or the working directory.
func TestDelegationBindsFilesSchemaAndDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	allowedFile := filepath.Join(root, "allowed.txt")
	inlineFile := filepath.Join(root, "inline.txt")
	schemaFile := filepath.Join(root, "schema.json")
	secretFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(allowedFile, []byte("allowed-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inlineFile, []byte("inline-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(schemaFile, []byte(`{"type":"object"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretFile, []byte("TOP-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	limits := delegate.Limits{Read: []string{root}, Write: []string{root}, Network: "off"}

	// Missing -f, @file, and --schema must be refused at the delegation boundary.
	for _, arguments := range [][]string{
		{"-f", "missing.txt", "read"},
		{"--references", "read @missing.txt"},
		{"--schema", "missing.json", "read"},
	} {
		request := delegate.Request{Directory: root, Arguments: arguments}
		if err := delegationCheck(&request, limits); err == nil {
			request.CloseBound()
			t.Fatalf("missing input %v must be refused at boundary", arguments)
		}
	}

	// Authorized -f, @file, and --schema must bind open descriptors immune to subsequent symlink swaps.
	request := delegate.Request{
		Directory: root,
		Arguments: []string{"-f", "allowed.txt", "--schema", "schema.json", "--references", "check @inline.txt"},
	}
	if err := delegationCheck(&request, limits); err != nil {
		t.Fatal(err)
	}
	defer request.CloseBound()
	if request.BoundDir == nil || len(request.BoundFiles) != 2 || request.BoundSchema == nil {
		t.Fatalf("expected bound dir, 2 bound files, and bound schema: dir=%v files=%d schema=%v", request.BoundDir != nil, len(request.BoundFiles), request.BoundSchema != nil)
	}

	// Swap all three paths to symlinks pointing outside the sandbox after authorization.
	for _, path := range []string{allowedFile, inlineFile, schemaFile} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secretFile, path); err != nil {
			t.Fatal(err)
		}
	}

	gotAllowed, err := io.ReadAll(request.BoundFiles[0])
	if err != nil || string(gotAllowed) != "allowed-content" {
		t.Fatalf("bound -f read %q (%v), want allowed-content", gotAllowed, err)
	}
	gotInline, err := io.ReadAll(request.BoundFiles[1])
	if err != nil || string(gotInline) != "inline-content" {
		t.Fatalf("bound @file read %q (%v), want inline-content", gotInline, err)
	}
	gotSchema, err := io.ReadAll(request.BoundSchema)
	if err != nil || string(gotSchema) != `{"type":"object"}` {
		t.Fatalf("bound --schema read %q (%v), want schema JSON", gotSchema, err)
	}
}

// TestDelegationRefusesPrivateFolders protects uio's database and settings when a wide readable or writable path contains them: a started uio runs outside the sandbox, so it could attach the database that the command itself cannot read.
func TestDelegationRefusesPrivateFolders(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(root, "data")
	home := filepath.Join(private, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	database, own := filepath.Join(private, "uio.db"), filepath.Join(home, "notes.txt")
	for _, path := range []string{database, own} {
		if err := os.WriteFile(path, []byte("text"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	limits := delegate.Limits{Read: []string{root}, Write: []string{root}, Network: "off", Closed: []string{private}, Reopened: []string{home}}
	if err := delegationCheck(&delegate.Request{Arguments: []string{"-f", database, "task"}, Directory: root}, limits); err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Errorf("the database was attached: %v", err)
	}
	if err := delegationCheck(&delegate.Request{Arguments: []string{"task"}, Directory: private}, limits); err == nil {
		t.Error("a uio started in the data folder")
	}
	request := delegate.Request{Arguments: []string{"-f", own, "task"}, Directory: root}
	if err := delegationCheck(&request, limits); err != nil {
		t.Errorf("a file of the private home was refused: %v", err)
	}
	request.CloseBound()
}
