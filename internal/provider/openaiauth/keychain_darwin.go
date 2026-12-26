//go:build darwin

package openaiauth

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
)

// macOSKeychain stores ChatGPT credentials in the user's login Keychain using /usr/bin/security so secrets never appear in process arguments.
type macOSKeychain struct {
	// file is the keychain file to use, or empty for the login Keychain. Tests set it so they never touch the user's own items.
	file string
}

// defaultKeychain returns the macOS login Keychain backend on Darwin.
func defaultKeychain() keychainBackend { return macOSKeychain{} }

// securityExitNotFound is the exit code /usr/bin/security returns for errSecItemNotFound.
const securityExitNotFound = 44

// securityLineLimit is the longest command line, including its newline, that "security -i" reads in one piece. It cuts a longer line, stores the cut value and only then reports an error.
const securityLineLimit = 4095

// arguments appends the keychain file to the arguments of a security command when one is set.
func (keychain macOSKeychain) arguments(arguments ...string) []string {
	if keychain.file != "" {
		arguments = append(arguments, keychain.file)
	}
	return arguments
}

// Read retrieves the credential JSON bytes for account from the login Keychain. A value that is not valid JSON was cut off while it was stored, so it counts as unavailable and the caller falls back to credentials.json.
func (keychain macOSKeychain) Read(account string) ([]byte, error) {
	command := exec.Command("/usr/bin/security", keychain.arguments("find-generic-password", "-s", keychainService, "-a", account, "-w")...)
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
	content := bytes.TrimSpace(stdout.Bytes())
	if len(content) == 0 {
		return nil, errKeychainNotFound
	}
	// When /usr/bin/security prints non-ASCII secrets as hex, decode back to raw JSON bytes.
	if !bytes.HasPrefix(content, []byte("{")) {
		if decoded, err := hex.DecodeString(string(content)); err == nil && bytes.HasPrefix(bytes.TrimSpace(decoded), []byte("{")) {
			content = decoded
		}
	}
	if !json.Valid(content) {
		return nil, errKeychainUnavailable
	}
	return content, nil
}

// Write stores data in the login Keychain through "security -i" over stdin so credentials never appear in argv. When it cannot store the data, it removes the existing item, because Read prefers the Keychain and would return outdated credentials instead of the credentials.json the caller falls back to.
func (keychain macOSKeychain) Write(account string, data []byte) error {
	line := strings.Join(keychain.arguments("add-generic-password", "-U", "-s", keychainService, "-a", account, "-X", hex.EncodeToString(data)), " ") + "\n"
	if len(line) > securityLineLimit {
		_ = keychain.Delete(account)
		return errKeychainUnavailable
	}
	command := exec.Command("/usr/bin/security", "-i")
	command.Stdin = strings.NewReader(line)
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		_ = keychain.Delete(account)
		return errKeychainUnavailable
	}
	return nil
}

// Delete removes the credentials item for account from the login Keychain.
func (keychain macOSKeychain) Delete(account string) error {
	command := exec.Command("/usr/bin/security", keychain.arguments("delete-generic-password", "-s", keychainService, "-a", account)...)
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

// Exists checks item metadata in the login Keychain without reading or unlocking the secret value, so it also works while the Keychain is locked.
func (keychain macOSKeychain) Exists(account string) (bool, error) {
	command := exec.Command("/usr/bin/security", keychain.arguments("find-generic-password", "-s", keychainService, "-a", account)...)
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	err := command.Run()
	if err == nil {
		return true, nil
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) && exitError.ExitCode() == securityExitNotFound {
		return false, nil
	}
	return false, errKeychainUnavailable
}
