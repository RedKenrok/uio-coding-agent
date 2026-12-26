package usecase

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash"
)

// secretFileBytes bounds how much of one hidden file is read for values. A .env file is small; a large hidden file is not a list of variables.
const secretFileBytes = 64 << 10

// resolvedKeys collects the credentials that a run got while it runs, such as the output of api_key_command and refreshed ChatGPT tokens, so they can be removed from command output. A nil value records nothing.
type resolvedKeys struct {
	mutex   sync.Mutex
	secrets []textutil.Secret
}

// add records a credential under the name that replaces it in output.
func (keys *resolvedKeys) add(name, value string) {
	if keys == nil || value == "" {
		return
	}
	keys.mutex.Lock()
	defer keys.mutex.Unlock()
	if secret := (textutil.Secret{Name: name, Value: value}); !slices.Contains(keys.secrets, secret) {
		keys.secrets = append(keys.secrets, secret)
	}
}

// with returns secrets followed by the recorded credentials.
func (keys *resolvedKeys) with(secrets []textutil.Secret) []textutil.Secret {
	if keys == nil {
		return secrets
	}
	keys.mutex.Lock()
	defer keys.mutex.Unlock()
	return slices.Concat(secrets, keys.secrets)
}

// runSecrets returns the function that collects, once, the values a run removes from command output: the provider keys, uio's own variables whose names look like credentials, and the KEY=value lines of the hidden files in the project. It works with the sandbox off too, where nothing else keeps a command from printing them. The files are found by the sandbox's walk when the run has one, so the project is walked only once.
func runSecrets(settings config.Settings, workDirectory string, shell *bash.Sandbox) func() []textutil.Secret {
	return sync.OnceValue(func() []textutil.Secret {
		var secrets []textutil.Secret
		for _, name := range keyVariables(settings) {
			secrets = append(secrets, textutil.Secret{Name: name, Value: os.Getenv(name)})
		}
		for _, variable := range os.Environ() {
			if name, value, found := strings.Cut(variable, "="); found && textutil.CredentialName(name) {
				secrets = append(secrets, textutil.Secret{Name: name, Value: value})
			}
		}
		var files []string
		if shell != nil && shell.Problem == "" {
			files = shell.Policy.HiddenPaths()
		} else if root, err := sandbox.ProjectRoot(workDirectory); err == nil {
			roots := []string{root}
			for _, path := range expandAll(settings.Sandbox.WritePaths) {
				if resolved, err := filepath.EvalSymlinks(path); err == nil {
					roots = append(roots, resolved)
				}
			}
			files = sandbox.FindHidden(roots, settings.Sandbox.Hidden())
		}
		for _, path := range files {
			secrets = append(secrets, fileSecrets(path)...)
		}
		return secrets
	})
}

// fileSecrets reads the KEY=value lines of one hidden file. Opening with O_NONBLOCK and O_NOFOLLOW ensures a FIFO or symbolic link cannot stall or redirect secret collection.
func fileSecrets(path string) []textutil.Secret {
	descriptor, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil
	}
	file := os.NewFile(uintptr(descriptor), path)
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = file.Close() }()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	content, err := io.ReadAll(io.LimitReader(file, secretFileBytes))
	if err != nil {
		return nil
	}
	return textutil.EnvFileSecrets(string(content))
}
