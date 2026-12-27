package bashsession

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tester runs scripts in one session, with one of the Bash versions of the machine.
type tester struct {
	t *testing.T
}

// eachBash runs a test with the Bash of macOS and, when it is another one, with the first Bash on PATH. Their state differs in many details, and commands get whichever comes first on the user's PATH.
func eachBash(t *testing.T, test func(*testing.T, tester)) {
	t.Helper()
	shells := []string{"/bin/bash"}
	if path, err := exec.LookPath("bash"); err == nil && path != "/bin/bash" {
		shells = append(shells, path)
	}
	for _, shell := range shells {
		t.Run(strings.Trim(strings.ReplaceAll(shell, "/", "-"), "-"), func(t *testing.T) {
			t.Setenv("PATH", filepath.Dir(shell)+":/usr/bin:/bin")
			t.Setenv(FolderVariable, filepath.Join(t.TempDir(), "session"))
			test(t, tester{t})
		})
	}
}

// run runs one script and returns its exit code, its output and the lines that bash_session itself added.
func (session tester) run(script string) (int, string, string) {
	session.t.Helper()
	var stdout, stderr bytes.Buffer
	code := Main(nil, strings.NewReader(script), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// want runs one script that must succeed quietly and print the given text.
func (session tester) want(script, output string) {
	session.t.Helper()
	if code, stdout, stderr := session.run(script); code != 0 || stdout != output || stderr != "" {
		session.t.Fatalf("%s\nexit %d, printed %q and %q, want %q", script, code, stdout, stderr, output)
	}
}

// start runs the first script of a session, which says that the state is empty.
func (session tester) start(script string) {
	session.t.Helper()
	if code, _, stderr := session.run(script); code != 0 || stderr != "bash_session: started with an empty state\n" {
		session.t.Fatal(code, stderr)
	}
}

// saved reads the state of the session from its folder.
func (session tester) saved() string {
	session.t.Helper()
	saved, err := (sessionAt(os.Getenv(FolderVariable))).load()
	if err != nil {
		session.t.Fatal(err)
	}
	return string(saved.Restore)
}

// sessionAt is a session in a folder that prints nothing.
func sessionAt(folder string) session { return session{folder: folder, say: func(string) {}} }

// awkward is a value with everything that quoting can get wrong, among it the two control characters that the Bash 3.2 in macOS uses inside itself.
const awkward = `$'two\nlines \'q\' "d" $HOME \\ \x01 \x7f \r \t é 漢 * ~ !x'`

// TestStateComesBack protects the purpose of a session: values, attributes, functions and the directory are in the next script as the earlier one left them, and the exit code is that of the script.
func TestStateComesBack(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		session.start(`text=` + awkward + `; empty=; count=3; export shared=yes; declare -i number=4; readonly fixed="a b"
files=(a.go "b c.go" ""); sparse[5]=x; sparse[9]="y z"; none=(); readonly -a locked=(1 2)
control[0]=$'\x01\x7f'
greet() { local name=$1; echo "hi $name"; }
shout() { echo loud; }; export -f shout
cd /usr`)
		session.want(`[ "$text" = `+awkward+` ] && echo exact; echo "[$empty] $count $fixed $PWD"
number+=1; echo "$number"; bash -c 'echo "$shared"; shout'; greet you`, "exact\n[] 3 a b /usr\n5\nyes\nloud\nhi you\n")
		session.want(`echo "${#files[@]} ${files[1]} [${files[2]}] ${!sparse[*]} ${sparse[9]} ${#none[@]} ${locked[1]} $number"; [ "${control[0]}" = $'\x01\x7f' ] && echo control`, "3 b c.go [] 5 9 y z 0 2 5\ncontrol\n")
		if code, _, stderr := session.run("fixed=changed"); code == 0 || !strings.Contains(stderr, "readonly") {
			t.Fatal("a read-only variable came back writable", code, stderr)
		}
		if code, _, stderr := session.run("count=9; exit 4"); code != 4 || stderr != "" {
			t.Fatal(code, stderr)
		}
		session.want("echo $count; unset count files; unset -f greet", "9\n")
		session.want(`echo "[$count] ${#files[@]}"; type greet >/dev/null 2>&1 || echo gone`, "[] 0\ngone\n")
	})
}

