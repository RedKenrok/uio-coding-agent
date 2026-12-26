package e2e

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// longOutput is a command that prints 22001 lines of about 600 KiB together, which is more than uio keeps in memory, with a line that names the given needle in the middle, where no excerpt shows it. Neighboring lines differ in more than their numbers, so uio cuts them instead of folding them.
func longOutput(needle string) string {
	return fmt.Sprintf(`awk 'BEGIN { for (line = 1; line <= 22000; line++) { print "line " line " of a long " substr("abcdefghijklmnop", line %% 9 + 1, 5); if (line == 11000) print "needle %s" } }'`, needle)
}

// savedReference finds the files that results name.
var savedReference = regexp.MustCompile(`whole output until this run ends: (\$UIO_OUTPUT/\d+\.txt)`)

// savedReferences lists the files that a message names, in order.
func savedReferences(message string) []string {
	var references []string
	for _, match := range savedReference.FindAllStringSubmatch(message, -1) {
		references = append(references, match[1])
	}
	return references
}

// spacedData gives the fixture a data folder with a space in its path, as the default data folder has.
func spacedData(fixture *testFixture) {
	fixture.dataDirectory = filepath.Join(filepath.Dir(fixture.dataDirectory), "data folder")
}

// assertNoOutputFolders checks that no run left its output behind: neither the folder nor the link to it.
func assertNoOutputFolders(t *testing.T, fixture *testFixture) {
	t.Helper()
	folders, err := os.ReadDir(filepath.Join(fixture.dataDirectory, "output"))
	if err != nil || len(folders) != 0 {
		t.Fatal("a run left its output behind:", folders, err)
	}
	if links := outputLinksOf(t, fixture); len(links) != 0 {
		t.Fatal("a run left its link behind:", links)
	}
}

// outputLinksOf lists the links in the user's cache folder that lead to the data folder of the fixture.
func outputLinksOf(t *testing.T, fixture *testFixture) []string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(home, "Library/Caches/uio/o")
	entries, _ := os.ReadDir(folder)
	var links []string
	for _, entry := range entries {
		link := filepath.Join(folder, entry.Name())
		if target, err := os.Readlink(link); err == nil && strings.HasPrefix(target, fixture.dataDirectory+"/") {
			links = append(links, link)
		}
	}
	return links
}

// TestModelReadsWholeOutput protects the purpose of the files: the model finds a line that no excerpt showed, without running the command again, with the shell sandbox on and off. The variable works without quotes although the data folder has a space in its path, and a later prompt resends the first result unchanged.
func TestModelReadsWholeOutput(t *testing.T) {
	for _, sandboxed := range []bool{true, false} {
		t.Run(fmt.Sprintf("sandbox %t", sandboxed), func(t *testing.T) {
			fixture := setup(t)
			spacedData(fixture)
			var cut, found, change string
			server := newChatServer(t, func(count int, _, last string) chatReply {
				switch count {
				case 1:
					return chatReply{commands: []string{longOutput("in-the-middle")}}
				case 2:
					cut = last
					reference := strings.Join(savedReferences(last), " ")
					return chatReply{commands: []string{"grep -c '' " + reference + "; grep '^needle' " + reference}}
				case 3:
					found = last
					return chatReply{commands: []string{"echo changed > $UIO_OUTPUT/1.txt; touch $UIO_OUTPUT/new; echo tried"}}
				case 4:
					change = last
				}
				return chatReply{text: "done"}
			})
			server.configure(fixture, fmt.Sprintf(localModels, 100000)+fmt.Sprintf("[sandbox]\nenabled = %t\n", sandboxed))
			fixture.runReal(0, "--trust", "find it")
			if strings.Contains(cut, "the shell sandbox is on, but") {
				t.Skip(cut)
			}
			if len(savedReferences(cut)) != 1 || strings.Contains(cut, "in-the-middle\n") {
				t.Fatal("the first result must be cut and name one file:", cut)
			}
			if !strings.Contains(found, "22001\nneedle in-the-middle\n") {
				t.Fatal("the model could not read the whole output:", found)
			}
			if sandboxed && strings.Count(change, "Operation not permitted") != 2 {
				t.Fatal("a sandboxed command changed the folder:", change)
			}
			assertNoOutputFolders(t, fixture)
			fixture.runReal(0, "--trust", "and again")
			requests := server.snapshot()
			encoded, err := textutil.EncodeJSON(cut)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(requests[1], string(encoded)) || !strings.Contains(requests[len(requests)-1], string(encoded)) {
				t.Fatal("the later prompt changed the stored result")
			}
		})
	}
}

