//go:build darwin

package openaiauth

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// macOSKeychain stores ChatGPT credentials in the user's login Keychain using /usr/bin/security so secrets never appear in process arguments.
type macOSKeychain struct{}

// defaultKeychain returns the macOS login Keychain backend on Darwin.
func defaultKeychain() keychainBackend { return macOSKeychain{} }

// securityExitNotFound is the exit code /usr/bin/security returns for errSecItemNotFound.
const securityExitNotFound = 44

// Read retrieves the credential JSON bytes for account from the login Keychain.
func (macOSKeychain) Read(account string) ([]byte, error) {
	command := exec.Command("/usr/bin/security", "find-generic-password", "-s", keychainService, "-a", account, "-w")
	var stdout bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) && exitError.ExitCode() == securityExitNotFound {
			return nil, errKeychainNotFound
		}
		return nil, errKeychainUnavailable
	}
	text := strings.TrimSpace(stdout.String())
	if text == "" {
		return nil, errKeychainNotFound
	}
	// When /usr/bin/security prints non-ASCII secrets as hex, decode back to raw JSON bytes.
	if !strings.HasPrefix(text, "{") {
		if decoded, err := hex.DecodeString(text); err == nil && bytes.HasPrefix(bytes.TrimSpace(decoded), []byte("{")) {
			return decoded, nil
		}
	}
	return []byte(text), nil
}

// Write stores data in the login Keychain through "security -i" over stdin so credentials never appear in argv.
func (macOSKeychain) Write(account string, data []byte) error {
	command := exec.Command("/usr/bin/security", "-i")
	encoded := hex.EncodeToString(data)
	command.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s %s -a %s -X %s\n", keychainService, account, encoded))
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		return errKeychainUnavailable
	}
	return nil
}

// Delete removes the credentials item for account from the login Keychain.
func (macOSKeychain) Delete(account string) error {
	command := exec.Command("/usr/bin/security", "delete-generic-password", "-s", keychainService, "-a", account)
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) && exitError.ExitCode() == securityExitNotFound {
			return errKeychainNotFound
		}
		return errKeychainUnavailable
	}
	return nil
}

// Exists checks item metadata in the login Keychain without reading or unlocking the secret value.
func (macOSKeychain) Exists(account string) bool {
	command := exec.Command("/usr/bin/security", "find-generic-password", "-s", keychainService, "-a", account)
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	return command.Run() == nil
}
