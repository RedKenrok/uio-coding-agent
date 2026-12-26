package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestDocumentedScriptExamples verifies the script recipes in docs/input-output.md against the fake provider: while-read loop with --no-stdin, JSON extraction, CI/build job invocation, and atomic --output writing.
func TestDocumentedScriptExamples(t *testing.T) {
	fixture := setup(t)
	baseEnv := fixture.command().Env

	// 1. while read loop with --no-stdin: every line in files.txt is processed without uio consuming the loop's stdin.
	filesList := filepath.Join(fixture.workingDirectory, "files.txt")
	if err := os.WriteFile(filesList, []byte("alpha.go\nbeta.go\ngamma.go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopCmd := exec.Command("sh", "-c", `while IFS= read -r file; do "$UIO_BIN" --model fake/echo --new --no-stdin --tools=off -q "Summarise $file"; done < files.txt`)
	loopCmd.Dir = fixture.workingDirectory
	loopCmd.Env = append(append([]string(nil), baseEnv...), "UIO_BIN="+binary)
	loopOut, err := loopCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("while-read recipe failed: %v\n%s", err, loopOut)
	}
	for _, want := range []string{"Summarise alpha.go", "Summarise beta.go", "Summarise gamma.go"} {
		if !strings.Contains(string(loopOut), want) {
			t.Fatalf("while-read loop missed %q:\n%s", want, loopOut)
		}
	}

	// 2. Extract fields from --json (same fields the jq recipe selects).
	jsonOut, _ := fixture.run(0, "--new", "--tools=off", "--json", "hello")
	var envelope struct {
		Status   string `json:"status"`
		Response string `json:"response"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &envelope); err != nil {
		t.Fatal(err, jsonOut)
	}
	if envelope.Status != "completed" || envelope.Response != "hello" {
		t.Fatalf("unexpected --json envelope: %+v (%s)", envelope, jsonOut)
	}
	if _, jqErr := exec.LookPath("jq"); jqErr == nil {
		jqCmd := exec.Command("sh", "-c", `"$UIO_BIN" --model fake/echo --new --tools=off --json "hello" | jq -r '{status, response}'`)
		jqCmd.Dir = fixture.workingDirectory
		jqCmd.Env = append(append([]string(nil), baseEnv...), "UIO_BIN="+binary)
		jqOut, err := jqCmd.CombinedOutput()
		if err != nil || !strings.Contains(string(jqOut), `"completed"`) || !strings.Contains(string(jqOut), `"hello"`) {
			t.Fatalf("jq recipe failed: %v\n%s", err, jqOut)
		}
	}

	// 3. CI / build job invocation with explicit limits, --trust, --no-stdin and --json redirected to a file.
	reportPath := filepath.Join(fixture.workingDirectory, "report.json")
	ciCmd := exec.Command("sh", "-c", `"$UIO_BIN" --model fake/echo --new --trust --no-stdin --max-steps 5 --timeout 120 --json "Check why the build failed" > report.json`)
	ciCmd.Dir = fixture.workingDirectory
	ciCmd.Env = append(append([]string(nil), baseEnv...), "UIO_BIN="+binary)
	if out, err := ciCmd.CombinedOutput(); err != nil {
		t.Fatalf("CI job recipe failed: %v\n%s", err, out)
	}
	reportBytes, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(reportBytes, &envelope); err != nil || envelope.Status != "completed" {
		t.Fatalf("unexpected CI report.json: %v\n%s", err, reportBytes)
	}

	// 4. Atomic --output file write.
	notesPath := filepath.Join(fixture.workingDirectory, "release-notes.md")
	fixture.run(0, "--new", "--tools=off", "--output", notesPath, "Draft release notes")
	notesBytes, err := os.ReadFile(notesPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(notesBytes)) != "Draft release notes" {
		t.Fatalf("unexpected --output content: %q", string(notesBytes))
	}
}
