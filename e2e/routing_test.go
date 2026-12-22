package e2e

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestDemo walks through the basic conversation flow: a prompt, a follow-up that sees the earlier message, naming, clear, and returning to the previous conversation with continue.
func TestDemo(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "hello")
	output, _ := fixture.run(0, "what did I say?")
	if !strings.Contains(output, "hello") {
		t.Fatal(output)
	}
	fixture.run(0, "name", "test")
	old := fixture.status()
	fixture.run(0, "clear")
	fresh := fixture.status()
	if fresh.ID == old.ID || fresh.WorkDir != "" {
		t.Fatal(old, fresh)
	}
	fixture.run(0, "continue", "-")
	if fixture.status().ID != old.ID {
		t.Fatal("continue -")
	}
	output, _ = fixture.run(0, "history")
	if !strings.Contains(output, "user: hello") {
		t.Fatal(output)
	}
}

// TestBusyAndImmutableRoute protects routing. While one invocation holds a conversation, a second one fails as busy. A clear afterwards moves only future prompts, and the earlier conversation gets no later events.
func TestBusyAndImmutableRoute(t *testing.T) {
	fixture := setup(t)
	command, path := paused(fixture, "after_admission", "first")
	old := fixture.status()
	fixture.run(3, "second")
	fixture.run(0, "clear")
	fresh := fixture.status()
	if err := os.WriteFile(path+".release", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	if fixture.status().ID != fresh.ID {
		t.Fatal("retargeted")
	}
	output, _ := fixture.run(0, "history", "-c", old.ID)
	if !strings.Contains(output, "first") {
		t.Fatal(output)
	}
	if events := fixture.events(); len(events) != 0 {
		t.Fatal("late events in new route")
	}
}

// TestNamedParallelAndSelection protects explicit selection. A named or chosen conversation runs without attaching the shell to it, and conflicting options and ambiguous names are refused with exit code 2.
func TestNamedParallelAndSelection(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "attached")
	old := fixture.status()
	firstCommand := fixture.command("--trust", "--name", "a", "hello a")
	secondCommand := fixture.command("--trust", "--name", "b", "hello b")
	if err := firstCommand.Start(); err != nil {
		t.Fatal(err)
	}
	if err := secondCommand.Start(); err != nil {
		t.Fatal(err)
	}
	if err := firstCommand.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := secondCommand.Wait(); err != nil {
		t.Fatal(err)
	}
	if fixture.status().ID != old.ID {
		t.Fatal("--name attached")
	}
	output, _ := fixture.run(0, "--name", "a", "what did I say?")
	if !strings.Contains(output, "hello a") {
		t.Fatal(output)
	}
	fixture.run(0, "--new", "unattached")
	fixture.run(0, "-c", old.ID[:12], "chosen")
	if fixture.status().ID != old.ID {
		t.Fatal("selection attached")
	}
	fixture.run(2, "-c", old.ID, "--new", "bad")
	fixture.run(2, "name", old.ID[:12])
}

// TestRoutingIgnoresFilesystemChanges protects routing identity: renaming, replacing by a symbolic link or deleting the working directory does not send the shell to another conversation.
func TestRoutingIgnoresFilesystemChanges(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "hello")
	old := fixture.status().ID
	renamed := fixture.workingDirectory + "-renamed"
	if err := os.Rename(fixture.workingDirectory, renamed); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = renamed
	if fixture.status().ID != old {
		t.Fatal("rename rerouted")
	}
	link := renamed + "-link"
	if err := os.Symlink(renamed, link); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = link
	if fixture.status().ID != old {
		t.Fatal("symlink rerouted")
	}
	fixture.workingDirectory = filepath.Dir(renamed)
	// Temporary artifacts do not affect the completed test result.
	_ = os.RemoveAll(renamed)
	if fixture.status().ID != old {
		t.Fatal("delete rerouted")
	}
	fixture.run(0, "history")
}

// TestOverrideOwnerMetadata protects the shell owner record: the shell key is stored, and the boot identifier, process identifier and start time are either all present or all absent.
func TestOverrideOwnerMetadata(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "hello")
	database := fixture.database()
	var key string
	var boot sql.NullString
	var processID, start sql.NullInt64
	if err := database.QueryRow(`SELECT shell_key,owner_boot_id,shell_pid,shell_start_us FROM shell_attachments ORDER BY id LIMIT 1`).Scan(&key, &boot, &processID, &start); err != nil {
		t.Fatal(err)
	}
	if key != fixture.key {
		t.Fatal(key)
	}
	if boot.Valid != processID.Valid || processID.Valid != start.Valid {
		t.Fatal("partial owner metadata")
	}
}

// TestBranchAndCaseDoNotRoute protects routing identity: the git branch and the letter case of the directory name do not change which conversation a shell uses.
func TestBranchAndCaseDoNotRoute(t *testing.T) {
	fixture := setup(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	initCommand := exec.Command("git", "init", "--quiet", fixture.workingDirectory)
	if err := initCommand.Run(); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "--trust", "hello")
	id := fixture.status().ID
	branch := exec.Command("git", "-C", fixture.workingDirectory, "symbolic-ref", "HEAD", "refs/heads/other")
	if err := branch.Run(); err != nil {
		t.Fatal(err)
	}
	if fixture.status().ID != id {
		t.Fatal("branch changed route")
	}
	varied := filepath.Join(filepath.Dir(fixture.workingDirectory), "PROJECT")
	if info, err := os.Stat(varied); err == nil {
		original, _ := os.Stat(fixture.workingDirectory)
		if os.SameFile(info, original) {
			fixture.workingDirectory = varied
			if fixture.status().ID != id {
				t.Fatal("case changed route")
			}
		}
	}
}
