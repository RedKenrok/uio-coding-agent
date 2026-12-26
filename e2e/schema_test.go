package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// yesNoSchema is a small schema in the inline form a script passes to --schema.
const yesNoSchema = `{"type":"object","properties":{"answer":{"type":"boolean"}},"required":["answer"],"additionalProperties":false}`

// runStatus reads the stored status of the latest finished run, followed by its cause after a slash when it has one, such as failed/schema.mismatch.
func runStatus(fixture *testFixture) string {
	fixture.t.Helper()
	var status string
	if err := fixture.database().QueryRow(`SELECT status||coalesce('/'||cause,'') FROM runs WHERE finished_at_ms IS NOT NULL ORDER BY finished_at_ms DESC,rowid DESC LIMIT 1`).Scan(&status); err != nil {
		fixture.t.Fatal(err)
	}
	return status
}

// countEvents counts the stored events of one kind.
func countEvents(fixture *testFixture, kind core.EventKind) int {
	fixture.t.Helper()
	var count int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM events WHERE kind=?`, kind).Scan(&count); err != nil {
		fixture.t.Fatal(err)
	}
	return count
}

// countNotices counts the notice events with the given reason.
func countNotices(fixture *testFixture, reason core.NoticeReason) int {
	fixture.t.Helper()
	var count int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM events WHERE kind='notice' AND json_extract(payload_json,'$.reason')=?`, reason).Scan(&count); err != nil {
		fixture.t.Fatal(err)
	}
	return count
}

// TestSchemaAnswerAloneOnStdout protects the plain output of --schema: the validated value as compact JSON is the only thing on stdout, the schema is stored in run_started, and a model without native structured output reads the schema at the end of the message.
func TestSchemaAnswerAloneOnStdout(t *testing.T) {
	fixture := setup(t)
	stdout, _ := fixture.run(0, "--tools=off", "--schema", yesNoSchema, `{ "answer": true }`)
	if stdout != "{\"answer\":true}\n" {
		t.Fatalf("%q", stdout)
	}
	var stored string
	if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.schema') FROM events WHERE kind='run_started'`).Scan(&stored); err != nil || stored != `{"additionalProperties":false,"properties":{"answer":{"type":"boolean"}},"required":["answer"],"type":"object"}` {
		t.Fatal(stored, err)
	}
	var text string
	if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.text') FROM events WHERE kind='user_message'`).Scan(&text); err != nil || !strings.HasSuffix(text, usecase.SchemaInstruction+"\n"+stored) {
		t.Fatal(text, err)
	}
	if runStatus(fixture) != "completed" || countNotices(fixture, core.NoticeSchemaCorrection) != 0 {
		t.Fatal("a valid answer was corrected")
	}
	// A schema file works like the inline form; a value that starts with { is the schema itself.
	path := filepath.Join(fixture.workingDirectory, "yes.json")
	if err := os.WriteFile(path, []byte(yesNoSchema), 0600); err != nil {
		t.Fatal(err)
	}
	if stdout, _ = fixture.run(0, "--tools=off", "--schema", path, `{"answer":false}`); stdout != "{\"answer\":false}\n" {
		t.Fatalf("%q", stdout)
	}
}

// TestSchemaCorrectionAndMismatch protects the correction step: an answer that does not match gets one more request with the validation error, and a second mismatch ends the run with schema_mismatch, exit 7 and nothing on stdout.
func TestSchemaCorrectionAndMismatch(t *testing.T) {
	fixture := setup(t)
	stdout, _ := fixture.run(0, "--tools=off", "--schema", yesNoSchema, `fake:json-invalid-once {"answer":false}`)
	if stdout != "{\"answer\":false}\n" || countNotices(fixture, core.NoticeSchemaCorrection) != 1 {
		t.Fatalf("%q", stdout)
	}
	var correction string
	if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.text') FROM events WHERE kind='notice' AND json_extract(payload_json,'$.reason')='schema_correction'`).Scan(&correction); err != nil || !strings.Contains(correction, "the answer is not one JSON value") {
		t.Fatal(correction, err)
	}
	stdout, stderr := fixture.run(core.ExitUnaccepted, "--tools=off", "--schema", yesNoSchema, "fake:json-invalid")
	if stdout != "" || !strings.Contains(stderr, "the final answer did not match the schema") || runStatus(fixture) != "failed/schema.mismatch" || countNotices(fixture, core.NoticeSchemaCorrection) != 2 {
		t.Fatalf("%q %q", stdout, stderr)
	}
	// The correction counts as a step, so a run limited to one step stops at its limit instead.
	fixture.run(core.ExitLimit, "--tools=off", "--max-steps", "1", "--schema", yesNoSchema, `fake:json-invalid-once {"answer":true}`)
	if runStatus(fixture) != "stopped/limit.steps" {
		t.Fatal(runStatus(fixture))
	}
	// A schema no provider could enforce is refused before anything is admitted.
	runs := countEvents(fixture, core.EventRunStarted)
	_, stderr = fixture.run(core.ExitUsage, "--schema", `{"type":"object","properties":{"a":{"type":"string","format":"email"}},"required":["a"],"additionalProperties":false}`, "x")
	if !strings.Contains(stderr, `unsupported keyword "format" at .properties.a`) || countEvents(fixture, core.EventRunStarted) != runs {
		t.Fatal(stderr)
	}
	fixture.run(core.ExitUsage, "--schema", "-", "x")
}

