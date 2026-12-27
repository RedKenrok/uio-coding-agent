package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// inSession is a command that runs a script in the session of the run through Bash, as a model does that knows the command from elsewhere.
func inSession(script string) string { return "bash_session <<'EOF'\n" + script + "\nEOF" }

// sessionCall is a call to the tool bash_session.
func sessionCall(script string) chatCall {
	return chatCall{name: "bash_session", arguments: map[string]any{"script": script, "timeout_seconds": nil, "verbatim": nil}}
}

// requestParts splits a Chat Completions request into the names of its tools and the text of its messages.
func requestParts(t *testing.T, request string) (tools []string, messages string) {
	t.Helper()
	var payload struct {
		Messages json.RawMessage
		Tools    []struct{ Function struct{ Name string } }
	}
	if err := json.Unmarshal([]byte(request), &payload); err != nil {
		t.Fatal(err)
	}
	for _, tool := range payload.Tools {
		tools = append(tools, tool.Function.Name)
	}
	return tools, string(payload.Messages)
}

// TestSessionKeepsStateBetweenCalls protects the purpose of bash_session in a real run, with the shell sandbox on and off: a later script has the variables, function and directory of an earlier one, also after a script that reached its timeout, and whether it came through the tool or as a command through Bash. The next prompt starts empty and says so, and nothing of the session stays on disk. The model reads about the tool only in its declaration.
func TestSessionKeepsStateBetweenCalls(t *testing.T) {
	for _, sandboxed := range []bool{true, false} {
		t.Run(fmt.Sprintf("sandbox %t", sandboxed), func(t *testing.T) {
			fixture := setup(t)
			spacedData(fixture)
			replies := []chatReply{
				{calls: []chatCall{sessionCall("mkdir -p sub; cd sub; files=(one 'two three'); greet() { echo \"hello $1\"; }")}},
				{commands: []string{inSession("files=(lost); sleep 30")}},
				{commands: []string{inSession("echo \"${files[1]} in ${PWD##*/}\"; count=2")}},
				{calls: []chatCall{sessionCall("greet you\necho \"count=$count\"")}},
				{commands: []string{"echo \"plain [${files[1]}] ${PWD##*/}\"; echo folder=\"$UIO_SESSION\""}},
			}
			var results []string
			server := newChatServer(t, func(count int, _, last string) chatReply {
				if count > 1 {
					results = append(results, last)
				}
				switch {
				case count <= len(replies):
					return replies[count-1]
				case count == len(replies)+2:
					return chatReply{calls: []chatCall{sessionCall("echo \"[${files[1]}]\"")}}
				}
				return chatReply{text: "done"}
			})
			server.configure(fixture, fmt.Sprintf(localModels, 100000)+fmt.Sprintf("[tools]\ntimeout_seconds = 2\n[sandbox]\nenabled = %t\n", sandboxed))
			_, shown := fixture.runReal(0, "--trust", "work in steps")
			if strings.Contains(results[0], "the shell sandbox is on, but") {
				t.Skip(results[0])
			}
			if !strings.Contains(results[0], "bash_session: started with an empty state") || !strings.Contains(results[1], "stopped at its timeout") {
				t.Fatal(results)
			}
			if !strings.Contains(results[2], "the previous script was stopped before its end") || !strings.Contains(results[2], "two three in sub\n") {
				t.Fatal("the state did not reach the later command:", results[2])
			}
			if !strings.HasPrefix(results[3], "$ greet you ... (exit 0") || !strings.HasSuffix(results[3], "\nhello you\ncount=2\n") {
				t.Fatal("the state did not reach the later call:", results[3])
			}
			if !strings.Contains(results[4], "plain [] project\n") {
				t.Fatal("an ordinary command got state of the session:", results[4])
			}
			// The label repeats the command, so the folder is after the last mention.
			folder := strings.TrimSpace(results[4][strings.LastIndex(results[4], "folder=")+len("folder="):])
			if !strings.HasPrefix(folder, fixture.dataDirectory+"/") {
				t.Fatal("the session is outside the data folder:", folder)
			}
			if _, err := os.Stat(folder); !os.IsNotExist(err) {
				t.Fatal("the session outlived its run:", err)
			}
			history, _ := fixture.runReal(0, "history")
			for name, text := range map[string]string{"terminal": shown, "history": history} {
				if !strings.Contains(text, "> greet you") || strings.Contains(text, "SCRIPT") {
					t.Fatal("the "+name+" does not show the script alone:", text)
				}
			}
			fixture.runReal(0, "--trust", "and again")
			if last := results[len(results)-1]; !strings.Contains(last, "started with an empty state") || !strings.Contains(last, "\n[]\n") {
				t.Fatal("the next prompt did not start empty:", last)
			}
			if tools, messages := requestParts(t, server.snapshot()[0]); !slices.Equal(tools, []string{"bash", "bash_session"}) || strings.Contains(messages, "bash_session") {
				t.Fatal("the tool is not declared, or a message names it:", tools, messages)
			}
		})
	}
}

