package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestSigningGateRequiresAcceptance runs the notarisation script with mocked Apple tools and checks that Gatekeeper assessment only happens after Apple reports "Accepted", so a rejected submission can never pass as signed.
func TestSigningGateRequiresAcceptance(t *testing.T) {
	script, err := filepath.Abs("../notarize.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"Accepted", "Invalid"} {
		t.Run(status, func(t *testing.T) {
			root := t.TempDir()
			mocks := filepath.Join(root, "commands")
			if err := os.Mkdir(mocks, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(root, "dist"), 0755); err != nil {
				t.Fatal(err)
			}
			for name, body := range map[string]string{
				"codesign": "echo codesign >> \"$UIO_MOCK_LOG\"",
				"ditto":    "echo ditto >> \"$UIO_MOCK_LOG\"",
				"xcrun":    "echo xcrun >> \"$UIO_MOCK_LOG\"; printf '{\"status\":\"%s\"}' \"$UIO_MOCK_STATUS\"",
				"plutil":   "printf '%s' \"$UIO_MOCK_STATUS\"",
				"spctl":    "echo spctl >> \"$UIO_MOCK_LOG\"",
			} {
				if err := os.WriteFile(filepath.Join(mocks, name), []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			command := exec.Command("sh", script)
			command.Dir = root
			command.Env = append(os.Environ(), "PATH="+mocks+":"+os.Getenv("PATH"), "UIO_SIGN_IDENTITY=Developer ID Application: Fixture (TEST)", "UIO_NOTARY_PROFILE=fixture", "UIO_MOCK_LOG="+filepath.Join(root, "calls"), "UIO_MOCK_STATUS="+status)
			out, err := command.CombinedOutput()
			if status == "Accepted" && err != nil {
				t.Fatal(string(out), err)
			}
			if status == "Invalid" && err == nil {
				t.Fatal("rejected notarisation passed")
			}
			log, _ := os.ReadFile(filepath.Join(root, "calls"))
			if strings.Contains(string(log), "spctl") != (status == "Accepted") {
				t.Fatal("assessment did not follow acceptance", string(log))
			}
		})
	}
}