// TestNewerKindsOfVariablesComeBack protects associative arrays and name references, which the Bash of macOS does not have.
func TestNewerKindsOfVariablesComeBack(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		if code, _, _ := session.run("[ ${BASH_VERSINFO[0]} -ge 5 ]"); code != 0 {
			t.Skip("this Bash is too old")
		}
		session.want(`declare -A map=([a]=1 ["b c"]="two words" ['q"]$x']=odd); declare -n alias=target; target=found; declare -u loud=quiet`, "")
		session.want(`echo "${#map[@]} ${map[b c]} ${map['q"]$x']} $alias $loud"; target=again; echo $alias`, "3 two words odd found QUIET\nagain\n")
	})
}

// TestStateDoesNotGrow protects against the fault that doubled a control character with every call: a session that changes nothing keeps its size.
func TestStateDoesNotGrow(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		session.start("text=" + awkward + "; control[0]=$'\\x01\\x7f'; IFS=:; greet() { echo hi; }")
		before := session.saved()
		for range 10 {
			session.want("true", "")
		}
		if after := session.saved(); after != before {
			t.Fatalf("the state changed from\n%s\nto\n%s", before, after)
		}
	})
}

// TestEnvironmentStaysOutOfTheState protects secrets in the environment: a value that every command gets anyway is not written to the folder, while one that a script changed is kept.
func TestEnvironmentStaysOutOfTheState(t *testing.T) {
	t.Setenv("SERVICE_TOKEN", "token-from-environment")
	t.Setenv("UIO_PARENT", "conversation:run:call")
	eachBash(t, func(t *testing.T, session tester) {
		session.start("PATH=/tools:$PATH; count=1")
		folder := os.Getenv(FolderVariable)
		entries, err := os.ReadDir(folder)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			content, err := os.ReadFile(filepath.Join(folder, entry.Name()))
			if err != nil || bytes.Contains(content, []byte("token-from-environment")) {
				t.Fatal(entry.Name(), err)
			}
		}
		if saved := session.saved(); strings.Contains(saved, "UIO_") || strings.Contains(saved, "SERVICE_TOKEN") {
			t.Fatal(saved)
		}
		session.want("echo ${PATH%%:*} $SERVICE_TOKEN", "/tools token-from-environment\n")
	})
}

// TestOptionsDoNotLast protects the next script from the options and traps of an earlier one, and the saving itself from options that would break it.
func TestOptionsDoNotLast(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		session.start("set -euo pipefail; set -f -C; trap 'echo trapped' DEBUG RETURN ERR; IFS=,; count=1")
		session.want("false; echo \"$count $undefined\"; echo /us[r]", "1 \n/usr\n")
		if code, _, stderr := session.run("set -x; count=2; set -e; false; count=3"); code != 1 || strings.Contains(stderr, "__uio") {
			t.Fatal(code, stderr)
		}
		session.want("echo $count", "2\n")
	})
}

// TestScriptHasNoArguments protects scripts that look at their arguments: they see none, and not those of the wrapper.
func TestScriptHasNoArguments(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		session.start("count=1")
		session.want(`echo "$# [${1:-default}] $count"; set -- a b; echo "$*"`, "0 [default] 1\na b\n")
		session.want("echo $#", "0\n")
	})
}

// TestExtendedPatternsComeBack protects functions with an extended pattern, which Bash reads only with extglob on: they and the functions after them stay, while the option itself does not last.
func TestExtendedPatternsComeBack(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		session.start("shopt -s extglob\nkind() { case $1 in +([0-9])) echo number;; *) echo text;; esac; }\nlater() { echo later; }")
		session.want("shopt -q extglob || echo off; later", "off\nlater\n")
		session.want("shopt -s extglob; kind 12; kind x; later", "number\ntext\nlater\n")
	})
}

