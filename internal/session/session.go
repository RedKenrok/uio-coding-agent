package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// InstructionFile describes one captured AGENTS.md file: its display path, resolved path on disk, scope ("global", "root" or "project"), raw SHA-256 hex digest when captured, and cleaned text (omitted from JSON because the text lives in the message or notice).
type InstructionFile struct {
	Path   string `json:"path"`
	Origin string `json:"origin,omitempty"`
	Scope  string `json:"scope,omitempty"`
	Digest string `json:"digest,omitempty"`
	Text   string `json:"-"`
}

// Context is the discovery snapshot of one conversation: the project paths, the instructions and skills found there, the tool access and the environment. The first message of a conversation freezes it, so later messages reuse the same catalog.
//
// The stored form keeps only what no other stored value holds. The working directory is the message's cwd, the instructions are part of the first message's text, the skill catalog is the message's skill_catalog, and tool access, the edit format, images and PDFs are in its turn_context, so those fields are left out of the JSON.
type Context struct {
	Discovery        discovery.Paths   `json:"discovery"`
	GlobalSkillsPath string            `json:"global_skills_path"`
	Dir              string            `json:"-"`
	AgentsPath       string            `json:"agents_path"`
	InstructionFiles []InstructionFile `json:"instruction_files,omitempty"`
	Instructions     string            `json:"-"`
	SkillsPath       string            `json:"skills_path"`
	Skills           []core.Skill      `json:"-"`
	ManualSkills     []core.Skill      `json:"-"`
	Warnings         []string          `json:"warnings"`
	Git              bool              `json:"git"`
	Tools            bool              `json:"-"`
	OS               string            `json:"os"`
	Arch             string            `json:"arch"`
	Commands         []string          `json:"commands"`
	// EditFormat is the apply_patch format the model is shown first. It belongs to the model, not to discovery, so the request sets it from the turn's settings, as it does with Tools.
	EditFormat string `json:"-"`
	// Images and PDFs are set when the model reads images or PDF documents, so the guidance can say how to look at one. Like EditFormat they belong to the model.
	Images bool `json:"-"`
	PDFs   bool `json:"-"`
}

// readText reads a regular file of project instructions, at most limit bytes, and returns its cleaned text, raw SHA-256 hex digest, raw bytes read, and whether it was truncated. The file is opened without blocking and read with a bound, so a FIFO or an enormous file cannot hang or exhaust discovery.
func readText(path string, limit int) (string, string, int, bool, error) {
	descriptor, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", "", 0, false, err
	}
	opened := os.NewFile(uintptr(descriptor), path)
	defer func() { _ = opened.Close() }()
	info, err := opened.Stat()
	if err != nil {
		return "", "", 0, false, err
	}
	if !info.Mode().IsRegular() {
		return "", "", 0, false, errors.New("instructions must be a regular file")
	}
	// One byte more than the limit tells a file that fits exactly from one that is cut.
	content, err := io.ReadAll(io.LimitReader(opened, int64(limit+1)))
	if err != nil {
		return "", "", 0, false, err
	}
	truncated := len(content) > limit
	hasher := sha256.New()
	_, _ = hasher.Write(content)
	if truncated {
		// Hash up to 1 MiB of remaining bytes so changes past the truncation point still register as changed without blocking on huge files.
		_, _ = io.Copy(hasher, io.LimitReader(opened, 1<<20))
		content = content[:limit]
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	// A cut may end inside a character, so only a complete file can prove the content is not text.
	if !utf8.Valid(content) && !truncated {
		return "", "", 0, false, errors.New("instructions must be UTF-8 text")
	}
	text := textutil.Clean(string(content))
	if truncated {
		text += fmt.Sprintf("\n[instructions truncated at %d bytes]", limit)
	}
	return text, digest, len(content), truncated, nil
}

