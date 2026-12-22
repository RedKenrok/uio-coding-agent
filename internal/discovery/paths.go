// Package discovery shares path selection between settings and admitted context.
package discovery

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Paths describes where an invocation started, where its project ends and which AGENTS.md instructions apply. Both settings and admitted context read it, so they always agree on the project.
type Paths struct {
	Start            string `json:"start"`
	Boundary         string `json:"boundary"`
	Kind             string `json:"kind"`
	Agents           string `json:"agents"`
	AgentsOrigin     string `json:"agents_origin"`
	RootAgents       string `json:"root_agents,omitempty"`
	RootAgentsOrigin string `json:"root_agents_origin,omitempty"`
}

// GlobalFolder returns the per-user configuration folder and what it was derived from ("XDG_CONFIG_HOME" or "home"). It never creates the folder, and it rejects a relative base because the result would then depend on the working directory.
func GlobalFolder() (string, string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	origin := "XDG_CONFIG_HOME"
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		base = filepath.Join(home, ".config")
		origin = "home"
	}
	if !filepath.IsAbs(base) {
		return "", origin, errors.New("global configuration base must be an absolute path")
	}
	return filepath.Join(base, "uio"), origin, nil
}

// Project finds the project boundary without looking for instruction files. The walk upwards stops at the first Git marker (a directory or a "gitdir:" file) or at a bare repository. It reads the metadata itself instead of running Git, so no hooks, configuration or environment of Git can influence the result. A marker that exists but is invalid is an error and never lets the search escape to instructions outside the selected project.
func Project(startDirectory string) (Paths, error) {
	start, err := filepath.Abs(startDirectory)
	if err != nil {
		return Paths{}, err
	}
	start, err = filepath.EvalSymlinks(start)
	if err != nil {
		return Paths{}, err
	}
	located := Paths{Start: start, Boundary: start, Kind: "directory"}
	for directory := start; ; directory = filepath.Dir(directory) {
		marker := filepath.Join(directory, ".git")
		markerInfo, err := os.Lstat(marker)
		if err == nil {
			if markerInfo.IsDir() {
				if err := validateGitDirectory(marker); err != nil {
					return located, fmt.Errorf("%s: %w", marker, err)
				}
				located.Boundary, located.Kind = directory, "git"
			} else if markerInfo.Mode().IsRegular() {
				text, err := smallFile(marker)
				if err != nil {
					return located, err
				}
				target, ok := strings.CutPrefix(strings.TrimSpace(text), "gitdir: ")
				if !ok || target == "" || strings.ContainsAny(target, "\r\n") {
					return located, fmt.Errorf("%s: malformed Git marker", marker)
				}
				if !filepath.IsAbs(target) {
					target = filepath.Join(directory, target)
				}
				if err := validateGitDirectory(target); err != nil {
					return located, fmt.Errorf("%s: %w", marker, err)
				}
				located.Boundary, located.Kind = directory, "git"
			} else {
				return located, fmt.Errorf("%s: Git marker must be a directory or regular file", marker)
			}
			// Opening the directory also catches inaccessible markers without invoking Git or hooks.
			if markerInfo.IsDir() {
				markerDirectory, err := os.Open(marker)
				if err != nil {
					return located, err
				}
				_, err = markerDirectory.Readdirnames(1)
				_ = markerDirectory.Close()
				if err != nil && !errors.Is(err, io.EOF) {
					return located, err
				}
			}
			break
		}
		if !os.IsNotExist(err) {
			return located, err
		}
		// A directory with HEAD, objects and refs is a bare repository: it ends the project but has no work tree to search.
		if _, err := os.Stat(filepath.Join(directory, "HEAD")); err == nil {
			if objects, err := os.Stat(filepath.Join(directory, "objects")); err == nil && objects.IsDir() {
				if refs, err := os.Stat(filepath.Join(directory, "refs")); err == nil && refs.IsDir() {
					break
				}
			}
		}
		if directory == filepath.Dir(directory) {
			break
		}
	}
	return located, nil
}

// InProject treats a nested worktree as its own project. Outside Git a directory includes its descendants.
func (paths Paths) InProject(root string) bool {
	if paths.Kind != "directory" {
		return paths.Boundary == root
	}
	relative, err := filepath.Rel(root, paths.Boundary)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, "../")
}