// TestPosixModeKeepsState protects the variables from a script that turns on the posix option, under which the Bash of macOS cannot list them.
func TestPosixModeKeepsState(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		session.start("count=1")
		session.want("other=2; set -o posix", "")
		session.want("echo $count $other; [[ :$SHELLOPTS: == *:posix:* ]] || echo off", "1 2\noff\n")
	})
}

// TestUnreadableStateStays protects a state that Bash cannot read to its end: the script does not run, the state keeps its bytes, and a reset helps.
func TestUnreadableStateStays(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		session.start("count=1")
		current := sessionAt(os.Getenv(FolderVariable))
		broken := state{Restore: []byte("count=1\nbroken() {\n")}
		if err := current.store(broken); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if code, stdout, stderr := session.run("echo ran; count=2"); code != ExitUsage || stdout != "" || !strings.Contains(stderr, "the saved state cannot be restored; start again with bash_session --reset. Nothing ran.") {
				t.Fatal(code, stdout, stderr)
			}
			if session.saved() != string(broken.Restore) {
				t.Fatal("the state changed", session.saved())
			}
		}
		if code := Main([]string{"--reset"}, nil, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
			t.Fatal(code)
		}
		session.start("true")
	})
}

// TestUnsavedState protects the promise that the state changes only as a whole: a script that cannot save it leaves the earlier one, and says so.
func TestUnsavedState(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		session.start("count=1")
		for script, want := range map[string]struct {
			code int
			text string
		}{
			"count=2; kill -9 $$":                            {137, "the state was not saved, because the script was killed"},
			"count=3; sleep 30 >/dev/null 2>&1 & kill -9 $$": {137, "the state was not saved, because the script was killed"},
			"count=4; trap 'true' EXIT":                      {0, "set its own EXIT trap"},
			"count=5; exec true":                             {0, "used exec"},
			"count=6; big=$(printf %2000000s x)":             {0, "the largest variable is big with "},
			"count=7; __uio_dump() { return 0; }":            {0, "the state was not saved"},
		} {
			started := time.Now()
			code, _, stderr := session.run(script)
			if code != want.code || !strings.Contains(stderr, want.text) || time.Since(started) > 10*time.Second {
				t.Fatalf("%s: exit %d after %s: %s", script, code, time.Since(started), stderr)
			}
			session.want("echo $count", "1\n")
		}
		// Bash reads a script step by step, so the lines before a syntax error ran.
		if code, _, stderr := session.run("count=8\necho 'unclosed"); code == 0 || !strings.Contains(stderr, "unexpected") {
			t.Fatal(code, stderr)
		}
		session.want("echo $count", "8\n")
	})
}

// TestStoppedScript protects the next call after uio stopped a command at its timeout: bash_session itself was killed then, so only the next call can say that changes were lost.
func TestStoppedScript(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		session.start("count=1")
		if err := os.WriteFile(filepath.Join(os.Getenv(FolderVariable), runningName), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if code, stdout, stderr := session.run("echo $count"); code != 0 || stdout != "1\n" || !strings.Contains(stderr, "the previous script was stopped before its end") {
			t.Fatal(code, stdout, stderr)
		}
		session.want("echo $count", "1\n")
	})
}

// TestMissingDirectory protects a session whose directory was removed: the script still runs, in the directory of the command.
func TestMissingDirectory(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		directory := filepath.Join(t.TempDir(), "gone")
		session.start(fmt.Sprintf("mkdir %[1]q && cd %[1]q && count=1 && rmdir %[1]q", directory))
		here, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if code, stdout, stderr := session.run("echo $count; pwd"); code != 0 || stdout != "1\n"+here+"\n" || !strings.Contains(stderr, "the working directory of the session is gone") {
			t.Fatal(code, stdout, stderr)
		}
	})
}

