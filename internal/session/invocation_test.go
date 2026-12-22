package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInvocationFlag protects the strict boolean reading of disable-model-invocation: only true and false in any case are accepted, every other value is an error, and an absent flag means false.
func TestInvocationFlag(t *testing.T) {
	for _, value := range []string{"true", "false", "TRUE", "False", "'true'", "1", "yes", "null", "[]", "{}"} {
		t.Run(value, func(t *testing.T) {
			metadata, err := decodeMetadata([]byte("name: demo\ndescription: text\ndisable-model-invocation: "+value+"\n"), "demo")
			valid := strings.EqualFold(value, "true") || strings.EqualFold(value, "false")
			if !valid {
				if err == nil || !strings.Contains(err.Error(), "must be a boolean") {
					t.Fatal(metadata, err)
				}
				return
			}
			if err != nil || metadata.DisableModelInvocation != strings.EqualFold(value, "true") || len(metadata.Warnings) != 0 {
				t.Fatal(metadata, err)
			}
		})
	}
	metadata, err := decodeMetadata([]byte("name: demo\ndescription: text\n"), "demo")
	if err != nil || metadata.DisableModelInvocation {
		t.Fatal(metadata, err)
	}
}

// TestManualSkillDiscovery protects the skill catalog split: manual-only skills are listed apart from model-visible ones, each list has its own limit, and the nearest skills folder wins over an ancestor's.
func TestManualSkillDiscovery(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".git", "objects"), 0700); err != nil {
		t.Fatal(err)
	}
	subdirectory := filepath.Join(root, "sub")
	write := func(base, name string, manual bool) {
		t.Helper()
		path := filepath.Join(base, ".agents/skills", name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		flag := "false"
		if manual {
			flag = "true"
		}
		if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: text\ndisable-model-invocation: "+flag+"\n---\nBODY"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(root, "ancestor", false)
	write(subdirectory, "a-manual", true)
	discovered, err := discoverLimits(subdirectory, true, 65536, 1)
	if err != nil || len(discovered.Skills) != 0 || len(discovered.ManualSkills) != 1 || discovered.SkillsPath != filepath.Join(subdirectory, ".agents/skills") {
		t.Fatal(discovered, err)
	}
	write(subdirectory, "b-manual", true)
	write(subdirectory, "c-visible", false)
	discovered, err = discoverLimits(subdirectory, true, 65536, 1)
	if err != nil || len(discovered.Skills) != 1 || discovered.Skills[0].Name != "c-visible" || len(discovered.ManualSkills) != 1 {
		t.Fatal(discovered, err)
	}
	for _, tools := range []bool{false, true} {
		limit := 1
		if tools {
			limit = 0
		}
		discovered, err = discoverLimits(subdirectory, tools, 65536, limit)
		if err != nil || len(discovered.Skills)+len(discovered.ManualSkills) != 0 {
			t.Fatal(discovered, err)
		}
	}
}

// TestSkillRequest protects that only a leading "/skill:" command is an invocation, not a quoted or embedded example.
func TestSkillRequest(t *testing.T) {
	for _, testCase := range []struct {
		prompt    string
		name      string
		requested bool
	}{
		{"/skill:demo check this", "demo", true},
		{"\n /skill:日本語\ncheck", "日本語", true},
		{"/skill:", "", true},
		{"Explain /skill:demo", "", false},
		{"`/skill:demo`", "", false},
		{"", "", false},
	} {
		name, requested := SkillRequest(testCase.prompt)
		if name != testCase.name || requested != testCase.requested {
			t.Fatal(testCase, name, requested)
		}
	}
}
