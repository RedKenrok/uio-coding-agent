package bash

import (
	"encoding/json"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/netproxy"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash/bashcall"
)

// TestCommandsRefusesMisshapedCalls protects that every mistake in the model's call is an argument error whose message names the problem, so the loop can hand it back to the model instead of failing the run, and that a well-formed call still passes.
func TestCommandsRefusesMisshapedCalls(t *testing.T) {
	tool := Tool{Enabled: true}
	for _, testCase := range []struct {
		name, toolName, arguments, want string
	}{
		{name: "number as list", arguments: `{"commands":5}`, want: "commands holds a JSON number, but it must be an array of non-empty strings"},
		{name: "empty string", arguments: `{"commands":""}`, want: "no command may be empty"},
		{name: "broken encoded list", arguments: `{"commands":"[\"cat a.txt\", \"timeout_seconds\": 60]"}`, want: "commands holds a JSON string, but it must be an array of non-empty strings"},
		{name: "number in list", arguments: `{"commands":["pwd",1]}`, want: "commands holds a JSON number, but it must be an array of non-empty strings"},
		{name: "unknown field", arguments: `{"commands":["pwd"],"cwd":"/"}`, want: `unknown field "cwd"`},
		{name: "empty list", arguments: `{"commands":[]}`, want: "at least one command"},
		{name: "empty command", arguments: `{"commands":["pwd",""]}`, want: "no command may be empty"},
		{name: "zero timeout", arguments: `{"commands":["pwd"],"timeout_seconds":0}`, want: "timeout_seconds must be a positive integer or null"},
		{name: "undeclared tool", toolName: "python", arguments: `{"code":"print(1)"}`, want: `Unknown tool "python"`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			name := testCase.toolName
			if name == "" {
				name = "bash"
			}
			_, err := tool.Commands(core.Call{Name: name, Arguments: json.RawMessage(testCase.arguments)})
			var argumentError *core.ArgumentError
			if !errors.As(err, &argumentError) || !strings.Contains(argumentError.Message, testCase.want) || !strings.Contains(argumentError.Message, "Nothing ran.") {
				t.Fatalf("got %v, want an argument error containing %q", err, testCase.want)
			}
		})
	}
	commands, err := tool.Commands(core.Call{Name: "bash", Arguments: json.RawMessage(`{"commands":["pwd","ls"],"timeout_seconds":null,"verbatim":null}`)})
	if err != nil || !slices.Equal(commands, []string{"pwd", "ls"}) {
		t.Fatal(commands, err)
	}
}

// TestCommandsRefusesPatchToolWhenOff protects that a call to apply_patch as a tool is refused like any undeclared tool when the run leaves apply_patch out, and runs otherwise.
func TestCommandsRefusesPatchToolWhenOff(t *testing.T) {
	call := core.Call{Name: "apply_patch", Arguments: json.RawMessage(`{"patch":"*** Begin Patch\n*** End Patch"}`)}
	_, err := Tool{Enabled: true, EditFormat: "none"}.Commands(call)
	var argumentError *core.ArgumentError
	if !errors.As(err, &argumentError) || !strings.Contains(argumentError.Message, `Unknown tool "apply_patch"`) {
		t.Fatal(err)
	}
	if commands, err := (Tool{Enabled: true, EditFormat: "apply_patch"}).Commands(call); err != nil || len(commands) != 1 {
		t.Fatal(commands, err)
	}
}

// TestCommandsAcceptsAString protects that a string in commands runs instead of costing the model a step: a plain string is one command, and a string that encodes an array of strings is that array. A shell test that starts with a bracket stays one command.
func TestCommandsAcceptsAString(t *testing.T) {
	tool := Tool{Enabled: true}
	for _, testCase := range []struct {
		arguments string
		want      []string
	}{
		{`{"commands":"cd sub && ls -la"}`, []string{"cd sub && ls -la"}},
		{`{"commands":"[\"pwd\",\"ls\"]","timeout_seconds":null}`, []string{"pwd", "ls"}},
		{`{"commands":"[ -f a.txt ] && echo yes"}`, []string{"[ -f a.txt ] && echo yes"}},
	} {
		call := core.Call{Name: "bash", Arguments: json.RawMessage(testCase.arguments)}
		commands, err := tool.Commands(call)
		if err != nil || !slices.Equal(commands, testCase.want) || !slices.Equal(bashcall.Commands(call), testCase.want) {
			t.Errorf("%s: got %q and %q, %v; want %q", testCase.arguments, commands, bashcall.Commands(call), err, testCase.want)
		}
	}
}

