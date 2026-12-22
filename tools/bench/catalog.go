package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// catalogFixture writes the skill catalog of the named benchmark case under the working directory and the global folder. The catalogs are synthetic so artifacts cannot expose the operator's instructions or skill bodies.
func catalogFixture(workingDirectory, folder, kind string) (string, error) {
	project, global := 0, 0
	switch kind {
	case "none", "empty":
	case "global":
		global = 100
	case "combined", "duplicates":
		project, global = 100, 100
	case "maximum":
		project, global = 2000, 2000
	case "deep":
		for name, text := range map[string]string{"HEAD": "ref: refs/heads/main\n", "config": "[core]\nrepositoryformatversion = 0\n"} {
			path := filepath.Join(workingDirectory, ".git", name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return "", err
			}
			if err := os.WriteFile(path, []byte(text), 0600); err != nil {
				return "", err
			}
		}
		if err := os.MkdirAll(filepath.Join(workingDirectory, ".git", "objects"), 0700); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(workingDirectory, "AGENTS.md"), []byte("Synthetic deep-project instructions."), 0600); err != nil {
			return "", err
		}
		workingDirectory = filepath.Join(workingDirectory, strings.Repeat("level/", 40))
		if err := os.MkdirAll(workingDirectory, 0700); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unknown catalog case %q", kind)
	}
	for scope, count := range map[string]int{"project": project, "global": global} {
		base := filepath.Join(workingDirectory, ".agents", "skills")
		if scope == "global" {
			base = filepath.Join(folder, "skills")
		}
		for i := 0; i < count; i++ {
			name := fmt.Sprintf("%s-%04d", scope, i)
			if kind == "duplicates" {
				name = fmt.Sprintf("shared-%04d", i)
			}
			directory := filepath.Join(base, name)
			if err := os.MkdirAll(directory, 0700); err != nil {
				return "", err
			}
			text := fmt.Sprintf("---\nname: %s\ndescription: Synthetic measurement fixture.\ndisable-model-invocation: %t\n---\nSynthetic body.\n", name, i%2 == 0)
			if err := os.WriteFile(filepath.Join(directory, "SKILL.md"), []byte(text), 0600); err != nil {
				return "", err
			}
		}
	}
	return workingDirectory, nil
}
