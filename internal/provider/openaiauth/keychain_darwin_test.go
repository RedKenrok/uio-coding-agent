//go:build darwin

package openaiauth

import (
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// testAccount is the Keychain account the tests in this file store their items under.
const testAccount = "test"

// temporaryKeychain creates an unlocked keychain file that only this test uses, so the real security tool runs without touching the login Keychain.
func temporaryKeychain(t *testing.T) macOSKeychain {
	t.Helper()
	// A test's own temporary folder has a long name, which would use up part of the line that security reads.
	directory, err := os.MkdirTemp("/tmp", "uio")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	path := filepath.Join(directory, "test.keychain-db")
	if output, err := exec.Command("/usr/bin/security", "create-keychain", "-p", "test", path).CombinedOutput(); err != nil {
		t.Fatalf("create keychain: %v: %s", err, output)
	}
	t.Cleanup(func() { _ = exec.Command("/usr/bin/security", "delete-keychain", path).Run() })
	return macOSKeychain{file: path}
}

// longestValue returns the longest JSON object whose command line still fits securityLineLimit.
func longestValue(keychain macOSKeychain) []byte {
	overhead := len(strings.Join(keychain.arguments("add-generic-password", "-U", "-s", keychainService, "-a", testAccount, "-X", ""), " ")) + 1
	size := (securityLineLimit - overhead) / hex.EncodedLen(1)
	return []byte(`{"a":"` + strings.Repeat("a", size-len(`{"a":""}`)) + `"}`)
}

// TestKeychainStoresTheLongestValue protects the length limit: the longest value that fits comes back whole.
func TestKeychainStoresTheLongestValue(t *testing.T) {
	keychain := temporaryKeychain(t)
	value := longestValue(keychain)
	if err := keychain.Write(testAccount, value); err != nil {
		t.Fatal(err)
	}
	got, err := keychain.Read(testAccount)
	if err != nil || string(got) != string(value) {
		t.Fatalf("read %d of %d bytes: %v", len(got), len(value), err)
	}
}

// TestKeychainRefusesATooLongValue protects the fallback to credentials.json: a value that does not fit is not stored, and the older item it would have replaced is gone, because Read would prefer it.
func TestKeychainRefusesATooLongValue(t *testing.T) {
	keychain := temporaryKeychain(t)
	if err := keychain.Write(testAccount, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := keychain.Write(testAccount, append(longestValue(keychain), ' ')); !errors.Is(err, errKeychainUnavailable) {
		t.Fatal(err)
	}
	if exists, err := keychain.Exists(testAccount); exists || err != nil {
		t.Fatal("the outdated item is still in the Keychain")
	}
}

// TestKeychainReportsADamagedValueAsUnavailable protects installations that hold a cut-off item, both when security prints it as text and when it prints non-ASCII bytes as hex.
func TestKeychainReportsADamagedValueAsUnavailable(t *testing.T) {
	for name, value := range map[string]string{"text": `{"profiles":{"a`, "hex": `{"profiles":{"é`} {
		t.Run(name, func(t *testing.T) {
			keychain := temporaryKeychain(t)
			if err := keychain.Write(testAccount, []byte(value)); err != nil {
				t.Fatal(err)
			}
			if got, err := keychain.Read(testAccount); !errors.Is(err, errKeychainUnavailable) {
				t.Fatalf("%q, %v", got, err)
			}
		})
	}
}
