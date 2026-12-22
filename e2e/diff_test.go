package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// rangeResult is the JSON of uio diff --all and --since.
type rangeResult struct {
	Runs []struct {
		RunID string `json:"run_id"`
		State string `json:"state"`
	} `json:"runs"`
	Files  []struct{ Path, Status string } `json:"files"`
	Totals struct {
		Files   int `json:"files"`
		Added   int `json:"added_lines"`
		Removed int `json:"removed_lines"`
	} `json:"totals"`
	Omitted []struct {
		Path   string `json:"path"`
		Reason string `json:"reason"`
	} `json:"omitted"`
	Conflicts []struct {
		Path     string `json:"path"`
		RunID    string `json:"run_id"`
		Previous string `json:"previous_run_id"`
	} `json:"conflicts"`
	Warnings []string `json:"warnings"`
	Patch    string   `json:"patch"`
}

// TestDiffAcrossRuns follows one conversation through several runs and checks that the combined views show each file from before its first change to after its last, leave out the user's edits between prompts and undone files, refuse a patch when other work changed a file between two runs, and select the same paths in every view.
func TestDiffAcrossRuns(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", "b.txt": "b\n", "run.sh": "echo\n", "old name.txt": "old\n"})
	fakeProvider := delegateRecorder(t, "")
	fakeProvider.configure(fixture, "")
	prompt := func(command string) string {
		t.Helper()
		fakeProvider.mutex.Lock()
		fakeProvider.command = command
		fakeProvider.mutex.Unlock()
		fixture.runReal(0, "--trust", "edit")
		var run string
		if err := fixture.database().QueryRow(`SELECT run_id FROM file_changes ORDER BY started_at_ms DESC, rowid DESC LIMIT 1`).Scan(&run); err != nil {
			t.Fatal(err)
		}
		return run
	}
	combined := func(code int, arguments ...string) rangeResult {
		t.Helper()
		output, _ := fixture.run(code, append([]string{"diff", "--json"}, arguments...)...)
		var result rangeResult
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatal(output, err)
		}
		return result
	}
	paths := func(result rangeResult) string {
		var names []string
		for _, file := range result.Files {
			names = append(names, file.Path+":"+file.Status)
		}
		return strings.Join(names, ",")
	}

	first := prompt("echo two > a.txt && echo new > 'with space.txt' && echo temporary > temporary.txt && chmod +x run.sh")
	// The user's own edit between prompts, to a file no run touches, must stay out of the combined patch.
	writeProject(t, fixture, map[string]string{"b.txt": "mine\n"})
	second := prompt("echo three > a.txt && rm temporary.txt && mv 'old name.txt' renamed.txt && printf '\\000\\001' > binary.dat")

	all := combined(0, "--all")
	if got := paths(all); got != "a.txt:modified,binary.dat:added,old name.txt:deleted,renamed.txt:added,run.sh:modified,with space.txt:added" {
		t.Fatal(got)
	}
	if len(all.Runs) != 2 || all.Runs[0].RunID != first || all.Runs[1].RunID != second || len(all.Conflicts) != 0 || all.Totals.Files != 6 {
		t.Fatalf("%+v", all)
	}
	if len(all.Omitted) != 1 || all.Omitted[0].Path != "temporary.txt" || all.Omitted[0].Reason != "no_net_change" {
		t.Fatalf("a file added and deleted again must be omitted: %+v", all.Omitted)
	}
	for _, want := range []string{"-one\n+three\n", "old mode 100644\nnew mode 100755", "Binary files", "+++ b/with space.txt"} {
		if !strings.Contains(all.Patch, want) {
			t.Errorf("the combined patch must contain %q:\n%s", want, all.Patch)
		}
	}
	if strings.Contains(all.Patch, "b.txt") || strings.Contains(all.Patch, "two") {
		t.Fatalf("the patch must leave out the user's edit and the intermediate content:\n%s", all.Patch)
	}
	text, _ := fixture.run(0, "diff", "--all")
	if text != all.Patch {
		t.Fatal("text and JSON must show the same patch")
	}
	// Every view must select the same files.
	names, _ := fixture.run(0, "diff", "--all", "--name-only")
	if names != "a.txt\nbinary.dat\nold name.txt\nrenamed.txt\nrun.sh\nwith space.txt\n" {
		t.Fatalf("%q", names)
	}
	stat, _ := fixture.run(0, "diff", "--all", "--stat")
	if !strings.Contains(stat, "6 files changed") || !strings.Contains(stat, "with space.txt") {
		t.Fatal(stat)
	}
	narrow, _ := fixture.run(0, "diff", "--all", "--name-only", "--", "a.txt", "with space.txt")
	if narrow != "a.txt\nwith space.txt\n" {
		t.Fatalf("%q", narrow)
	}
	single, _ := fixture.run(0, "diff", "--run", first, "--name-only", "--", "a.txt")
	if single != "a.txt\n" {
		t.Fatalf("%q", single)
	}

	// A clean text patch must apply in both directions.
	textual, _ := fixture.run(0, "diff", "--all", "--", "a.txt", "with space.txt", "old name.txt", "renamed.txt", "run.sh")
	apply := func(arguments ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"apply"}, arguments...)...)
		command.Dir = fixture.workingDirectory
		command.Stdin = strings.NewReader(textual)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git apply %v: %v: %s", arguments, err, output)
		}
	}
	apply("-R", "-")
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n", "with space.txt": "", "old name.txt": "old\n", "renamed.txt": "", "b.txt": "mine\n"})
	apply("-")
	expectFiles(t, fixture, map[string]string{"a.txt": "three\n", "with space.txt": "new\n", "old name.txt": "", "renamed.txt": "old\n"})
	if info, err := os.Stat(filepath.Join(fixture.workingDirectory, "run.sh")); err != nil || info.Mode()&0o100 == 0 {
		t.Fatal("applying the patch must restore the executable bit", err)
	}

	sinceSecond := combined(0, "--since", second[:8])
	if got := paths(sinceSecond); !strings.HasPrefix(got, "a.txt:modified,binary.dat:added") || strings.Contains(sinceSecond.Patch, "with space") || !strings.Contains(sinceSecond.Patch, "-two\n+three\n") {
		t.Fatal(got, sinceSecond.Patch)
	}
	onlyFirst := combined(0, "--since", first, "--until", first)
	if strings.Contains(onlyFirst.Patch, "three") || !strings.Contains(onlyFirst.Patch, "+two") {
		t.Fatal(onlyFirst.Patch)
	}
	for _, bad := range [][]string{{"--until", first}, {"--since", second, "--until", first}, {"--all", "--since", first}, {"--all", "--run", first}, {"--all", "--stat", "--name-only"}, {"--all", "--json", "--stat"}, {"--all", "--", "missing.txt"}, {"--all", "--", "../a.txt"}, {"--since", "nonexistent"}} {
		fixture.run(2, append([]string{"diff"}, bad...)...)
	}

	// A delete in one run and a re-creation in the next is one modification.
	deleted := prompt("rm 'with space.txt'")
	prompt("echo again > 'with space.txt'")
	recreated := combined(0, "--since", deleted, "--", "with space.txt")
	if paths(recreated) != "with space.txt:modified" || !strings.Contains(recreated.Patch, "-new\n+again\n") {
		t.Fatal(paths(recreated), recreated.Patch)
	}

	// Runs that cancel out leave an empty patch, which is not an error.
	added := prompt("echo z > z.txt")
	removed := prompt("rm z.txt")
	empty, stderr := fixture.run(0, "diff", "--since", added, "--until", removed)
	if empty != "" || !strings.Contains(stderr, "no net change") {
		t.Fatalf("%q %q", empty, stderr)
	}

	// Another writer between two runs breaks the chain, so no combined patch may claim its work.
	writeProject(t, fixture, map[string]string{"a.txt": "user\n"})
	conflicting := prompt("echo four > a.txt")
	conflict := combined(11, "--all")
	if len(conflict.Conflicts) != 1 || conflict.Conflicts[0].Path != "a.txt" || conflict.Conflicts[0].RunID != conflicting || conflict.Conflicts[0].Previous != second || conflict.Patch != "" || len(conflict.Files) != 0 {
		t.Fatalf("%+v", conflict)
	}
	_, stderr = fixture.run(11, "diff", "--all")
	if !strings.Contains(stderr, "a.txt changed between run") || !strings.Contains(stderr, "--run") {
		t.Fatal(stderr)
	}
	fixture.run(0, "diff", "--since", conflicting)

	// An undone run drops out of the range, so the chain holds again; redo brings the conflict back.
	fixture.run(0, "undo")
	expectFiles(t, fixture, map[string]string{"a.txt": "user\n"})
	undone := combined(0, "--all")
	if !strings.Contains(strings.Join(undone.Warnings, "\n"), "is undone and left out") || !strings.Contains(undone.Patch, "+three") {
		t.Fatalf("%+v", undone)
	}
	fixture.run(0, "redo")
	combined(11, "--all")

	// A partial undo leaves out the undone file and says so.
	// The conflict on a.txt is outside this selection, so it must not block the view.
	fixture.run(0, "undo", "--run", second, "--", "binary.dat")
	partial := combined(0, "--all", "--", "binary.dat", "renamed.txt")
	if paths(partial) != "renamed.txt:added" || len(partial.Omitted) != 1 || partial.Omitted[0].Reason != "undone" || !strings.Contains(strings.Join(partial.Warnings, "\n"), "partially undone") {
		t.Fatalf("%+v", partial)
	}
}
