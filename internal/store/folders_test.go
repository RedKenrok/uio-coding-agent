package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

// TestSandboxFoldersOutliveReads protects the record of what commands could change: a folder is stored once, a known one writes nothing, and a read-only connection to a database from before the record reads an empty list instead of failing.
func TestSandboxFoldersOutliveReads(t *testing.T) {
	ctx := context.Background()
	directory := privateDirectory(t)
	opened, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = opened.Close() }()
	changes := func() int {
		var count int
		if err := opened.DB.QueryRow(`SELECT total_changes()`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if err = opened.RecordSandboxFolders(ctx, []string{"/a", "/b"}); err != nil {
		t.Fatal(err)
	}
	before := changes()
	if err = opened.RecordSandboxFolders(ctx, []string{"/b", "/a"}); err != nil || changes() != before {
		t.Fatal("known folders were written again", err)
	}
	if err = opened.ForgetSandboxFolders(ctx, []string{"/a"}); err != nil {
		t.Fatal(err)
	}
	if folders, err := opened.SandboxFolders(ctx); err != nil || !slices.Equal(folders, []string{"/b"}) {
		t.Fatal(folders, err)
	}
	if _, err = opened.DB.Exec(`DROP TABLE sandbox_folders`); err != nil {
		t.Fatal(err)
	}
	older, err := OpenRead(ctx, filepath.Clean(directory), testOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = older.Close() }()
	if folders, err := older.SandboxFolders(ctx); err != nil || len(folders) != 0 {
		t.Fatal(folders, err)
	}
}