// TestSessionScriptsRunInOrder protects scripts that a model sends at once: each has the state of the one before, whether they are commands of one call, a list sent to the tool, or several calls of one turn. An ordinary command next to them runs too. A script that fails or reaches its timeout does not stop the next one, which gets its full timeout.
func TestSessionScriptsRunInOrder(t *testing.T) {
	step := func(name string) string {
		return "sleep 0.1; steps=\"${steps}" + name + "\"; echo \"steps=$steps\""
	}
	list := func(scripts ...string) chatReply {
		return chatReply{calls: []chatCall{{"bash_session", map[string]any{"commands": scripts, "timeout_seconds": 2}}}}
	}
	for name, testCase := range map[string]struct {
		reply  chatReply
		want   []string
		rounds int
	}{
		"commands":       {chatReply{commands: []string{inSession(step("a")), inSession(step("b")), inSession(step("c")), "echo ordinary"}}, []string{"\nsteps=abc\n", "\nordinary\n"}, 3},
		"list":           {list(step("a"), step("b"), step("c")), []string{"\nsteps=abc\n"}, 3},
		"calls":          {chatReply{calls: []chatCall{sessionCall(step("a")), {"bash", map[string]any{"commands": []string{inSession(step("b"))}}}, sessionCall(step("c"))}}, []string{"\nsteps=abc\n"}, 3},
		"called by name": {list(step("a"), inSession(step("b")), step("c")), []string{"\nsteps=abc\n"}, 1},
		"failure":        {list(step("a")+"; exit 3", step("b")), []string{"(exit 3,", "\nsteps=ab\n"}, 1},
		"timeout":        {list(step("a"), "sleep 30", "sleep 1.2; echo \"slow=$steps\""), []string{"stopped at its timeout", "\nslow=a\n"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := setup(t)
			var results []string
			server := newChatServer(t, func(count int, _, last string) chatReply {
				if count%2 == 1 {
					return testCase.reply
				}
				results = append(results, last)
				return chatReply{text: "done"}
			})
			server.configure(fixture, fmt.Sprintf(localModels, 100000))
			// Without the order, which script runs first is random, so one lucky run says little.
			for range testCase.rounds {
				fixture.runReal(0, "--trust", "start")
			}
			if len(results) != testCase.rounds {
				t.Fatal(results)
			}
			for _, result := range results {
				for _, want := range testCase.want {
					if !strings.Contains(result, want) {
						t.Fatalf("want %q in:\n%s", want, result)
					}
				}
			}
		})
	}
}