// TestOneScriptAtATime protects the state from two scripts at once: the second one runs nothing, and what the first one saves stays.
func TestOneScriptAtATime(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		marker := filepath.Join(t.TempDir(), "started")
		first := make(chan int)
		go func() {
			code := Main([]string{"-c", fmt.Sprintf("touch %q; sleep 1; owner=first", marker)}, nil, &bytes.Buffer{}, &bytes.Buffer{})
			first <- code
		}()
		for range 500 {
			if _, err := os.Stat(marker); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if code, _, stderr := session.run("owner=second"); code != ExitUsage || !strings.Contains(stderr, "another script of this session is still running") {
			t.Fatal(code, stderr)
		}
		if code := <-first; code != 0 {
			t.Fatal(code)
		}
		session.want("echo $owner", "first\n")
	})
}

// TestCommandLine protects the forms of the command: -c leaves standard input to the script, --list shows names without values, --reset empties the session and says so, and any other form runs nothing.
func TestCommandLine(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		call := func(input string, arguments ...string) (int, string, string) {
			var stdout, stderr bytes.Buffer
			code := Main(arguments, strings.NewReader(input), &stdout, &stderr)
			return code, stdout.String(), stderr.String()
		}
		if _, stdout, _ := call("", "--list"); stdout != "The session is empty.\n" {
			t.Fatal(stdout)
		}
		if code, _, stderr := call("from input\n", "-c", "read -r line; greet() { :; }; cd /usr"); code != 0 {
			t.Fatal(stderr)
		}
		session.want("echo $line; read -r nothing || echo end", "from input\nend\n")
		if _, stdout, _ := call("", "--list"); !strings.HasPrefix(stdout, "directory: /usr\n") || !strings.Contains(stdout, "variable: line (") || !strings.Contains(stdout, "function: greet\n") || strings.Contains(stdout, "from input") || strings.Contains(stdout, "__uio") {
			t.Fatal(stdout)
		}
		if code, _, stderr := call("", "--reset"); code != 0 || stderr != "bash_session: the state is now empty\n" {
			t.Fatal(code, stderr)
		}
		session.start("[ -z \"$line\" ]")
		if code, stdout, _ := call("", "--help"); code != 0 || !strings.Contains(stdout, "--reset") {
			t.Fatal(stdout)
		}
		for _, arguments := range [][]string{{"script.sh"}, {"-c"}, {"--list", "x"}} {
			if code, _, stderr := call("", arguments...); code != ExitUsage || !strings.Contains(stderr, "Nothing ran.") {
				t.Fatal(arguments, code, stderr)
			}
		}
		t.Setenv(FolderVariable, "")
		if code, _, stderr := call("true"); code != ExitUsage || !strings.Contains(stderr, "there is no session here") {
			t.Fatal(code, stderr)
		}
	})
}

// FuzzValues protects the quoting: any text that a variable can hold comes back as it was.
func FuzzValues(f *testing.F) {
	f.Add("plain")
	f.Add("\x01\x7f'\"$`\\\n")
	f.Add("\xff\xfe é")
	f.Fuzz(func(t *testing.T, value string) {
		if strings.Contains(value, "\x00") {
			return
		}
		t.Setenv("PATH", "/bin:/usr/bin")
		t.Setenv(FolderVariable, filepath.Join(t.TempDir(), "session"))
		var stdout, stderr bytes.Buffer
		if code := Main([]string{"-c", "IFS= read -r -d '' value; list[3]=$value"}, strings.NewReader(value), &stdout, &stderr); code != 0 {
			t.Fatal(code, stderr.String())
		}
		if code := Main([]string{"-c", "printf %s \"$value\"; printf '|%s' \"${list[3]}\""}, nil, &stdout, &stderr); code != 0 || stdout.String() != value+"|"+value {
			t.Fatalf("%q came back as %q: %s", value, stdout.String(), stderr.String())
		}
	})
}
