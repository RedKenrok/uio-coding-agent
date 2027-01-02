package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/delegate"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// delegationCheck refuses a uio command from a sandboxed Bash call that would reach further than the call itself. The started uio runs outside the sandbox with the user's permissions, so without this check a sandboxed command could start a subagent in another folder, attach a file it cannot read or turn the network on. Authorized working directory, attachment, and schema descriptors are opened here under os.OpenRoot with O_NOFOLLOW and passed to the child so path names are never re-opened outside the sandbox.
func delegationCheck(request *delegate.Request, limits delegate.Limits) (checkErr error) {
	defer func() {
		if checkErr != nil {
			request.CloseBound()
		}
	}()
	if internalHelper(request.Arguments) != nil {
		return errors.New("only uio commands can run from the shell sandbox, not its internal helpers or apply_patch; run apply_patch directly inside the sandbox")
	}
	directory, err := filepath.EvalSymlinks(request.Directory)
	if err != nil || !within(directory, limits.Write) || closedPath(directory, limits) {
		return errors.New("a uio command from the shell sandbox can only run in a folder that this run's commands can change")
	}
	boundDir, err := openWithinRoot(directory, limits.Write, true)
	if err != nil {
		return errors.New("a uio command from the shell sandbox can only run in a folder that this run's commands can change")
	}
	request.BoundDir = boundDir
	request.Directory = directory
	options, err := cli.Parse(request.Arguments, grammar(commandTable))
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	if options.Trust {
		return errors.New("--trust is not available from the shell sandbox, because only the user can trust a folder; leave it out")
	}
	// uio would write the file outside the sandbox. The path alone cannot be judged, because a command can put a link there after the check.
	if options.Output != "" {
		return errors.New("--output is not available from the shell sandbox; redirect the standard output to the file instead")
	}
	if options.Overrides.Network != "" && networkRank(options.Overrides.Network) > networkRank(limits.Network) {
		return fmt.Errorf("--network=%s is not available from the shell sandbox, because this run's commands only have sandbox.network = %q", options.Overrides.Network, limits.Network)
	}
	if err := delegatedSettings(options.Overrides.Set); err != nil {
		return err
	}
	references, err := promptReferences(&options, directory)
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	readable := append(append([]string{}, limits.Read...), limits.Write...)
	hidden := sandbox.Hidden{Builtin: limits.HiddenBuiltin, Patterns: limits.HiddenPatterns}
	projectRoot, _ := sandbox.ProjectRoot(directory)
	for _, reference := range references {
		rawPath := attachmentPath(directory, reference.path)
		resolved, err := filepath.EvalSymlinks(rawPath)
		if err != nil {
			return fmt.Errorf("cannot attach %s: %w", rawPath, err)
		}
		if !within(resolved, readable) || closedPath(resolved, limits) {
			return errors.New("cannot attach " + rawPath + ": this run's commands cannot read it")
		}
		if hiddenPath(resolved, hidden, limits.HiddenRoots) || sameFile(resolved, limits.HiddenFiles) || (reference.inline && hiddenPath(rawPath, hidden, limits.HiddenRoots)) {
			return errors.New("cannot attach " + rawPath + ": the shell sandbox hides it from this run's commands, because it holds secrets")
		}
		if reference.inline && projectRoot != "" && !within(resolved, []string{projectRoot}) {
			return fmt.Errorf("%s must be a visible file inside the project; use -f for an intentional attachment", reference.label)
		}
		boundFile, err := openWithinRoot(resolved, readable, false)
		if err != nil {
			return fmt.Errorf("cannot attach %s: %w", rawPath, err)
		}
		request.BoundFiles = append(request.BoundFiles, boundFile)
	}
	// A schema that starts with { is the schema itself, not a path.
	if options.Schema != "" && !strings.HasPrefix(strings.TrimSpace(options.Schema), "{") {
		rawPath := attachmentPath(directory, options.Schema)
		resolved, err := filepath.EvalSymlinks(rawPath)
		if err != nil {
			return fmt.Errorf("cannot read schema %s: %w", rawPath, err)
		}
		if !within(resolved, readable) || closedPath(resolved, limits) {
			return errors.New("cannot attach " + rawPath + ": this run's commands cannot read it")
		}
		if hiddenPath(resolved, hidden, limits.HiddenRoots) || sameFile(resolved, limits.HiddenFiles) {
			return errors.New("cannot attach " + rawPath + ": the shell sandbox hides it from this run's commands, because it holds secrets")
		}
		boundSchema, err := openWithinRoot(resolved, readable, false)
		if err != nil {
			return fmt.Errorf("cannot read schema %s: %w", rawPath, err)
		}
		request.BoundSchema = boundSchema
	}
	return nil
}

// delegatedSettingKeys are the settings that a command in the shell sandbox may change with --set for a uio it starts. Every other key is refused, because it can widen the sandbox, run a command outside it, or send the conversation or a key to another server. The list names what is allowed, so a new setting stays closed until it is added here.
var delegatedSettingKeys = []string{"model", "effort", "limits.max_steps", "limits.timeout_seconds", "limits.max_tokens", "limits.max_output_tokens", "limits.max_context_tokens", "output.reasoning_summary", "output.theme", "output.verbosity", "input.references", "tools.minify_output", "tools.output_tokens"}

// delegatedSettings refuses --set entries of a sandboxed command for keys outside delegatedSettingKeys. An entry without a valid key passes, because loading the settings reports it.
func delegatedSettings(entries []string) error {
	for _, entry := range entries {
		name, _, _ := strings.Cut(entry, "=")
		parts, err := config.ParseKey(strings.TrimSpace(name))
		if err != nil {
			continue
		}
		if key := config.Key(parts); !slices.Contains(delegatedSettingKeys, key) {
			return fmt.Errorf("--set %s is not available from the shell sandbox", key)
		}
	}
	return nil
}