// TestSessionOptionsThroughTheTool protects a model that sends an option of the command to the tool: the option works with and without the name of the command, and the lines after it still run in the session.
func TestSessionOptionsThroughTheTool(t *testing.T) {
	fixture := setup(t)
	scripts := []string{"first=1", "--list", "--reset", "bash_session --list", "second=2", "bash_session --reset\nthird=3", "--list", "-c 'echo \"third=$third\"'"}
	var results []string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		if count > 1 {
			results = append(results, last)
		}
		if count <= len(scripts) {
			return chatReply{calls: []chatCall{sessionCall(scripts[count-1])}}
		}
		return chatReply{text: "done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	fixture.runReal(0, "--trust", "start")
	for index, want := range map[int]string{1: "variable: first (", 2: "bash_session: the state is now empty\n", 3: "The session is empty.\n", 5: "bash_session: the state is now empty\n", 6: "variable: third (", 7: "\nthird=3\n"} {
		if !strings.Contains(results[index], want) {
			t.Errorf("%q: want %q in:\n%s", scripts[index], want, results[index])
		}
	}
	if strings.Contains(results[6], "second") {
		t.Error("the reset kept a variable:", results[6])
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

// TestSessionAcrossCompaction protects a session during a compaction, with the shell sandbox on and off: the state stays, and the compacted history names its directory, variables and functions but no value, although the summary says nothing about them. A compaction in the next prompt, which has no state, does not speak of it.
func TestSessionAcrossCompaction(t *testing.T) {
	for _, sandboxed := range []bool{true, false} {
		t.Run(fmt.Sprintf("sandbox %t", sandboxed), func(t *testing.T) {
			fixture := setup(t)
			turns, asked := 0, false
			var kept string
			server := newChatServer(t, func(_ int, _, last string) chatReply {
				turns++
				switch {
				case turns == 1:
					return chatReply{calls: []chatCall{sessionCall("mkdir -p sub; cd sub; label=hidden-value; greet() { echo \"hello $1\"; }")}}
				case turns <= 9:
					return chatReply{text: "working " + strings.Repeat("filler ", 1500), commands: []string{"true"}}
				case !asked:
					asked = true
					return chatReply{calls: []chatCall{sessionCall("greet \"$label in ${PWD##*/}\"")}}
				}
				if kept == "" {
					kept = last
				}
				return chatReply{text: "done"}
			})
			server.configure(fixture, fmt.Sprintf(localModels, 30000)+fmt.Sprintf("[sandbox]\nenabled = %t\n", sandboxed))
			output, _ := fixture.runReal(0, "--trust", "--json", "task")
			if strings.Contains(server.snapshot()[1], "the shell sandbox is on, but") {
				t.Skip("the shell sandbox does not work here")
			}
			if len(decodeEnvelope(t, output).Compactions) == 0 {
				t.Fatal("no compaction", output)
			}
			if !strings.Contains(kept, "\nhello hidden-value in sub\n") {
				t.Fatal("the state did not survive the compaction:", kept)
			}
			// starts are the texts of the compacted starts in the store, in order.
			starts := func() []string {
				rows, err := fixture.database().Query(`SELECT payload_json FROM events WHERE kind='context_compacted' ORDER BY id`)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = rows.Close() }()
				var texts []string
				for rows.Next() {
					var text string
					if err = rows.Scan(&text); err != nil {
						t.Fatal(err)
					}
					texts = append(texts, text)
				}
				if err = rows.Err(); err != nil {
					t.Fatal(err)
				}
				return texts
			}
			before := starts()
			if first := before[0]; !strings.Contains(first, "The state of bash_session is still there until this run ends. Directory: ") || !strings.Contains(first, "/sub. Variables: label. Functions: greet.") || strings.Contains(first, "hidden-value") {
				t.Fatal("the compacted start does not describe the session:", first)
			}
			turns = 1
			fixture.runReal(0, "--trust", "--json", "next")
			after := starts()
			if len(after) == len(before) || strings.Contains(after[len(after)-1], "The state of bash_session") {
				t.Fatal("a run without state describes one:", len(after), len(before))
			}
		})
	}
}

// TestSessionTurnedOff protects tools.bash_session = false: the conversation declares bash alone, commands do not find bash_session, and a call to the tool runs nothing and says why.
func TestSessionTurnedOff(t *testing.T) {
	fixture := setup(t)
	var results []string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		results = append(results, last)
		switch count {
		case 1:
			return chatReply{commands: []string{"command -v bash_session || echo without; echo \"[$UIO_SESSION]\""}}
		case 2:
			return chatReply{calls: []chatCall{sessionCall("echo ran")}}
		}
		return chatReply{text: "done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000)+"[tools]\nbash_session = false\n")
	fixture.runReal(0, "--trust", "look")
	if !strings.Contains(results[1], "without\n[]\n") || strings.Contains(server.snapshot()[0], "bash_session") {
		t.Fatal(results)
	}
	if !strings.Contains(results[2], "bash_session is turned off. Nothing ran.") {
		t.Fatal(results[2])
	}
}

// TestSessionSettingChanges protects a conversation whose setting changes: the declaration stays as the first message froze it and no notice speaks of it. Turned off, a call runs nothing. Turned on, the model does not hear of the tool, but a call works. An unknown tool is answered with the tools that work.
func TestSessionSettingChanges(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("first %t", first), func(t *testing.T) {
			fixture := setup(t)
			var results []string
			server := newChatServer(t, func(count int, _, last string) chatReply {
				results = append(results, last)
				if count%2 == 1 {
					return chatReply{calls: []chatCall{{"read_file", map[string]any{"path": "a"}}, sessionCall("value=kept; echo \"value=$value\"")}}
				}
				return chatReply{text: "done"}
			})
			server.configure(fixture, fmt.Sprintf(localModels, 100000))
			fixture.runReal(0, "--trust", "--set", fmt.Sprintf("tools.bash_session=%t", first), "one")
			fixture.runReal(0, "--set", fmt.Sprintf("tools.bash_session=%t", !first), "two")
			requests := server.snapshot()
			if len(requests) != 4 {
				t.Fatal(len(requests), results)
			}
			want := []string{"bash"}
			if first {
				want = append(want, "bash_session")
			}
			for _, request := range requests {
				if tools, _ := requestParts(t, request); !slices.Equal(tools, want) {
					t.Fatal(tools, want)
				}
			}
			if strings.Contains(results[2], "bash_session") {
				t.Fatal("a notice names the tool:", results[2])
			}
			ran, refused := results[1], results[3]
			if !first {
				ran, refused = refused, ran
			}
			if !strings.Contains(ran, "\nvalue=kept\n") || !strings.Contains(refused, "bash_session is turned off. Nothing ran.") {
				t.Fatal(results)
			}
			_, messages := requestParts(t, requests[1])
			if both := strings.Contains(messages, "The tools are bash and bash_session."); both != first {
				t.Fatal("the answer to an unknown tool names the wrong tools:", messages)
			}
		})
	}
}

// TestSessionToolWithoutAccess protects a start without tools: both tools are declared, a call to bash_session is refused like one to bash, and after a grant it works.
func TestSessionToolWithoutAccess(t *testing.T) {
	fixture := setup(t)
	var results []string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		results = append(results, last)
		if count%2 == 1 {
			return chatReply{calls: []chatCall{sessionCall("echo \"value=ran\"")}}
		}
		return chatReply{text: "done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	fixture.runReal(0, "--tools=off", "one")
	fixture.runReal(0, "--trust", "--tools=on", "two")
	if !strings.Contains(results[1], "Tool access is revoked for this turn; the command was not run.") || !strings.Contains(results[3], "\nvalue=ran\n") {
		t.Fatal(results)
	}
	if tools, _ := requestParts(t, server.snapshot()[0]); !slices.Equal(tools, []string{"bash", "bash_session"}) || strings.Contains(results[2], "bash_session") {
		t.Fatal(tools, results[2])
	}
}
