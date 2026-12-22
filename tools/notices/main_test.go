package main

import (
	"bytes"
	"os"
	"testing"
)

// TestNoticesAreCurrent protects the license obligations of the release archives: THIRD_PARTY_NOTICES must hold the license of every module the release binaries link, so a new or upgraded dependency without its notice fails here until the file is generated again.
func TestNoticesAreCurrent(t *testing.T) {
	want, err := Notices()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("../../THIRD_PARTY_NOTICES")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("THIRD_PARTY_NOTICES is out of date; run: go run ./tools/notices")
	}
}
