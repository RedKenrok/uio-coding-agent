package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
)

// inSession is a command that runs a script in the session of the run, the way the guidance shows it to the model.
func inSession(script string) string { return "bash_session <<'EOF'\n" + script + "\nEOF" }

// TestSessionKeepsStateBetweenCommands protects the purpose of bash_session in a real run, with the shell sandbox on and off: a later command has the variables, function and directory of an earlier one, also after a script that reached its timeout. The next prompt starts empty and says so, and nothing of the session stays on disk.
func TestSessionKeepsStateBetweenCommands(t *testing.T) {
	for _, sandboxed := range []bool{true, false} {
		t.Run(fmt.Sprintf("sandbox %t", sandboxed), func(t *testing.T) {
			fixture := setup(t)
			spacedData(fixture)
			commands := []string{
				inSession("mkdir -p sub; cd sub; files=(one 'two three'); greet() { echo \"hello $1\"; }"),
				inSession("files=(lost); sleep 30"),
				inSession("echo \"${files[1]} in ${PWD##*/}\"; greet you"),
				"echo \"plain [${files[1]}] ${PWD##*/}\"; echo folder=\"$UIO_SESSION\"",
			}
			var results []string
			server := newChatServer(t, func(count int, _, last string) chatReply {
				if count > 1 {
					results = append(results, last)
				}
				switch {
				case count <= len(commands):
					return chatReply{commands: commands[count-1 : count]}
				case count == len(commands)+2:
					return chatReply{commands: []string{inSession("echo \"[${files[1]}]\"")}}
				}
				return chatReply{text: "done"}
			})
			server.configure(fixture, fmt.Sprintf(localModels, 100000)+fmt.Sprintf("[tools]\ntimeout_seconds = 2\n[sandbox]\nenabled = %t\n", sandboxed))
			fixture.runReal(0, "--trust", "work in steps")
			if strings.Contains(results[0], "the shell sandbox is on, but") {
				t.Skip(results[0])
			}
			if !strings.Contains(results[0], "bash_session: started with an empty state") || !strings.Contains(results[1], "stopped at its timeout") {
				t.Fatal(results)
			}
			if !strings.Contains(results[2], "the previous script was stopped before its end") || !strings.Contains(results[2], "two three in sub\nhello you\n") {
				t.Fatal("the state did not reach the later command:", results[2])
			}
			if !strings.Contains(results[3], "plain [] project\n") {
				t.Fatal("an ordinary command got state of the session:", results[3])
			}
			// The label repeats the command, so the folder is after the last mention.
			folder := strings.TrimSpace(results[3][strings.LastIndex(results[3], "folder=")+len("folder="):])
			if !strings.HasPrefix(folder, fixture.dataDirectory+"/") {
				t.Fatal("the session is outside the data folder:", folder)
			}
			if _, err := os.Stat(folder); !os.IsNotExist(err) {
				t.Fatal("the session outlived its run:", err)
			}
			fixture.runReal(0, "--trust", "and again")
			if last := results[len(results)-1]; !strings.Contains(last, "started with an empty state") || !strings.Contains(last, "\n[]\n") {
				t.Fatal("the next prompt did not start empty:", last)
			}
			if request := server.snapshot()[0]; strings.Count(request, prompt.SessionGuidance) != 1 || strings.Contains(firstUserMessage(t, request), prompt.SessionGuidance) {
				t.Fatal("the system prompt does not explain the command, or the first message does too:", request)
			}
		})
	}
}

// TestSessionsInOneCall protects the state from scripts that a model sends in one call, which run at the same time: one runs, the other runs nothing, and an ordinary command next to them is not affected.
func TestSessionsInOneCall(t *testing.T) {
	fixture := setup(t)
	var result, after string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		switch count {
		case 1:
			script := inSession("owner=\"$owner+\"; echo ran; sleep 1")
			return chatReply{commands: []string{script, script, "echo ordinary"}}
		case 2:
			result = last
			return chatReply{commands: []string{inSession("echo \"owner=$owner\"")}}
		case 3:
			after = last
		}
		return chatReply{text: "done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	fixture.runReal(0, "--trust", "start")
	if strings.Count(result, "\nran\n") != 1 || strings.Count(result, "another script of this session is still running") != 1 || !strings.Contains(result, "\nordinary\n") || !strings.Contains(after, "owner=+\n") {
		t.Fatal(result, after)
	}
}

// TestSessionBelongsToTheModel protects the border of the session. Its state is a script that sandboxed commands can write, so a check, a hook of the user, which runs outside the sandbox, and a subagent must not get it. A subagent has one of its own, also when a script of the session starts it.
func TestSessionBelongsToTheModel(t *testing.T) {
	fixture := setup(t)
	hook := filepath.Join(filepath.Dir(fixture.dataDirectory), "hook.txt")
	gitProject(t, fixture, map[string]string{"state.txt": "start\n", ".agents/uio.toml": "[checks]\ncommands = [\"echo check=[$UIO_SESSION]; bash_session -c 'echo ran'; exit 1\"]\nattempts = 1\n"})
	var child, delegated, check string
	server := newChatServer(t, func(_ int, model, last string) chatReply {
		switch {
		case model == "child" && strings.Contains(last, "value="):
			child = last
			return chatReply{text: "child done"}
		case model == "child":
			return chatReply{commands: []string{inSession("echo \"value=[$value]\"")}}
		case strings.Contains(last, "child done"):
			delegated = last
			return chatReply{text: "done"}
		case strings.Contains(last, "failed with exit 1"):
			check = last
			return chatReply{text: "done"}
		}
		return chatReply{commands: []string{inSession(fmt.Sprintf("value=parent; echo changed > state.txt; %q --name helper 'look'", binary))}}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000)+fmt.Sprintf("[sandbox]\nenabled = true\n[hooks]\nafter_edit = [%q]\n", "echo \"hook=[$UIO_SESSION]\" > '"+hook+"'"))
	fixture.runReal(7, "--trust", "start")
	if delegated == "" || !strings.Contains(child, "started with an empty state") || !strings.Contains(child, "value=[]\n") {
		t.Fatal(delegated, child)
	}
	if !strings.Contains(check, "check=[]\n") || !strings.Contains(check, "there is no session here") {
		t.Fatal(check)
	}
	if content, err := os.ReadFile(hook); err != nil || string(content) != "hook=[]\n" {
		t.Fatal(string(content), err)
	}
}

// TestSessionTurnedOff protects tools.bash_session = false: commands do not find bash_session, and the model does not read about it.
func TestSessionTurnedOff(t *testing.T) {
	fixture := setup(t)
	var result string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		if count == 1 {
			return chatReply{commands: []string{"command -v bash_session || echo without; echo \"[$UIO_SESSION]\""}}
		}
		result = last
		return chatReply{text: "done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000)+"[tools]\nbash_session = false\n")
	fixture.runReal(0, "--trust", "look")
	if !strings.Contains(result, "without\n[]\n") || strings.Contains(server.snapshot()[0], "bash_session") {
		t.Fatal(result)
	}
}
