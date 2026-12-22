package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
)

// gitOperations are the files and folders whose presence in a Git directory means that an operation is unfinished, with the file that lists what continuing it would do. Several mark the same operation.
var gitOperations = []struct{ marker, name, steps string }{
	{"rebase-merge", "rebase", "rebase-merge/git-rebase-todo"},
	{"rebase-apply", "rebase", "rebase-apply/next"},
	{"sequencer", "cherry-pick or revert", "sequencer/todo"},
	{"CHERRY_PICK_HEAD", "cherry-pick or revert", "sequencer/todo"},
	{"REVERT_HEAD", "cherry-pick or revert", "sequencer/todo"},
	{"BISECT_LOG", "bisect", "BISECT_RUN"},
}

// GitOperation is an unfinished Git operation in a repository of the project.
type GitOperation struct {
	// Repository is the folder that holds the .git, or the Git directory itself for a linked work tree.
	Repository string
	Name       string
}

// GitOperations finds the unfinished Git operations of the project's repositories, each with a mark of its remaining steps. Commands need to write this state to rebase at all, but a planted "exec" step would run a program when the user continues, so the run compares the state before and after its commands.
func (policy Policy) GitOperations() map[GitOperation]string {
	directories := append([]string{}, policy.GitDirectories...)
	if policy.found != nil {
		for _, repository := range policy.found().repositories {
			directories = append(directories, filepath.Join(repository, ".git"))
		}
	}
	operations := map[GitOperation]string{}
	for _, directory := range directories {
		repository := directory
		if filepath.Base(directory) == ".git" {
			repository = filepath.Dir(directory)
		}
		for _, operation := range gitOperations {
			if _, err := os.Lstat(filepath.Join(directory, operation.marker)); err != nil {
				continue
			}
			steps, _ := os.ReadFile(filepath.Join(directory, operation.steps))
			digest := sha256.Sum256(steps)
			operations[GitOperation{repository, operation.name}] = hex.EncodeToString(digest[:])
		}
	}
	return operations
}