// CheckInstructionState inspects a captured instruction file on disk without returning its text, reporting "unchanged", "changed", "missing" or "unreadable".
func CheckInstructionState(file InstructionFile) string {
	if file.Path == "" {
		return "missing"
	}
	if _, err := os.Lstat(file.Path); err != nil {
		if os.IsNotExist(err) {
			return "missing"
		}
		return "unreadable"
	}
	resolved, err := filepath.EvalSymlinks(file.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return "missing"
		}
		return "unreadable"
	}
	descriptor, err := unix.Open(resolved, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return "missing"
		}
		return "unreadable"
	}
	opened := os.NewFile(uintptr(descriptor), resolved)
	defer func() { _ = opened.Close() }()
	info, err := opened.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "unreadable"
	}
	hasher := sha256.New()
	if _, err := io.Copy(hasher, io.LimitReader(opened, (1<<20)+(64<<10)+1)); err != nil {
		return "unreadable"
	}
	if file.Digest == "" {
		return "unchanged"
	}
	if hex.EncodeToString(hasher.Sum(nil)) == file.Digest {
		return "unchanged"
	}
	return "changed"
}

// DiscoverInstructions loads AGENTS.md files in precedence order: global (~/.config/uio/AGENTS.md), Git-root AGENTS.md, and nearest project AGENTS.md. Identical resolved files are loaded once, and all files share instructionsLimit bytes.
func DiscoverInstructions(paths discovery.Paths, folder string, instructionsLimit int, hidden sandbox.Hidden) ([]InstructionFile, []string, error) {
	type candidate struct {
		path       string
		scope      string
		checkScope bool
	}
	var candidates []candidate
	if folder != "" {
		globalPath := filepath.Join(folder, "AGENTS.md")
		if _, err := os.Lstat(globalPath); err == nil {
			candidates = append(candidates, candidate{path: globalPath, scope: "global", checkScope: false})
		} else if !os.IsNotExist(err) {
			return nil, nil, err
		}
	}
	if paths.RootAgents != "" {
		candidates = append(candidates, candidate{path: paths.RootAgents, scope: "root", checkScope: true})
	}
	if paths.Agents != "" {
		candidates = append(candidates, candidate{path: paths.Agents, scope: "project", checkScope: true})
	}
	seenOrigins := map[string]bool{}
	remaining := instructionsLimit
	var files []InstructionFile
	var warnings []string
	truncatedAny := false
	for _, item := range candidates {
		// Read each file through its resolved path so a symlink swapped after checking cannot redirect the read.
		resolved, err := filepath.EvalSymlinks(item.path)
		if err != nil {
			return files, warnings, err
		}
		if seenOrigins[resolved] {
			continue
		}
		seenOrigins[resolved] = true
		if item.checkScope {
			if reason := refusedTarget(paths.Boundary, folder, resolved, hidden); reason != "" {
				warnings = append(warnings, "instructions refused: "+textutil.Clean(item.path)+" "+reason)
				continue
			}
		}
		if remaining <= 0 {
			if !truncatedAny {
				warnings = append(warnings, fmt.Sprintf("project instructions truncated at %d bytes", instructionsLimit))
				truncatedAny = true
			}
			continue
		}
		text, digest, consumed, truncated, err := readText(resolved, remaining)
		if err != nil {
			return files, warnings, err
		}
		remaining -= consumed
		if truncated && !truncatedAny {
			warnings = append(warnings, fmt.Sprintf("project instructions truncated at %d bytes", instructionsLimit))
			truncatedAny = true
		}
		files = append(files, InstructionFile{
			Path:   item.path,
			Origin: resolved,
			Scope:  item.scope,
			Digest: digest,
			Text:   text,
		})
	}
	return files, warnings, nil
}

