package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// diskWrites counts what one invocation did to one kind of file, as the library in tools/write-trace saw it.
type diskWrites struct {
	// File is the path below the benchmark folder, in which every name that differs between invocations is replaced by *.
	File    string `json:"file"`
	Writes  int    `json:"writes"`
	Bytes   int64  `json:"bytes"`
	Flushes int    `json:"flushes"`
	// Commits counts the transactions that SQLite wrote to this write-ahead log.
	Commits int `json:"commits"`
	// DriveFlushes counts the flushes that reach into the drive: F_FULLFSYNC empties its cache, and F_BARRIERFSYNC keeps the order of its writes.
	DriveFlushes int `json:"drive_flushes"`
	// Changes counts files, folders and links that were created, renamed, resized or removed.
	Changes int `json:"changes"`
}

// changingName matches the parts of a path that differ between invocations: identifiers of uio, hashes, and the random ends of the temporary names of Git.
var changingName = regexp.MustCompile(`\b[0-9a-z]{26}\b|\b[0-9a-f]{8}\b|[0-9a-f]{12,}|(tmp_objdir-[a-z]+-|tmp_[a-z]+_)[0-9A-Za-z]{6}\b`)

// objectName matches an object in a Git store, whose folder is the start of its hash.
var objectName = regexp.MustCompile(`/objects/[0-9a-f]{2}(?:/.*)?$`)

// readWriteTrace sums the lines of a trace for each kind of file. An invocation that changes nothing leaves an empty trace. Paths outside root keep their full path, because such a write is a surprise.
func readWriteTrace(path, root string) ([]diskWrites, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if resolved, resolveErr := filepath.EvalSymlinks(root); resolveErr == nil {
		root = resolved
	}
	byFile := map[string]*diskWrites{}
	for line := range strings.Lines(string(content)) {
		line = strings.TrimSuffix(line, "\n")
		fields := strings.SplitN(line, "\t", 5)
		if len(fields) != 5 {
			return nil, fmt.Errorf("unreadable line in the write trace: %q", line)
		}
		bytes, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(fields[4], "/private")
		name = strings.TrimPrefix(name, strings.TrimPrefix(root, "/private")+"/")
		name = changingName.ReplaceAllString(objectName.ReplaceAllString(name, "/objects/*"), "${1}*")
		entry := byFile[name]
		if entry == nil {
			entry = &diskWrites{File: name}
			byFile[name] = entry
		}
		switch fields[2] {
		case "write":
			entry.Writes++
			entry.Bytes += bytes
		case "commit":
			entry.Commits++
		case "fsync":
			entry.Flushes++
		case "fullfsync", "barrierfsync":
			entry.DriveFlushes++
		default:
			entry.Changes++
		}
	}
	rows := make([]diskWrites, 0, len(byFile))
	for _, entry := range byFile {
		rows = append(rows, *entry)
	}
	slices.SortFunc(rows, func(left, right diskWrites) int {
		if left.Bytes != right.Bytes {
			return int(right.Bytes - left.Bytes)
		}
		return strings.Compare(left.File, right.File)
	})
	return rows, nil
}

// summarizeWrites returns the measured sample of one binary with the median number of written bytes. A whole sample keeps the numbers of its files consistent with each other.
func summarizeWrites(rows []sample, binary int) []diskWrites {
	var measured []sample
	for _, row := range rows {
		if row.Binary == binary && !row.Warmup && row.Exit == row.ExpectedExit && row.DiskWrites != nil {
			measured = append(measured, row)
		}
	}
	if len(measured) == 0 {
		return nil
	}
	total := func(row sample) (bytes int64) {
		for _, entry := range row.DiskWrites {
			bytes += entry.Bytes
		}
		return bytes
	}
	slices.SortFunc(measured, func(left, right sample) int { return int(total(left) - total(right)) })
	return measured[len(measured)/2].DiskWrites
}

// printWrites prints one line per kind of file.
func printWrites(writer io.Writer, rows []diskWrites) {
	for _, row := range rows {
		_, _ = fmt.Fprintf(writer, "  disk file=%s writes=%d bytes=%d commits=%d flushes=%d drive_flushes=%d changes=%d\n", row.File, row.Writes, row.Bytes, row.Commits, row.Flushes, row.DriveFlushes, row.Changes)
	}
}