// Locate finds the nearest instructions and, in a Git repository, the Git root instructions without crossing the project boundary.
func Locate(startDirectory string) (Paths, error) {
	located, err := Project(startDirectory)
	if err != nil {
		return located, err
	}
	for _, directory := range located.Directories() {
		path := filepath.Join(directory, "AGENTS.md")
		_, err := os.Lstat(path)
		if err == nil {
			located.Agents = path
			located.AgentsOrigin, err = filepath.EvalSymlinks(path)
			if err != nil {
				return located, err
			}
			break
		}
		if !os.IsNotExist(err) {
			return located, err
		}
	}
	if located.Kind == "git" {
		rootPath := filepath.Join(located.Boundary, "AGENTS.md")
		_, err := os.Lstat(rootPath)
		if err == nil {
			located.RootAgents = rootPath
			located.RootAgentsOrigin, err = filepath.EvalSymlinks(rootPath)
			if err != nil {
				return located, err
			}
		} else if !os.IsNotExist(err) {
			return located, err
		}
	}
	return located, nil
}

// Directories lists the directories from the start up to and including the project boundary, innermost first.
func (paths Paths) Directories() []string {
	var directories []string
	for directory := paths.Start; ; directory = filepath.Dir(directory) {
		directories = append(directories, directory)
		if directory == paths.Boundary || directory == filepath.Dir(directory) {
			return directories
		}
	}
}

// smallFile reads a regular file of at most 4096 bytes. Nonblocking bounded reads keep a malformed marker, such as a FIFO or a huge file, from hanging discovery.
func smallFile(path string) (string, error) {
	descriptor, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	opened := os.NewFile(uintptr(descriptor), path)
	defer func() { _ = opened.Close() }()
	info, err := opened.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("git metadata must be a regular file")
	}
	// One byte more than the limit tells an exact fit from an oversized file.
	content, err := io.ReadAll(io.LimitReader(opened, 4097))
	if err != nil {
		return "", err
	}
	if len(content) > 4096 {
		return "", errors.New("git metadata exceeds 4096 bytes")
	}
	return string(content), nil
}

// validateGitDirectory checks that a directory looks like real Git metadata: a well-formed HEAD, plus objects and config in the common directory. A linked worktree or submodule keeps its objects elsewhere and names that place in "commondir". Checking the shape without running Git keeps hooks and Git configuration out of discovery.
func validateGitDirectory(directory string) error {
	head, err := smallFile(filepath.Join(directory, "HEAD"))
	if err != nil {
		return fmt.Errorf("cannot read Git HEAD: %w", err)
	}
	head = strings.TrimSpace(head)
	valid := strings.HasPrefix(head, "ref: refs/") && len(head) > len("ref: refs/") && !strings.ContainsAny(head, "\r\n")
	// A detached HEAD holds a SHA-1 (40) or SHA-256 (64) hexadecimal object name.
	if !valid && (len(head) == 40 || len(head) == 64) {
		_, err := hex.DecodeString(head)
		valid = err == nil
	}
	if !valid {
		return errors.New("malformed Git HEAD")
	}
	common := directory
	if _, err := os.Stat(filepath.Join(directory, "objects")); os.IsNotExist(err) {
		value, err := smallFile(filepath.Join(directory, "commondir"))
		if err != nil {
			return fmt.Errorf("cannot resolve Git common directory: %w", err)
		}
		common = strings.TrimSpace(value)
		if common == "" || strings.ContainsAny(common, "\r\n") {
			return errors.New("malformed Git common directory")
		}
		if !filepath.IsAbs(common) {
			common = filepath.Join(directory, common)
		}
	}
	for _, name := range []string{"objects", "config"} {
		path := filepath.Join(common, name)
		flags := unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC
		if name == "objects" {
			flags |= unix.O_DIRECTORY
		}
		descriptor, err := unix.Open(path, flags, 0)
		if err != nil {
			return fmt.Errorf("git %s is unavailable: %w", name, err)
		}
		opened := os.NewFile(uintptr(descriptor), path)
		info, err := opened.Stat()
		if err == nil && name == "config" && !info.Mode().IsRegular() {
			err = errors.New("git configuration must be regular")
		}
		if err == nil && name == "objects" {
			var stat unix.Stat_t
			err = unix.Fstatat(descriptor, ".", &stat, 0)
			if err == nil {
				_, err = opened.Readdirnames(1)
				if errors.Is(err, io.EOF) {
					err = nil
				}
			}
		}
		closeError := opened.Close()
		if err != nil {
			return err
		}
		if closeError != nil {
			return closeError
		}
	}

	return nil
}