// TestCommandsJoinsASplitHeredoc protects that a heredoc a model split into one entry per line runs as one command, and that entries which only look like a heredoc (<< inside quotes, in a comment or as a shift), or one that never closes, are left alone.
func TestCommandsJoinsASplitHeredoc(t *testing.T) {
	tool := Tool{Enabled: true}
	for _, testCase := range []struct {
		name     string
		commands []string
		want     []string
	}{
		{"split patch", []string{"apply_patch <<'EOF'", "*** Begin Patch", "*** Update File: a.txt", "@@", "-one", "+1", "*** End Patch", "EOF", "cat a.txt"}, []string{"apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: a.txt\n@@\n-one\n+1\n*** End Patch\nEOF", "cat a.txt"}},
		{"tab indented close", []string{"cat <<-END > b.txt", "\tline", "\tEND"}, []string{"cat <<-END > b.txt\n\tline\n\tEND"}},
		{"closed inside one entry", []string{"cat <<EOF > c.txt\nx\nEOF", "EOF"}, []string{"cat <<EOF > c.txt\nx\nEOF", "EOF"}},
		{"never closed", []string{"cat <<EOF", "x", "y"}, []string{"cat <<EOF", "x", "y"}},
		{"here-string", []string{"grep a <<< EOF", "EOF"}, []string{"grep a <<< EOF", "EOF"}},
		{"inside double quotes", []string{`rg "x << mask" src`, "mask"}, []string{`rg "x << mask" src`, "mask"}},
		{"inside single quotes", []string{"echo 'a << EOF'", "EOF"}, []string{"echo 'a << EOF'", "EOF"}},
		{"in a comment", []string{"ls # see << EOF", "EOF"}, []string{"ls # see << EOF", "EOF"}},
		{"shift operator", []string{"echo $((1 << BITS))", "BITS"}, []string{"echo $((1 << BITS))", "BITS"}},
		{"double-quoted word", []string{`cat <<"END"`, "$HOME", "END"}, []string{"cat <<\"END\"\n$HOME\nEND"}},
		{"after a quoted argument", []string{`grep "a b" <<-EOF`, "\tline", "\tEOF"}, []string{"grep \"a b\" <<-EOF\n\tline\n\tEOF"}},
		{"shift operator", []string{"echo $((1 << 2))", "ls"}, []string{"echo $((1 << 2))", "ls"}},
	} {
		arguments, _ := json.Marshal(map[string]any{"commands": testCase.commands})
		call := core.Call{Name: "bash", Arguments: arguments}
		commands, err := tool.Commands(call)
		if err != nil || !slices.Equal(commands, testCase.want) || !slices.Equal(bashcall.Commands(call), testCase.want) {
			t.Errorf("%s: got %q, %v; want %q", testCase.name, commands, err, testCase.want)
		}
	}
}

// TestCommandsWithToolsDisabledFailsTheRun protects that a tool built without execution reports a plain error: that is a configuration problem, not the model's, so it must not be answered as a refused call.
func TestCommandsWithToolsDisabledFailsTheRun(t *testing.T) {
	_, err := Tool{}.Commands(core.Call{Name: "bash", Arguments: json.RawMessage(`{"commands":["pwd"]}`)})
	var argumentError *core.ArgumentError
	if err == nil || errors.As(err, &argumentError) {
		t.Fatal(err)
	}
}