// DiscoverSelected builds the discovery snapshot for paths that the caller selected before settings validation; bodies are read only at admission. hints is the effective executable hint list; the found names keep its order. Project skills come from the nearest ".agents/skills" folder up to the project boundary, global skills from the configuration folder, and a project skill shadows a global skill with the same name. Every limit and warning keeps a hostile or damaged directory from producing an unbounded catalog.
func DiscoverSelected(workingDirectory string, paths discovery.Paths, folder string, tools bool, instructionsLimit, skillsLimit int, hints []config.Hint, hidden sandbox.Hidden) (Context, error) {
	discovered := Context{Dir: workingDirectory, OS: runtime.GOOS, Arch: runtime.GOARCH, Tools: tools}
	if tools {
		// A small PATH-only snapshot gives useful hints without executing project code or shell profiles.
		for _, hint := range hints {
			if hint.Source == config.HintProvided {
				discovered.Commands = append(discovered.Commands, hint.Name)
				continue
			}
			if _, err := exec.LookPath(hint.Name); err == nil {
				discovered.Commands = append(discovered.Commands, hint.Name)
			}
		}
	}
	discovered.Discovery = paths
	discovered.Git = paths.Kind == "git"
	instructionFiles, instructionWarnings, err := DiscoverInstructions(paths, folder, instructionsLimit, hidden)
	discovered.Warnings = append(discovered.Warnings, instructionWarnings...)
	if err != nil {
		return discovered, err
	}
	discovered.InstructionFiles = instructionFiles
	if len(instructionFiles) > 0 {
		last := instructionFiles[len(instructionFiles)-1]
		discovered.AgentsPath = last.Path
		var combined strings.Builder
		for index, file := range instructionFiles {
			if index > 0 && !strings.HasSuffix(combined.String(), "\n") {
				combined.WriteByte('\n')
			}
			combined.WriteString(file.Text)
		}
		discovered.Instructions = combined.String()
	}
	return discoverSkills(discovered, paths, folder, tools, skillsLimit, hidden)
}

// refusedTarget says why an instruction or project skill file must not be read, or returns an empty string when it may. A repository can ship such a file as a symbolic link, and a sandboxed command can create one that a subagent outside the sandbox then reads, so a link to a credentials file outside the project, to config.toml, or to a hidden file such as .env would send that file to the provider and store it in the conversation. Only targets inside the project or inside the user's global skills folder are allowed. resolved has every symbolic link followed; boundary is the resolved project root and folder the uio settings folder.
func refusedTarget(boundary, folder, resolved string, hidden sandbox.Hidden) string {
	if relative, inside := below(boundary, resolved); inside {
		if hidden.Match(filepath.ToSlash(relative)) {
			return "because it links to a hidden file"
		}
		return ""
	}
	if folder != "" {
		skillsFolder := filepath.Join(folder, "skills")
		if resolvedSkills, err := filepath.EvalSymlinks(skillsFolder); err == nil {
			if relative, inside := below(resolvedSkills, resolved); inside && !hidden.Match(filepath.ToSlash(relative)) {
				return ""
			}
		}
	}
	return "because it links to a file outside the project"
}

// below returns path relative to parent, and whether path lies inside parent.
func below(parent, path string) (string, bool) {
	relative, err := filepath.Rel(parent, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", false
	}
	return relative, true
}