// TestSchemaExactNumbersAndPrivateMessages checks the integer decision on exact digits in plain, --json and --json-stream output, and that a rejected value never reaches stderr or the result's message.
func TestSchemaExactNumbersAndPrivateMessages(t *testing.T) {
	fixture := setup(t)
	integer := `{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"],"additionalProperties":false}`
	for _, testCase := range []struct {
		value string
		code  int
	}{{"2.0", 0}, {"1e400", 0}, {"1.00000000000000001", core.ExitUnaccepted}, {"1e-500", core.ExitUnaccepted}} {
		answer := `{"x":` + testCase.value + `}`
		if stdout, _ := fixture.run(testCase.code, "--tools=off", "--schema", integer, answer); testCase.code == 0 && stdout != answer+"\n" {
			t.Errorf("%s: %q", answer, stdout)
		}
		stdout, _ := fixture.run(testCase.code, "--tools=off", "--json", "--schema", integer, answer)
		if testCase.code == 0 && !strings.Contains(stdout, `"output":`+answer) {
			t.Errorf("%s: %s", answer, stdout)
		}
		stdout, _ = fixture.run(testCase.code, "--tools=off", "--json-stream", "--schema", integer, answer)
		if testCase.code == 0 && !strings.Contains(stdout, `"output":`+answer) {
			t.Errorf("%s: %s", answer, stdout)
		}
	}
	private := `{"type":"object","properties":{"kind":{"enum":["low","high"]}},"required":["kind"],"additionalProperties":false}`
	stdout, stderr := fixture.run(core.ExitUnaccepted, "--tools=off", "--json", "--schema", private, `{"kind":"MARKER-value"}`)
	var result struct{ Message string }
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(stdout, err)
	}
	if strings.Contains(result.Message, "MARKER") || strings.Contains(stderr, "MARKER") {
		t.Fatalf("the rejected value leaked: %q %q", result.Message, stderr)
	}
	if !strings.Contains(result.Message, ".kind: the value is not one of the 2 allowed values") {
		t.Fatalf("the message must name the location: %q", result.Message)
	}
}