// TestPatchToolRunsAsBash protects that a call to apply_patch as a tool runs instead of being refused: a patch as a string or as the one field of an object becomes a heredoc that gives apply_patch the patch byte for byte, and Bash arguments under that name run as Bash.
func TestPatchToolRunsAsBash(t *testing.T) {
	tool := Tool{Enabled: true}
	patch := "*** Begin Patch\n*** Update File: a.txt\n-$HOME 'x'\nPATCH\n+\x60y\x60\n*** End Patch"
	encoded, _ := json.Marshal(patch)
	for _, arguments := range []string{string(encoded), `{"patch":` + string(encoded) + `}`, `{"input":` + string(encoded) + `}`} {
		call := core.Call{Name: "apply_patch", Arguments: json.RawMessage(arguments)}
		commands, err := tool.Commands(call)
		if err != nil || len(commands) != 1 || !strings.HasPrefix(commands[0], "apply_patch <<'PATCH_END'\n") || !slices.Equal(bashcall.Commands(call), commands) {
			t.Fatalf("%s: got %q, %v", arguments, commands, err)
		}
		// The shell must hand over the patch unchanged, so the heredoc is run with cat in place of apply_patch.
		output, err := exec.Command("sh", "-c", "cat"+strings.TrimPrefix(commands[0], "apply_patch")).Output()
		if err != nil || string(output) != patch+"\n" {
			t.Fatalf("%s: the shell gave %q, %v", arguments, output, err)
		}
	}
	commands, err := tool.Commands(core.Call{Name: "applypatch", Arguments: json.RawMessage(`{"commands":["pwd"],"timeout_seconds":5}`)})
	if err != nil || !slices.Equal(commands, []string{"pwd"}) {
		t.Fatal(commands, err)
	}
	if _, err := tool.Commands(core.Call{Name: "apply_patch", Arguments: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("a call without a patch or commands ran")
	}
}

// TestPatchToolTakesBashOptions protects that a patch sent to apply_patch as a tool runs when the model adds the options of the Bash schema, also when they arrive as text because the tool is not declared, and that an unreadable option or an unknown field next to the patch is still refused.
func TestPatchToolTakesBashOptions(t *testing.T) {
	const wrapped = "apply_patch <<'EOF'\n*** Begin Patch\n*** Add File: a.txt\n+<one> & two\n*** End Patch\nEOF"
	encoded, _ := json.Marshal(wrapped)
	want := []string{"apply_patch <<'PATCH'\n" + wrapped + "\nPATCH"}
	for _, testCase := range []struct {
		name, options string
		timeout       int
		verbatim      bool
	}{
		{"apply_patch", `"timeout_seconds":30,"verbatim":true`, 30, true},
		{"apply_patch", `"timeout_seconds":"30","verbatim":"false"`, 30, false},
		{"applypatch", `"timeout_seconds":"null","verbatim":"True"`, 0, true},
		{"applypatch", `"timeout_seconds":null,"verbatim":null`, 0, false},
	} {
		call := core.Call{Name: testCase.name, Arguments: json.RawMessage(`{"command":` + string(encoded) + "," + testCase.options + "}")}
		commands, err := Tool{Enabled: true}.Commands(call)
		if err != nil || !slices.Equal(commands, want) || !slices.Equal(bashcall.Commands(call), want) {
			t.Fatalf("%s: got %q, %v", testCase.options, commands, err)
		}
		parsed, err := decode(call)
		if err != nil {
			t.Fatal(err)
		}
		timeout := 0
		if parsed.Timeout != nil {
			timeout = *parsed.Timeout
		}
		if timeout != testCase.timeout || (parsed.Verbatim != nil && *parsed.Verbatim) != testCase.verbatim {
			t.Fatalf("%s: got timeout %d and verbatim %v", testCase.options, timeout, parsed.Verbatim)
		}
	}
	commands, err := Tool{Enabled: true}.Commands(core.Call{Name: "apply_patch", Arguments: json.RawMessage(`{"commands":"pwd","timeout_seconds":"5"}`)})
	if err != nil || !slices.Equal(commands, []string{"pwd"}) {
		t.Fatal(commands, err)
	}
	for _, field := range []string{`"timeout_seconds":"soon"`, `"timeout_seconds":"-1"`, `"directory":"/tmp"`} {
		if _, err := (Tool{Enabled: true}).Commands(core.Call{Name: "apply_patch", Arguments: json.RawMessage(`{"command":` + string(encoded) + "," + field + "}")}); err == nil {
			t.Fatalf("%s: the call ran", field)
		}
	}
	// Only the undeclared tool gets this leniency: a call to bash has a schema to follow.
	if _, err := (Tool{Enabled: true}).Commands(core.Call{Name: "bash", Arguments: json.RawMessage(`{"commands":["pwd"],"timeout_seconds":"5"}`)}); err == nil {
		t.Fatal("a bash call with a timeout as text ran")
	}
}

// TestSandboxProblemRefusesEveryCall protects failing closed: when the sandbox is on but cannot run, a call runs nothing and tells the model why, instead of running without the sandbox.
func TestSandboxProblemRefusesEveryCall(t *testing.T) {
	tool := Tool{Enabled: true, Sandbox: &Sandbox{Problem: "sandbox-exec is missing"}}
	_, err := tool.Commands(core.Call{Name: "bash", Arguments: json.RawMessage(`{"commands":["pwd"]}`)})
	var argumentError *core.ArgumentError
	if !errors.As(err, &argumentError) || !strings.Contains(argumentError.Message, "sandbox-exec is missing") || !strings.Contains(argumentError.Message, "Nothing ran.") {
		t.Fatal(err)
	}
}

// TestRefusalNote protects the advice about the proxy: a host can be allowed, a port cannot, and the note leaves open which command caused the refusal.
func TestRefusalNote(t *testing.T) {
	note := refusalNote([]netproxy.Refusal{{Host: "other.test"}, {Host: "allowed.test", Port: "8443", Reason: netproxy.PortClosed}})
	for _, want := range []string{"does not allow other.test;", "sandbox.allowed_domains", "ports 80 and 443, so it refused allowed.test:8443", "Another command"} {
		if !strings.Contains(note, want) {
			t.Fatal(note)
		}
	}
	if note = refusalNote([]netproxy.Refusal{{Host: "allowed.test", Port: "8443", Reason: netproxy.PortClosed}}); strings.Contains(note, "sandbox.allowed_domains") {
		t.Fatal(note)
	}
}

// TestDenialNote protects the note on output that looks like a sandbox refusal: it names the setting for files or for the network, and output from a run without the sandbox, or without a refusal, gets no note.
func TestDenialNote(t *testing.T) {
	var none *Sandbox
	shell := &Sandbox{}
	if none.denialNote("cat: x: Permission denied", 0) != "" || shell.denialNote("all good", 0) != "" {
		t.Fatal("a note without the sandbox or without a refusal")
	}
	if note := shell.denialNote("touch: x: Operation not permitted", 0); !strings.Contains(note, "sandbox.write_paths") {
		t.Fatal(note)
	}
	if note := shell.denialNote("bash: .vscode/tasks.json: Operation not permitted", 0); !strings.Contains(note, "sandbox.editable_paths") || !strings.Contains(note, ".vscode/tasks.json") {
		t.Fatal(note)
	}
	if note := shell.denialNote("error: could not lock config file .git/config: Operation not permitted", 0); strings.Contains(note, "sandbox.editable_paths") || !strings.Contains(note, "show the change to the user") {
		t.Fatal(note)
	}
	for _, output := range []string{"curl: (6) Could not resolve host: example.com", "dial tcp: lookup example.com: no such host", "Error: getaddrinfo ENOTFOUND example.com"} {
		if note := shell.denialNote(output, 0); !strings.Contains(note, "--network") {
			t.Fatal(output, note)
		}
	}
	// Go, Node and Ruby word a refused server in their own way, and only the network setting helps.
	for _, output := range []string{"listen tcp 127.0.0.1:0: bind: operation not permitted", "Error: listen EPERM: operation not permitted 127.0.0.1", "Operation not permitted - bind(2) for \"127.0.0.1\" port 0 (Errno::EPERM)"} {
		if note := shell.denialNote(output, 0); !strings.Contains(note, "sandbox.network = \"on\"") || strings.Contains(note, "sandbox.write_paths") {
			t.Fatal(output, note)
		}
	}
	if note := shell.denialNote("listen unix /tmp/a.sock: bind: operation not permitted", 0); !strings.Contains(note, "$TMPDIR") {
		t.Fatal(note)
	}
	for _, output := range []string{"open src/listen.go: operation not permitted", "PermissionError: [Errno 1] Operation not permitted"} {
		if note := shell.denialNote(output, 0); !strings.Contains(note, "sandbox.write_paths") || !strings.Contains(note, "sandbox.network") {
			t.Fatal(output, note)
		}
	}
}