// TestEachCommandNamesItsOwnOutput protects outputs of commands that run at the same time, including one that is still running when the call returns: every result names a file with its own output.
func TestEachCommandNamesItsOwnOutput(t *testing.T) {
	fixture := setup(t)
	var results, found string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		if count == 1 {
			return chatReply{commands: []string{longOutput("one"), longOutput("two"), "sleep 7; " + longOutput("three")}}
		}
		if found == "" && strings.Contains(last, "needle three\n") && !strings.Contains(last, "omitted") {
			found = last
			return chatReply{text: "done"}
		}
		results += last
		if references := savedReferences(results); len(references) == 3 {
			return chatReply{commands: []string{"grep -H '^needle' " + strings.Join(references, " ")}}
		}
		return chatReply{commands: []string{"sleep 3"}}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	fixture.runReal(0, "--trust", "find them")
	if !strings.Contains(results, "still running when call") {
		t.Fatal("no result arrived late:", results)
	}
	// Each label comes before the file that its result names.
	needles := map[string]string{}
	for _, line := range strings.Split(found, "\n") {
		if path, needle, ok := strings.Cut(line, ":needle "); ok {
			needles[needle] = filepath.Base(path)
		}
	}
	for index, needle := range []string{"one", "two", "three"} {
		_, result, _ := strings.Cut(results, fmt.Sprintf("$ [%d/3]", index+1))
		if references := savedReferences(result); len(references) == 0 || filepath.Base(references[0]) != needles[needle] {
			t.Fatalf("command %s names %v, but its output is in %q", needle, references, needles[needle])
		}
	}
}

