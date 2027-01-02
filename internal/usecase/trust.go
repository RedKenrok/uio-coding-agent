package usecase

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
)

// trustPrompt is the question below the trust details, on a line of its own so the answer is typed right after it. settingsPrompt replaces it when only the project settings file needs a confirmation.
const (
	trustPrompt    = "Trust this directory and everything below it? [y/N] "
	settingsPrompt = "Trust this settings file? [y/N] "
)

// trustRequest is what a run needs the user to confirm: Bash access to Directory when tools run, and the project settings file the run loaded, identified by its path and the hash of its content.
type trustRequest struct {
	Directory    string
	Tools        bool
	SettingsPath string
	SettingsHash string
	Discovery    *session.Context
	Loosened     []string
	Sandboxed    bool
	// Delegated is set when a sandboxed command started this process. It cannot use --trust.
	Delegated bool
}

// confirm makes sure the user trusts what request names, asking on the terminal unless --trust answered up front. A settings file is trusted per content, not per folder: a repository can change it in a later pull, and a command can write one into a subfolder of a trusted directory. The question lists what the agent will read and what the settings file loosens, since those guide its commands.
func confirm(ctx context.Context, conversationStore *store.Store, presentation *output.Presentation, request trustRequest, explicit bool) error {
	askDirectory, askSettings := request.Tools, request.SettingsPath != ""
	var err error
	if askDirectory && !explicit {
		trusted, err := conversationStore.Trusted(ctx, request.Directory)
		if err != nil {
			return err
		}
		askDirectory = !trusted
	}
	if askSettings && !explicit {
		trusted, err := conversationStore.TrustedSettings(ctx, request.SettingsPath, request.SettingsHash)
		if err != nil {
			return err
		}
		askSettings = !trusted
	}
	if !askDirectory && !askSettings {
		return nil
	}
	if !explicit {
		if err = ask(ctx, presentation, request, askDirectory); err != nil {
			return err
		}
	}
	if askDirectory {
		if err = conversationStore.Trust(ctx, request.Directory); err != nil {
			return err
		}
	}
	if askSettings {
		return conversationStore.TrustSettings(ctx, request.SettingsPath, request.SettingsHash)
	}
	return nil
}

// ask shows the trust details on the terminal and returns an error unless the user answers yes. directory selects the directory question; without it only the settings file is in question.
func ask(ctx context.Context, presentation *output.Presentation, request trustRequest, directory bool) error {
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		advice := "use --trust or confirm from a terminal"
		if request.Delegated {
			advice = "ask the user to run uio there once and confirm"
		}
		if directory {
			return fmt.Errorf("directory %s is not trusted; %s", request.Directory, advice)
		}
		return fmt.Errorf("settings file %s is new or changed since it was trusted; %s", request.SettingsPath, advice)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = terminal.Close() }()
	// Panel already removed control sequences from the details, and output.Write would strip the tint as well.
	details, question := trustDetails(request), trustPrompt
	if !directory {
		details, question = settingsDetails(request), settingsPrompt
	}
	if _, err = io.WriteString(terminal, presentation.Panel(terminal, details)); err != nil {
		return err
	}
	if err = output.Write(terminal, question); err != nil {
		return err
	}
	// The read runs in its own goroutine so that canceling the context still ends the wait; the buffer lets that goroutine finish if nobody receives its line.
	answers := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(terminal).ReadString('\n'); answers <- line }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case line := <-answers:
		line = strings.ToLower(strings.TrimSpace(line))
		if line != "y" && line != "yes" {
			if directory {
				return errors.New("directory was not trusted")
			}
			return errors.New("settings file was not trusted")
		}
	}
	return nil
}

// settingsDetails describes a project settings file that is new or changed in a directory whose Bash access the user already confirmed, or in a run without tools.
func settingsDetails(request trustRequest) []string {
	lines := []string{"Settings file " + shortPath(request.Directory, request.SettingsPath), "  The file is new, or changed since you trusted it."}
	for _, phrase := range request.Loosened {
		lines = append(lines, "  The project settings file "+phrase+".")
	}
	if len(request.Loosened) == 0 {
		lines = append(lines, "  It loosens no sandbox setting and adds no check commands.")
	}
	return lines
}

