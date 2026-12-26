package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// apiKeyCommandTimeout bounds how long providers.NAME.api_key_command may run. A password manager can ask the user to unlock it, so the limit leaves time for that. Tests shorten it.
var apiKeyCommandTimeout = time.Minute

// apiKeyCommandWaitDelay is how long uio waits for output after the command ended or was stopped. A program that the command left running can keep the output open.
const apiKeyCommandWaitDelay = time.Second

// apiKeyCommandMaxBytes bounds stdout read from api_key_command so a misconfigured command cannot exhaust memory.
const apiKeyCommandMaxBytes = 64 * 1024

// ResolveAPIKey obtains the API key for endpoint: when api_key_command is set, it executes the command once outside the sandbox and trims its stdout without ever including stdout or stderr in error messages; otherwise it reads api_key_env from the environment, or an internal discovered KeyFile when present.
func ResolveAPIKey(ctx context.Context, provider string, endpoint Endpoint) (string, error) {
	if endpoint.KeyCommand == "" {
		if endpoint.KeyEnv != "" {
			return os.Getenv(endpoint.KeyEnv), nil
		}
		if endpoint.KeyFile != "" {
			return readAPIKeyFile(provider, endpoint.KeyFile)
		}
		return "", nil
	}
	commandCtx, cancel := context.WithTimeout(ctx, apiKeyCommandTimeout)
	defer cancel()
	command := exec.CommandContext(commandCtx, "sh", "-c", endpoint.KeyCommand)
	var stdout boundedBuffer
	stdout.limit = apiKeyCommandMaxBytes
	command.Stdout = &stdout
	command.Stderr = io.Discard
	command.WaitDelay = apiKeyCommandWaitDelay
	// ErrWaitDelay means that the command succeeded but left a program behind that holds its output open; the key was printed before.
	if err := command.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		if errors.Is(commandCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("providers.%s.api_key_command timed out", provider)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return "", fmt.Errorf("providers.%s.api_key_command failed with exit code %d", provider, exitError.ExitCode())
		}
		return "", fmt.Errorf("providers.%s.api_key_command could not start", provider)
	}
	if stdout.overflow {
		return "", fmt.Errorf("providers.%s.api_key_command output exceeds %s", provider, textutil.Size(apiKeyCommandMaxBytes))
	}
	key := strings.TrimSpace(stdout.buffer.String())
	if key == "" {
		return "", fmt.Errorf("providers.%s.api_key_command returned an empty key", provider)
	}
	return key, nil
}

// boundedBuffer captures up to limit bytes and notes overflow without retaining additional data.
type boundedBuffer struct {
	buffer   bytes.Buffer
	limit    int
	overflow bool
}

// Write appends up to the remaining limit bytes to buffer.
func (capture *boundedBuffer) Write(data []byte) (int, error) {
	remaining := capture.limit - capture.buffer.Len()
	if remaining <= 0 {
		capture.overflow = true
		return len(data), nil
	}
	if len(data) > remaining {
		capture.overflow = true
		_, _ = capture.buffer.Write(data[:remaining])
		return len(data), nil
	}
	return capture.buffer.Write(data)
}

// readAPIKeyFile reads a trimmed API key from a regular file referenced by oiu's discovery file, bounding the read and never including file contents in error messages.
func readAPIKeyFile(provider, path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("providers.%s api_key_file %s cannot be read", provider, path)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("providers.%s api_key_file %s must be a regular file", provider, path)
	}
	content, err := io.ReadAll(io.LimitReader(file, apiKeyCommandMaxBytes+1))
	if err != nil {
		return "", fmt.Errorf("providers.%s api_key_file %s cannot be read", provider, path)
	}
	if len(content) > apiKeyCommandMaxBytes {
		return "", fmt.Errorf("providers.%s api_key_file %s exceeds %s", provider, path, textutil.Size(apiKeyCommandMaxBytes))
	}
	key := strings.TrimSpace(string(content))
	if key == "" {
		return "", fmt.Errorf("providers.%s api_key_file %s is empty", provider, path)
	}
	return key, nil
}
