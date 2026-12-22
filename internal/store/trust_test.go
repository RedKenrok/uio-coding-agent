package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestSettingsTrustFollowsContent protects trust in project settings files: it holds only for the content hash the user confirmed, a new confirmation replaces the hash, and removing trust in a directory also forgets the settings files below it, so trusting the directory again shows them again.
func TestSettingsTrustFollowsContent(t *testing.T) {
	ctx := context.Background()
	directory := privateDirectory(t)
	conversationStore, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conversationStore.Close() }()
	project := filepath.Join(directory, "project")
	settings := filepath.Join(project, "sub", ".agents", "uio.toml")
	if err = os.MkdirAll(filepath.Dir(settings), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(settings, nil, 0600); err != nil {
		t.Fatal(err)
	}
	check := func(hash string, want bool) {
		t.Helper()
		if trusted, err := conversationStore.TrustedSettings(ctx, settings, hash); err != nil || trusted != want {
			t.Fatal(hash, trusted, err)
		}
	}
	check("first", false)
	if err = conversationStore.TrustSettings(ctx, settings, "first"); err != nil {
		t.Fatal(err)
	}
	check("first", true)
	check("second", false)
	if err = conversationStore.TrustSettings(ctx, settings, "second"); err != nil {
		t.Fatal(err)
	}
	check("first", false)
	check("second", true)
	if err = conversationStore.Untrust(ctx, project+"-other"); err != nil {
		t.Fatal(err)
	}
	check("second", true)
	if err = conversationStore.Untrust(ctx, project); err != nil {
		t.Fatal(err)
	}
	check("second", false)
}
