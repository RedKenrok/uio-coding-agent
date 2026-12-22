package models

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
)

// writeConfig writes a settings file, creating its folder.
func writeConfig(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

// loadPaths loads settings files and resolves their catalog, as a command does.
func loadPaths(path, project string) (Catalog, error) {
	loaded, err := config.LoadPaths(path, project)
	if err != nil {
		return Catalog{Loaded: loaded}, err
	}
	return Load(loaded)
}

// embeddedCatalog is the catalog of the default settings, without settings files or downloaded listings.
func embeddedCatalog(t testing.TB) Catalog {
	t.Helper()
	catalog, err := Load(config.Loaded{Settings: config.Defaults()})
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}