// openWithinRoot opens resolved inside the first approved root that contains it using os.OpenRoot and O_NOFOLLOW, refusing non-regular files when directory is false.
func openWithinRoot(resolved string, roots []string, directory bool) (*os.File, error) {
	for _, rootPath := range roots {
		if !within(resolved, []string{rootPath}) {
			continue
		}
		relative, err := filepath.Rel(rootPath, resolved)
		if err != nil {
			continue
		}
		root, err := os.OpenRoot(rootPath)
		if err != nil {
			return nil, err
		}
		flags := os.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		if directory {
			flags |= unix.O_DIRECTORY
		} else {
			flags |= unix.O_NONBLOCK
		}
		file, openErr := root.OpenFile(relative, flags, 0)
		_ = root.Close()
		if openErr != nil {
			return nil, openErr
		}
		info, statErr := file.Stat()
		if statErr != nil {
			_ = file.Close()
			return nil, statErr
		}
		if directory && !info.IsDir() {
			_ = file.Close()
			return nil, errors.New("not a directory")
		}
		if !directory && !info.Mode().IsRegular() {
			_ = file.Close()
			return nil, errors.New("not a regular file")
		}
		return file, nil
	}
	return nil, errors.New("path is outside allowed roots")
}

// delegatedInputs holds pre-opened descriptors inherited from the sandbox supervisor.
var delegatedInputs struct {
	active bool
	files  []*os.File
	schema *os.File
	// reach are the folders that the caller's commands can change. It is never nil in a delegated process, so a value that cannot be read allows no folder.
	reach []string
}

// consumeDelegatedInputs binds this process to the working directory and pre-opened input descriptors passed by the supervisor, then removes the transport variables from the environment.
func consumeDelegatedInputs() func() {
	marker := os.Getenv(delegate.BoundMarkerVariable)
	cwdValue := os.Getenv(delegate.BoundDirVariable)
	schemaValue := os.Getenv(delegate.BoundSchemaVariable)
	filesValue := os.Getenv(delegate.BoundFilesVariable)
	reachValue := os.Getenv(delegate.BoundReachVariable)
	_ = os.Unsetenv(delegate.BoundMarkerVariable)
	_ = os.Unsetenv(delegate.BoundDirVariable)
	_ = os.Unsetenv(delegate.BoundSchemaVariable)
	_ = os.Unsetenv(delegate.BoundFilesVariable)
	_ = os.Unsetenv(delegate.BoundReachVariable)
	if marker != "1" {
		return func() {}
	}
	delegatedInputs.active = true
	if err := json.Unmarshal([]byte(reachValue), &delegatedInputs.reach); err != nil || delegatedInputs.reach == nil {
		delegatedInputs.reach = []string{}
	}
	if cwdFD, err := strconv.Atoi(cwdValue); err == nil && cwdFD >= 3 {
		unix.CloseOnExec(cwdFD)
		_ = unix.Fchdir(cwdFD)
		_ = unix.Close(cwdFD)
	}
	if schemaFD, err := strconv.Atoi(schemaValue); err == nil && schemaFD >= 3 {
		unix.CloseOnExec(schemaFD)
		delegatedInputs.schema = os.NewFile(uintptr(schemaFD), "delegated-schema")
	}
	if filesValue != "" {
		for _, entry := range strings.Split(filesValue, ",") {
			if fileFD, err := strconv.Atoi(entry); err == nil && fileFD >= 3 {
				unix.CloseOnExec(fileFD)
				delegatedInputs.files = append(delegatedInputs.files, os.NewFile(uintptr(fileFD), "delegated-file"))
			}
		}
	}
	return func() {
		if delegatedInputs.schema != nil {
			_ = delegatedInputs.schema.Close()
			delegatedInputs.schema = nil
		}
		for _, file := range delegatedInputs.files {
			if file != nil {
				_ = file.Close()
			}
		}
		delegatedInputs.files = nil
		delegatedInputs.reach = nil
		delegatedInputs.active = false
	}
}

// hiddenPath reports whether a resolved path is a hidden file: by its path when it lies inside one of the roots, or by its name anywhere else.
func hiddenPath(path string, hidden sandbox.Hidden, roots []string) bool {
	for _, root := range roots {
		if relative, err := filepath.Rel(root, path); err == nil && within(path, []string{root}) {
			return hidden.Match(filepath.ToSlash(relative))
		}
	}
	return hidden.Match(filepath.Base(path))
}

// hiddenCredential reports whether a file in the project is a credential that Git does not track, which the sandbox hides although no pattern matches it. The path is resolved.
func hiddenCredential(path string, hidden sandbox.Hidden, root string) bool {
	return hidden.Builtin && within(path, []string{root}) && len(sandbox.UntrackedCredentials([]string{root}, []string{path}, nil)) > 0
}

// sameFile reports whether path opens one of the files, also under other capitals or through a hard link.
func sameFile(path string, files []string) bool {
	info, err := os.Stat(path)
	return err == nil && slices.ContainsFunc(files, func(file string) bool {
		other, err := os.Stat(file)
		return err == nil && os.SameFile(info, other)
	})
}

// closedPath reports whether a path lies in one of uio's own folders, outside the parts that the call's commands can reach.
func closedPath(path string, limits delegate.Limits) bool {
	return within(path, limits.Closed) && !within(path, limits.Reopened)
}

// networkRank orders sandbox.network modes from strictest ("off") to widest ("on").
func networkRank(mode string) int {
	return slices.Index(config.NetworkModes, mode)
}

// within reports whether path is one of roots or inside one of them.
func within(path string, roots []string) bool {
	for _, root := range roots {
		if path == root || strings.HasPrefix(path, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
