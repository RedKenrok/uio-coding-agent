package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPurgeAfterTheModelHeardOfAnUndo protects the purge of a conversation whose user message links to a restore of files: the purge and cleanup remove it, together with queued instructions that no prompt used.
func TestPurgeAfterTheModelHeardOfAnUndo(t *testing.T) {
	for _, arguments := range [][]string{{"delete", "--purge", "example"}, {"cleanup", "--older-than", "0h"}} {
		t.Run(arguments[0], func(t *testing.T) {
			fixture := setup(t)
			gitProject(t, fixture, map[string]string{"a.txt": "one\n", "AGENTS.md": "instructions-marker\n"})
			fakeProvider := delegateRecorder(t, "echo two > a.txt")
			fakeProvider.configure(fixture, "")
			fixture.runReal(0, "--trust", "--name", "example", "edit")
			fixture.runReal(0, "undo", "-c", "example")
			fixture.runReal(0, "-c", "example", "go on")
			if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "AGENTS.md"), []byte("refreshed-marker\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			fixture.runReal(0, "status", "-c", "example", "--refresh")
			fixture.runReal(0, arguments...)
			var conversations, queued int
			if err := fixture.database().QueryRow(`SELECT (SELECT count(*) FROM conversations WHERE name='example'),(SELECT count(*) FROM meta WHERE key LIKE 'instructions_refresh:%')`).Scan(&conversations, &queued); err != nil {
				t.Fatal(err)
			}
			if conversations != 0 || queued != 0 {
				t.Fatal("the purge left rows behind:", conversations, queued)
			}
		})
	}
}

// TestCompactedForkKeepsInheritedSteps protects the steps that a compaction in a fork keeps verbatim when they belong to the parent: the next request holds them like a request of the parent does.
func TestCompactedForkKeepsInheritedSteps(t *testing.T) {
	fixture := setup(t)
	server := newChatServer(t, func(count int, _, _ string) chatReply {
		if count <= 3 {
			return chatReply{commands: []string{fmt.Sprintf("echo result-marker-$((%d+0))", count)}}
		}
		return chatReply{text: "done"}
	})
	server.configure(fixture, "")
	fixture.runReal(0, "--trust", "--name", "original", "run three commands")
	fixture.runReal(0, "fork", "copy", "-c", "original")
	kept := map[string]string{}
	for _, name := range []string{"copy", "original"} {
		fixture.runReal(0, "compact", "-c", name)
		fixture.runReal(0, "-c", name, "go on")
		server.mutex.Lock()
		last := server.requests[len(server.requests)-1]
		server.mutex.Unlock()
		for step := 1; step <= 3; step++ {
			if marker := fmt.Sprintf("result-marker-%d", step); strings.Contains(last, marker) {
				kept[name] += marker + " "
			}
		}
	}
	if kept["original"] == "" || kept["copy"] != kept["original"] {
		t.Fatalf("the fork kept %q, its parent %q", kept["copy"], kept["original"])
	}
}

// TestFailedJSONRunWithOutputFile protects the result of a run that fails with --json and --output: stdout gets it, because it names the run, its cause and its usage, and the file stays as it was.
func TestFailedJSONRunWithOutputFile(t *testing.T) {
	fixture := setup(t)
	target := filepath.Join(fixture.workingDirectory, "answer.json")
	if err := os.WriteFile(target, []byte("earlier"), 0o600); err != nil {
		t.Fatal(err)
	}
	output, _ := fixture.run(4, "--trust", "--json", "--output", target, "--max-steps", "1", "fake:tools")
	var result struct {
		Run   string `json:"run_id"`
		Cause string `json:"cause"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil || result.Run == "" || result.Cause != "limit.steps" {
		t.Fatal(err, output)
	}
	if content, err := os.ReadFile(target); err != nil || string(content) != "earlier" {
		t.Fatal("a failed run changed the file:", string(content), err)
	}
}

// TestNameAfterACrash protects a rename after a run was killed: the lease of a stopped process does not make the conversation busy, while a running one does and is named.
func TestNameAfterACrash(t *testing.T) {
	fixture := setup(t)
	command, _ := paused(fixture, "mid_tool", "fake:tools")
	_, message := fixture.run(3, "name", "example")
	if !strings.Contains(message, fmt.Sprintf("owner PID %d", command.Process.Pid)) {
		t.Fatal("the busy message must name the running process:", message)
	}
	_ = command.Process.Kill()
	// The process was killed on purpose, so its exit error is expected.
	_ = command.Wait()
	fixture.run(0, "name", "example")
	if name := fixture.status().Name; name != "example" {
		t.Fatal(name)
	}
}

// TestCleanupSkipsABlockedConversation protects the other conversations when one cannot be recovered: cleanup removes them, names the blocked one and exits 1.
func TestCleanupSkipsABlockedConversation(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--new", "--trust", "expired")
	command, _ := paused(fixture, "mid_tool", "fake:tools")
	blocked := fixture.status().ID
	_ = command.Process.Kill()
	// The process was killed on purpose, so its exit error is expected.
	_ = command.Wait()
	if _, err := fixture.database().Exec(`UPDATE tool_processes SET supervisor_pid=-1`); err != nil {
		t.Fatal(err)
	}
	_, message := fixture.run(1, "cleanup", "--older-than", "0h")
	if !strings.Contains(message, "conversation "+blocked+" was skipped") {
		t.Fatal(message)
	}
	var remaining string
	if err := fixture.database().QueryRow(`SELECT group_concat(id) FROM conversations`).Scan(&remaining); err != nil || remaining != blocked {
		t.Fatal(remaining, err)
	}
}

// TestContinuePreviousAfterRepeating protects "uio continue -" when the user continues the current conversation again: it still returns to the one before.
func TestContinuePreviousAfterRepeating(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "--name", "one", "first")
	fixture.run(0, "--name", "two", "second")
	fixture.run(0, "continue", "one")
	fixture.run(0, "continue", "two")
	fixture.run(0, "continue", "two")
	fixture.run(0, "continue", "--last")
	fixture.run(0, "continue", "-")
	if name := fixture.status().Name; name != "one" {
		t.Fatal(name)
	}
}