// TestSchemaPathCannotBlock checks that a schema path naming a named pipe without a writer, a device or an oversized file exits 2 at once without storing a run, while a regular file and a link to one still work.
func TestSchemaPathCannotBlock(t *testing.T) {
	fixture := setup(t)
	pipe := filepath.Join(fixture.workingDirectory, "idle.fifo")
	if err := unix.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(fixture.workingDirectory, "large.json")
	if err := os.WriteFile(large, []byte(strings.Repeat(" ", 1<<20+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	regular := filepath.Join(fixture.workingDirectory, "yes.json")
	if err := os.WriteFile(regular, []byte(yesNoSchema), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(fixture.workingDirectory, "link.json")
	if err := os.Symlink(regular, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{regular, link} {
		if stdout, _ := fixture.run(0, "--tools=off", "--schema", path, `{"answer":true}`); stdout != "{\"answer\":true}\n" {
			t.Errorf("%s: %q", path, stdout)
		}
	}
	runs := countEvents(fixture, core.EventRunStarted)
	for _, path := range []string{pipe, "/dev/zero", large} {
		started := time.Now()
		fixture.run(core.ExitUsage, "--tools=off", "--schema", path, `{"answer":true}`)
		if time.Since(started) > 5*time.Second {
			t.Errorf("%.40s took %v", path, time.Since(started))
		}
	}
	if countEvents(fixture, core.EventRunStarted) != runs {
		t.Fatal("a refused schema must not store a run")
	}
}

// TestSchemaJSONEnvelope protects --json with --schema: response keeps the model's text, output holds the parsed value, and a mismatch reports null with its status.
func TestSchemaJSONEnvelope(t *testing.T) {
	fixture := setup(t)
	read := func(code int, prompt string) map[string]json.RawMessage {
		stdout, _ := fixture.run(code, "--tools=off", "--json", "--schema", yesNoSchema, prompt)
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
			t.Fatal(stdout, err)
		}
		return envelope
	}
	envelope := read(0, `{ "answer": true }`)
	if string(envelope["output"]) != `{"answer":true}` || string(envelope["response"]) != `"{ \"answer\": true }"` || string(envelope["status"]) != `"completed"` {
		t.Fatal(envelope)
	}
	envelope = read(core.ExitUnaccepted, "fake:json-invalid")
	if string(envelope["output"]) != "null" || string(envelope["status"]) != `"failed"` || string(envelope["cause"]) != `"schema.mismatch"` {
		t.Fatal(envelope)
	}
	stdout, _ := fixture.run(0, "--tools=off", "--json", "no schema")
	if !strings.Contains(stdout, `"output":null`) {
		t.Fatal("a run without a schema reported output", stdout)
	}
}

// TestSchemaAfterCommandsAndInLaterTurns protects that only the final answer is constrained: a run may run commands and comment first, commentary stays off stdout, and a later prompt without --schema continues the conversation as usual.
func TestSchemaAfterCommandsAndInLaterTurns(t *testing.T) {
	fixture := setup(t)
	stdout, stderr := fixture.run(0, "--trust", "--schema", yesNoSchema, `fake:tools-json {"answer":true}`)
	if stdout != "{\"answer\":true}\n" || !strings.Contains(stderr, "Checking first.") || countEvents(fixture, core.EventToolResult) != 1 {
		t.Fatalf("%q %q", stdout, stderr)
	}
	if stdout, _ = fixture.run(0, "plain follow-up"); stdout != "plain follow-up\n" {
		t.Fatalf("%q", stdout)
	}
	var schemas int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM events WHERE kind='run_started' AND json_extract(payload_json,'$.schema') IS NOT NULL`).Scan(&schemas); err != nil || schemas != 1 {
		t.Fatal(schemas, err)
	}
}

// TestSchemaCorrectionReplaysAfterFork protects the correction as part of the durable history: a fork replays it in the request of its next run like any other message.
func TestSchemaCorrectionReplaysAfterFork(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--tools=off", "--schema", yesNoSchema, `fake:json-invalid-once {"answer":true}`)
	fixture.run(0, "fork", "branch")
	request := filepath.Join(filepath.Dir(fixture.dataDirectory), "request.json")
	command := fixture.command("--tools=off", "after the fork")
	command.Env = append(command.Env, "UIO_TEST_REQUEST="+request)
	if content, err := command.CombinedOutput(); err != nil {
		t.Fatal(string(content), err)
	}
	content, err := os.ReadFile(request)
	if err != nil {
		t.Fatal(err)
	}
	var segments []core.Segment
	if err := json.Unmarshal(content, &segments); err != nil {
		t.Fatal(err)
	}
	corrections := 0
	for _, segment := range segments {
		if strings.Contains(string(segment.JSON), "does not match the required JSON schema") {
			corrections++
		}
	}
	if corrections != 1 {
		t.Fatal("the fork did not replay the correction", string(content))
	}
}

// TestSubagentWithSchema protects delegation with --schema: the child answers with its JSON as the tool result the parent reads, and a child model with native structured output receives the schema in the protocol's field.
func TestSubagentWithSchema(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("env -u UIO_PARENT -u UIO_TOOLS %q --name worker --schema '%s' 'child task'", binary, yesNoSchema))
	fakeProvider.childText = `{"answer": true}`
	fakeProvider.configure(fixture, "")
	path := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte(strings.Replace(string(content), "[models.\"recorder/child\"]\n", "[models.\"recorder/child\"]\nstructured_output = \"native\"\n", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(0, "--trust", "parent task")
	if output := toolOutput(fixture); !strings.Contains(output, `{\"answer\":true}\n`) {
		t.Fatal(output)
	}
	fakeProvider.mutex.Lock()
	defer fakeProvider.mutex.Unlock()
	native := 0
	for _, body := range fakeProvider.requests {
		var request struct {
			Model string `json:"model"`
			Text  struct {
				Format struct {
					Type   string          `json:"type"`
					Strict bool            `json:"strict"`
					Schema json.RawMessage `json:"schema"`
				} `json:"format"`
			} `json:"text"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(request.Model, "child") && request.Text.Format.Type == "json_schema" && request.Text.Format.Strict && strings.Contains(string(request.Text.Format.Schema), `"answer"`) {
			native++
		}
		if strings.HasPrefix(request.Model, "parent") && request.Text.Format.Type != "" {
			t.Fatal("the parent request carried the child's schema")
		}
	}
	if native == 0 {
		t.Fatal("the child request did not carry the schema")
	}
	// The journal marks exactly the requests that sent the field, which the cache miss reasons compare by.
	var marked int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM provider_requests WHERE output_schema IS NOT NULL`).Scan(&marked); err != nil || marked != native {
		t.Fatal(marked, native, err)
	}
}