// trustDetails lists what the agent reads in the request's directory, warns when the folder is not a Git repository root, shows the size of every instruction file and skill, and names how project settings loosen the shell sandbox.
func trustDetails(request trustRequest) []string {
	directory, discovery := request.Directory, request.Discovery
	lines := []string{"Bash access in " + directory}
	if !isGitRoot(directory) {
		if nested := countNestedGitRepositories(directory); nested > 0 {
			noun := "repository"
			if nested != 1 {
				noun = "repositories"
			}
			lines = append(lines, fmt.Sprintf("  Warning        not a Git repository root; contains %d Git %s (trust covers all of them and any cloned here later)", nested, noun))
		} else if discovery == nil || !discovery.Git {
			lines = append(lines, "  Warning        not a Git repository root; trust covers this folder and everything below it")
		}
	}
	// Continuations use frozen instructions, not newly discovered files.
	if discovery != nil {
		projectInstructions := 0
		if len(discovery.InstructionFiles) > 0 {
			for _, file := range discovery.InstructionFiles {
				label := "  Instructions   "
				if file.Scope == "global" {
					label = "  Global rules   "
				} else {
					projectInstructions++
				}
				path, _, _ := sizedPath(directory, file.Path)
				lines = append(lines, label+path)
			}
		} else if discovery.AgentsPath != "" {
			projectInstructions++
			path, _, _ := sizedPath(directory, discovery.AgentsPath)
			lines = append(lines, "  Instructions   "+path)
		}
		if projectInstructions == 0 {
			lines = append(lines, "  Instructions   none")
		}
		var projectSkills, globalSkills []core.Skill
		for _, skill := range discovery.Skills {
			if skill.Scope == "global" {
				globalSkills = append(globalSkills, skill)
			} else {
				projectSkills = append(projectSkills, skill)
			}
		}
		lines = append(lines, skillLines(directory, "  Skills         ", discovery.SkillsPath, projectSkills)...)
		lines = append(lines, skillLines(directory, "  Global skills  ", discovery.GlobalSkillsPath, globalSkills)...)
		if !discovery.Git {
			lines = append(lines, "  Not a git repository: uio undo still restores the files a run changes, except files over 10 MiB and folders such as node_modules.")
		}
	}
	if request.SettingsPath != "" {
		lines = append(lines, "  Settings       "+shortPath(directory, request.SettingsPath))
	}
	for _, phrase := range request.Loosened {
		lines = append(lines, "  The project settings file "+phrase+".")
	}
	if request.Sandboxed {
		return append(lines, "Commands run in the shell sandbox, guided by these files.")
	}
	return append(lines, "Commands run with your permissions, guided by these files.")
}

// isGitRoot reports whether directory itself holds a .git directory or file.
func isGitRoot(directory string) bool {
	if directory == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(directory, ".git"))
	return err == nil
}

// countNestedGitRepositories walks up to four levels below directory (with a 5,000-entry budget) to count how many Git repositories sit inside a non-project folder.
func countNestedGitRepositories(directory string) int {
	if directory == "" {
		return 0
	}
	const maxDepth = 4
	const maxEntries = 5000
	count, visited := 0, 0
	_ = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == directory {
			return nil //nolint:nilerr // unreadable entries are skipped during advisory repository counting
		}
		visited++
		if visited > maxEntries {
			return filepath.SkipAll
		}
		if !entry.IsDir() {
			return nil
		}
		if slices.Contains(sandbox.DependencyFolders, entry.Name()) {
			return filepath.SkipDir
		}
		if _, statErr := os.Stat(filepath.Join(path, ".git")); statErr == nil {
			count++
			return filepath.SkipDir
		}
		relative, relErr := filepath.Rel(directory, path)
		if relErr == nil && strings.Count(filepath.ToSlash(relative), "/")+1 >= maxDepth {
			return filepath.SkipDir
		}
		return nil
	})
	return count
}

// maximumMeasuredFile is the largest file whose tokens are counted for the trust question. A larger one shows its size, so an oversized file cannot delay the question.
const maximumMeasuredFile = 1 << 20

// fileTokens estimates how much of the context the file at path costs once the model reads it. counted is false for a file that cannot be read or is too large to count, and size then holds the byte size when it is known.
func fileTokens(path string) (count int64, size string, counted bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return 0, "", false
	}
	if info.Size() > maximumMeasuredFile {
		return 0, textutil.Size(info.Size()), false
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return 0, "", false
	}
	count = int64(tokens.Count(tokens.Generic, string(content)))
	return count, output.EstimatedTokens(count), true
}

// sizedPath names a file relative to directory with its size, such as "AGENTS.md (~3.1k tokens)". It also returns the token count behind that size, and whether the tokens were counted.
func sizedPath(directory, path string) (name string, count int64, counted bool) {
	name = shortPath(directory, path)
	count, size, counted := fileTokens(path)
	if size != "" {
		name += " (" + size + ")"
	}
	return name, count, counted
}

// skillLines lists the skills of one scope under a heading with their number and total tokens, each on its own line with its path and size. The heading has no total when a skill could not be counted, because the sum would be too low.
func skillLines(directory, label, folder string, skills []core.Skill) []string {
	if len(skills) == 0 {
		return nil
	}
	heading := fmt.Sprintf("%s%d in %s", label, len(skills), shortPath(directory, folder))
	lines, total, complete := []string{heading}, int64(0), true
	for _, skill := range skills {
		path, count, counted := sizedPath(directory, skill.Path)
		lines = append(lines, "    "+path)
		total += count
		complete = complete && counted
	}
	if complete {
		lines[0] += " (" + output.EstimatedTokens(total) + ")"
	}
	return lines
}

// shortPath writes path relative to directory when it lies inside it, and with ~ for the home folder otherwise, so the details stay on one line in most terminals.
func shortPath(directory, path string) string {
	if relative, err := filepath.Rel(directory, path); err == nil && relative != ".." && !strings.HasPrefix(relative, "../") {
		return relative
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(path, home+"/") {
		return "~" + strings.TrimPrefix(path, home)
	}
	return path
}
