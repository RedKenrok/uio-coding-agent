package openaiauth

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
)

// keychainService is the macOS login Keychain service name used to store ChatGPT sign-in credentials.
const keychainService = "uio-chatgpt-credentials"

var (
	// errKeychainNotFound reports that no credentials item exists for this data directory in the Keychain.
	errKeychainNotFound = errors.New("keychain item not found")
	// errKeychainUnavailable reports that the Keychain cannot be accessed in this session, so credentials fall back to credentials.json.
	errKeychainUnavailable = errors.New("keychain unavailable")
)

// keychainBackend abstracts OS credential storage so tests can simulate a working and an unavailable login Keychain without touching the user's real Keychain.
type keychainBackend interface {
	Read(account string) ([]byte, error)
	Write(account string, data []byte) error
	Delete(account string) error
	// Exists reports whether an item is stored, without reading its secret. An error means that the Keychain could not tell.
	Exists(account string) (bool, error)
}

// unavailableKeychain always reports the Keychain as unavailable so callers fall back to credentials.json.
type unavailableKeychain struct{}

// Read reports the Keychain as unavailable.
func (unavailableKeychain) Read(string) ([]byte, error) { return nil, errKeychainUnavailable }

// Write reports the Keychain as unavailable.
func (unavailableKeychain) Write(string, []byte) error { return errKeychainUnavailable }

// Delete reports the Keychain as unavailable.
func (unavailableKeychain) Delete(string) error { return errKeychainUnavailable }

// Exists reports no Keychain entry.
func (unavailableKeychain) Exists(string) (bool, error) { return false, nil }

// keychainAccount derives a stable, collision-free Keychain account key from dir so distinct data directories do not overwrite one another.
func keychainAccount(dir string) string {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		resolved = filepath.Clean(dir)
	}
	sum := sha256.Sum256([]byte(resolved))
	return "dir:" + hex.EncodeToString(sum[:16])
}

// HasCredentials reports whether ChatGPT sign-in credentials exist for dataDirectory in either the OS Keychain or a private credentials.json file, without reading or refreshing secrets.
func HasCredentials(dataDirectory string) bool {
	if dataDirectory == "" {
		return false
	}
	if info, err := os.Lstat(filepath.Join(dataDirectory, "credentials.json")); err == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0600 {
		return true
	}
	exists, err := defaultKeychain().Exists(keychainAccount(dataDirectory))
	return err == nil && exists
}