// TestStoppedCommandNamesItsOutput protects a command that reaches its timeout: the file holds what it printed until then.
func TestStoppedCommandNamesItsOutput(t *testing.T) {
	fixture := setup(t)
	var stopped, found string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		switch count {
		case 1:
			return chatReply{commands: []string{longOutput("before-the-stop") + "; sleep 30"}}
		case 2:
			stopped = last
			return chatReply{commands: []string{"grep '^needle' " + strings.Join(savedReferences(last), " ")}}
		case 3:
			found = last
		}
		return chatReply{text: "done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000)+"[tools]\ntimeout_seconds = 2\n")
	fixture.runReal(0, "--trust", "find it")
	if !strings.Contains(stopped, "stopped at its timeout") || !strings.Contains(found, "\nneedle before-the-stop\n") {
		t.Fatal(stopped, found)
	}
}

// TestFullOutputFolderKeepsResults protects commands from the limit of the files: a run that reached it gives the same result as before, only without a file.
func TestFullOutputFolderKeepsResults(t *testing.T) {
	fixture := setup(t)
	fixture.limits = "output_files_bytes=400000"
	var result string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		if count == 1 {
			return chatReply{commands: []string{longOutput("lost") + "; ls $UIO_OUTPUT >&2; exit 3"}}
		}
		result = last
		return chatReply{text: "done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	fixture.runReal(0, "--trust", "find it")
	if !strings.Contains(result, "(exit 3, ") || !strings.Contains(result, " omitted, about ") || strings.Contains(result, "whole output") {
		t.Fatal(result)
	}
}

// TestSubagentHasItsOwnOutputFolder protects the border between runs: a subagent gets a folder of its own, and the sandbox keeps it out of the folder of its parent.
func TestSubagentHasItsOwnOutputFolder(t *testing.T) {
	fixture := setup(t)
	parentFolder := filepath.Join(filepath.Dir(fixture.dataDirectory), "project", "parent-folder.txt")
	var child string
	server := newChatServer(t, func(_ int, model, last string) chatReply {
		if model == "child" {
			if strings.Contains(last, "own folder") {
				child = last
				return chatReply{text: "child done"}
			}
			return chatReply{commands: []string{"parent=$(cat parent-folder.txt); [ \"$parent\" != \"$UIO_OUTPUT\" ] && ls $UIO_OUTPUT && echo own folder; ls $parent"}}
		}
		if strings.Contains(last, "child done") {
			return chatReply{text: "done"}
		}
		return chatReply{commands: []string{fmt.Sprintf("echo $UIO_OUTPUT > %q; %q --name helper 'look'", parentFolder, binary)}}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000)+"[sandbox]\nenabled = true\n")
	fixture.runReal(0, "--trust", "start")
	if !strings.Contains(child, "own folder") || !strings.Contains(child, "Operation not permitted") {
		t.Fatal(child)
	}
	assertNoOutputFolders(t, fixture)
}

// TestFailedCheckNamesItsOutput protects the text of a failed check: its cause can be in the part that the excerpt leaves out, and the model reads it in its next step.
func TestFailedCheckNamesItsOutput(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"state.txt": "start\n", "check.sh": longOutput("cause") + "; exit 1\n", ".agents/uio.toml": "[checks]\ncommands = [\"bash check.sh\"]\nattempts = 1\n"})
	var failure, found string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		switch count {
		case 1:
			return chatReply{commands: []string{"echo changed > state.txt"}}
		case 3:
			failure = last
			return chatReply{commands: []string{"grep '^needle' " + strings.Join(savedReferences(last), " ")}}
		case 4:
			found = last
		}
		return chatReply{text: "done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	fixture.runReal(7, "--trust", "change the state")
	if len(savedReferences(failure)) != 1 || !strings.Contains(found, "\nneedle cause\n") {
		t.Fatal(failure, found)
	}
}

// TestOutputFolderAfterAStop protects the disk: an interrupted run removes its output, and what a killed run left behind goes with uio cleanup once it is older than the longest run.
func TestOutputFolderAfterAStop(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGKILL} {
		t.Run(signal.String(), func(t *testing.T) {
			fixture := setup(t)
			spacedData(fixture)
			server := newChatServer(t, func(int, string, string) chatReply {
				return chatReply{commands: []string{longOutput("stopped") + "; touch ready; sleep 30"}}
			})
			server.configure(fixture, fmt.Sprintf(localModels, 100000))
			command := fixture.real("--trust", "start")
			command.Stdout, command.Stderr = io.Discard, io.Discard
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			waitFile(t, filepath.Join(fixture.workingDirectory, "ready"))
			if len(outputLinksOf(t, fixture)) != 1 {
				t.Fatal("the running command has no link to its output folder")
			}
			if err := command.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			// The process is stopped on purpose, so its exit error is expected.
			_ = command.Wait()
			if signal == syscall.SIGKILL {
				folders, err := os.ReadDir(filepath.Join(fixture.dataDirectory, "output"))
				if err != nil || len(folders) != 1 {
					t.Fatal(folders, err)
				}
				folder := filepath.Join(fixture.dataDirectory, "output", folders[0].Name())
				if output, _ := fixture.run(0, "cleanup", "--dry-run", "--json"); strings.Contains(output, folder) {
					t.Fatal("cleanup would remove the output of a run that can still be active:", output)
				}
				old := time.Now().Add(-48 * time.Hour)
				if err = os.Chtimes(folder, old, old); err != nil {
					t.Fatal(err)
				}
				if output, _ := fixture.run(0, "cleanup", "--json"); !strings.Contains(output, folder) {
					t.Fatal("cleanup does not report the folder:", output)
				}
				// The link has no target any more, which the next cleanup finds.
				fixture.run(0, "cleanup")
			}
			assertNoOutputFolders(t, fixture)
		})
	}
}