// discoverSkills adds the project and global skill catalogs to discovered, when tools are on and skills are allowed.
func discoverSkills(discovered Context, paths discovery.Paths, folder string, tools bool, skillsLimit int, hidden sandbox.Hidden) (Context, error) {
	if !tools || skillsLimit == 0 {
		return discovered, nil
	}
	// After 32 warnings one note says the rest were dropped, so a directory full of broken skills cannot flood the output.
	warningCount := 0
	warn := func(message string) {
		if warningCount < 32 {
			discovered.Warnings = append(discovered.Warnings, message)
		}
		if warningCount == 32 {
			discovered.Warnings = append(discovered.Warnings, "additional skill warnings suppressed")
		}
		warningCount++
	}
	examined := 0
	seenBases := map[string]bool{}
	scan := func(base, scope string, budget *int) ([]core.Skill, string, error) {
		entries, err := skillEntries(base)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, "", nil
			}
			if errors.Is(err, errSkillDirectoryLimit) {
				warn("skill directory exceeds 2000 entries: " + textutil.Clean(base))
				return nil, "", nil
			}
			return nil, "", err
		}
		resolved, err := filepath.EvalSymlinks(base)
		if err != nil {
			return nil, "", err
		}
		// Two paths can lead to the same folder, and its skills must not be listed twice.
		if seenBases[resolved] {
			return nil, resolved, nil
		}
		seenBases[resolved] = true
		var found []core.Skill
		names := map[string]bool{}
		for _, entry := range entries {
			// The entry type comes from the listing without following links, so a linked skill directory is skipped here. skillOrigin relies on that.
			if !entry.IsDir() {
				continue
			}
			if *budget >= 2000 {
				warn("skill discovery stopped after 2000 candidates")
				break
			}
			*budget++
			path := filepath.Join(resolved, entry.Name(), "SKILL.md")
			metadata, err := readMetadata(path)
			if err != nil {
				warn("invalid skill skipped: " + textutil.Clean(path) + ": " + err.Error())
				continue
			}
			for _, message := range metadata.Warnings {
				warn(textutil.Clean(path) + ": " + message)
			}
			if names[metadata.Name] {
				warn("duplicate skill name skipped: " + textutil.Clean(path))
				continue
			}
			resolvedSkill, err := skillOrigin(path, metadata.Linked)
			if err != nil {
				warn("invalid skill skipped: " + textutil.Clean(path) + ": cannot resolve skill")
				continue
			}
			// Global skills belong to the user, who may keep them anywhere. A project skill comes with the repository.
			if scope == "project" {
				if reason := refusedTarget(paths.Boundary, folder, resolvedSkill, hidden); reason != "" {
					warn("skill refused: " + textutil.Clean(path) + " " + reason)
					continue
				}
			}
			names[metadata.Name] = true
			found = append(found, core.Skill{Name: metadata.Name, Description: metadata.Description, Path: path, Origin: resolvedSkill, Scope: scope, DisableModelInvocation: metadata.DisableModelInvocation})
		}
		return found, resolved, nil
	}
	var winners []core.Skill
	for _, directory := range paths.Directories() {
		found, base, err := scan(filepath.Join(directory, ".agents", "skills"), "project", &examined)
		if err != nil {
			return discovered, err
		}
		if len(found) > 0 {
			discovered.SkillsPath = base
			winners = found
			break
		}
		if examined >= 2000 {
			break
		}
	}
	globalBudget := 0
	global, base, err := scan(filepath.Join(folder, "skills"), "global", &globalBudget)
	if err != nil {
		return discovered, err
	}
	discovered.GlobalSkillsPath = base
	names := map[string]string{}
	for _, skill := range append(winners, global...) {
		if previous, ok := names[skill.Name]; ok {
			warn("shadowed skill skipped: " + textutil.Clean(skill.Path) + " (selected " + textutil.Clean(previous) + ")")
			continue
		}
		names[skill.Name] = skill.Path
		if skill.DisableModelInvocation {
			if len(discovered.ManualSkills) < skillsLimit {
				discovered.ManualSkills = append(discovered.ManualSkills, skill)
			} else {
				warn("manual skill catalog limit omitted: " + textutil.Clean(skill.Path))
			}
		} else {
			if len(discovered.Skills) < skillsLimit {
				discovered.Skills = append(discovered.Skills, skill)
			} else {
				warn("automatic skill catalog limit omitted: " + textutil.Clean(skill.Path))
			}
		}
	}
	return discovered, nil
}

// Within reports whether a path lies inside a parent directory after both are resolved through symbolic links. A path or parent that cannot be resolved is not within.
func Within(parent, path string) bool {
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return false
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(resolvedParent, resolvedPath)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// skillOrigin returns the symlink-free path of a SKILL.md whose parent directory came from skillEntries beneath a base that was already resolved with filepath.EvalSymlinks. The scan skips listing entries that are links, so the file is the only component left that can be one, and readMetadata has already reported whether the file it read was opened through a link. A file that was not is therefore its own resolved path, which saves the Lstat per path component that filepath.EvalSymlinks would make. A linked file still goes through filepath.EvalSymlinks, so relative, chained and escaping targets resolve, and targets removed since the read fail, exactly as a full walk would.
func skillOrigin(path string, linked bool) (string, error) {
	if !linked {
		return path, nil
	}
	return filepath.EvalSymlinks(path)
}

// errSkillDirectoryLimit marks a skills folder with more entries than discovery accepts.
var errSkillDirectoryLimit = errors.New("skill directory entry limit")

// skillEntries reads a bounded, sorted directory listing. The listing is read before sorting with a limit; a hostile directory must not allocate an unlimited catalog.
func skillEntries(base string) ([]os.DirEntry, error) {
	descriptor, err := unix.Open(base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	directory := os.NewFile(uintptr(descriptor), base)
	defer func() { _ = directory.Close() }()
	// One entry more than the limit tells a full folder from an oversized one.
	entries, err := directory.ReadDir(2001)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > 2000 {
		return nil, errSkillDirectoryLimit
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}
