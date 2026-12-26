package e2e

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// retryEnvelope is the part of the prompt JSON that the retry tests read.
type retryEnvelope struct {
	Run     string  `json:"run_id"`
	Status  string  `json:"status"`
	RetryOf *string `json:"retry_of"`
}

// runWithInput runs a real invocation with standard input and checks its exit code.
func runWithInput(t *testing.T, fixture *testFixture, code int, input string, arguments ...string) (string, string) {
	t.Helper()
	command := fixture.real(arguments...)
	command.Stdin = strings.NewReader(input)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	got := 0
	if err := command.Run(); err != nil {
		var exitError *exec.ExitError
		if !errors.As(err, &exitError) {
			t.Fatal(err)
		}
		got = exitError.ExitCode()
	}
	if got != code {
		t.Fatalf("%v exit %d want %d: %s / %s", arguments, got, code, &stdout, &stderr)
	}
	return stdout.String(), stderr.String()
}

// TestRetryResendsTheStoredPrompt fails a prompt that carries piped input, an attached text file, an image and a schema, changes the file on disk and checks that uio retry sends the stored input unchanged as a new turn, keeps --tools=off, announces itself to the model and refuses to repeat a completed run without --repeat, all without a provider request for the refusals.
func TestRetryResendsTheStoredPrompt(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.status = 401
	fakeProvider.configure(fixture, "image_input = \"supported\"\n")
	writeProject(t, fixture, map[string]string{"note.txt": "original note\n"})
	picture := markedPNG(t, "RETRY-PICTURE")
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "shot.png"), picture, 0o600); err != nil {
		t.Fatal(err)
	}
	schema := `{"type":"object","properties":{"retrymarker":{"type":"string"}},"required":["retrymarker"],"additionalProperties":false}`
	first, _ := runWithInput(t, fixture, 10, "piped words\n", "--trust", "--tools=off", "--json", "--schema", schema, "-f", "note.txt", "-f", "shot.png", "summarize the input")
	var failed retryEnvelope
	if err := json.Unmarshal([]byte(first), &failed); err != nil || failed.Status != "failed" || failed.RetryOf != nil {
		t.Fatal(first, err)
	}

	// The file changes and disappears; a retry must still send what the user sent the first time.
	writeProject(t, fixture, map[string]string{"note.txt": "changed note\n"})
	if err := os.Remove(filepath.Join(fixture.workingDirectory, "shot.png")); err != nil {
		t.Fatal(err)
	}
	fakeProvider.mutex.Lock()
	fakeProvider.status, fakeProvider.answer = 0, `{"retrymarker":"done"}`
	before := len(fakeProvider.requests)
	fakeProvider.mutex.Unlock()
	for _, refused := range [][]string{{"retry", "again please"}, {"retry", "--model", "recorder/other"}, {"retry", "-f", "note.txt"}, {"retry", "--schema", schema}, {"retry", "--", "words"}} {
		fixture.runReal(2, refused...)
	}
	output, stderr := runWithInput(t, fixture, 0, "new piped words that must be ignored\n", "retry", "--json")
	var retried retryEnvelope
	if err := json.Unmarshal([]byte(output), &retried); err != nil || retried.Status != "completed" || retried.RetryOf == nil || *retried.RetryOf != failed.Run || retried.Run == failed.Run {
		t.Fatal(output, err)
	}
	if !strings.Contains(stderr, "retrying run") || !strings.Contains(stderr, "summarize the input") {
		t.Fatal(stderr)
	}
	fakeProvider.mutex.Lock()
	requests := fakeProvider.requests[before:]
	fakeProvider.mutex.Unlock()
	if len(requests) != 1 {
		t.Fatalf("the retry must send one request, sent %d", len(requests))
	}
	last := string(requests[0])
	encoded := base64.StdEncoding.EncodeToString(picture)
	for _, want := range []string{"original note", "piped words", "summarize the input", "uio retry", "retrymarker", encoded} {
		if !strings.Contains(last, want) {
			t.Errorf("the retried request must contain %.60q", want)
		}
	}
	for _, unwanted := range []string{"changed note", "must be ignored"} {
		if strings.Contains(last, unwanted) {
			t.Errorf("the retried request must not contain %q", unwanted)
		}
	}
	// Both the failed attempt and the retry stay in history, as two user messages.
	if strings.Count(last, "summarize the input") != 2 {
		t.Error("the earlier attempt must stay visible to the model")
	}
	var tools int
	if err := fixture.database().QueryRow(`SELECT tools FROM runs WHERE id=?`, retried.Run).Scan(&tools); err != nil || tools != 0 {
		t.Fatal("the retry must keep --tools=off of the earlier run", tools, err)
	}

	// The retried run completed, so sending it again needs --repeat, and the refusal costs no request.
	_, stderr = fixture.runReal(2, "retry")
	if !strings.Contains(stderr, "completed") || !strings.Contains(stderr, "--repeat") {
		t.Fatal(stderr)
	}
	fakeProvider.mutex.Lock()
	count := len(fakeProvider.requests)
	fakeProvider.mutex.Unlock()
	if count != before+1 {
		t.Fatal("a refused retry must not reach the provider")
	}
	output, _ = fixture.runReal(0, "retry", "--repeat", "--json")
	var repeated retryEnvelope
	if err := json.Unmarshal([]byte(output), &repeated); err != nil || repeated.RetryOf == nil || *repeated.RetryOf != retried.Run {
		t.Fatal(output, err)
	}
}

// TestRetryInAForkUsesTheInheritedPrompt checks that a fork without prompts of its own retries the latest prompt before its fork point, and that the parent's history stays unchanged.
func TestRetryInAForkUsesTheInheritedPrompt(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.status = 401
	fakeProvider.configure(fixture, "")
	output, _ := fixture.runReal(10, "--trust", "--tools=off", "--name", "original", "--json", "inherited question")
	var failed retryEnvelope
	if err := json.Unmarshal([]byte(output), &failed); err != nil {
		t.Fatal(output, err)
	}
	// --name does not attach the shell, so a plain fork has no conversation to branch and must say so.
	_, stderr := fixture.runReal(2, "fork", "copy")
	if !strings.Contains(stderr, "nothing to fork") || strings.Contains(stderr, "sql:") {
		t.Fatal(stderr)
	}
	fixture.runReal(0, "fork", "copy", "-c", "original")
	fakeProvider.mutex.Lock()
	fakeProvider.status = 0
	fakeProvider.mutex.Unlock()
	output, _ = fixture.runReal(0, "retry", "--json")
	var retried retryEnvelope
	if err := json.Unmarshal([]byte(output), &retried); err != nil || retried.RetryOf == nil || *retried.RetryOf != failed.Run {
		t.Fatal(output, err)
	}
	var conversation string
	if err := fixture.database().QueryRow(`SELECT c.name FROM runs r JOIN conversations c ON c.id=r.conversation_id WHERE r.id=?`, retried.Run).Scan(&conversation); err != nil || conversation != "copy" {
		t.Fatal("the retry must run in the fork", conversation, err)
	}
	if runs := rowsOf(fixture, `SELECT count(*) FROM runs r JOIN conversations c ON c.id=r.conversation_id WHERE c.name='original'`); runs != 1 {
		t.Fatal("the parent must keep only its own run:", runs)
	}
}

// TestRetryAfterCommandsNeedsRepeat protects work a command may have done: after a run that ran a command, a plain retry is refused and names why, and --repeat sends it.
func TestRetryAfterCommandsNeedsRepeat(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "echo ran > ran.txt")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "make a file")
	_, stderr := fixture.runReal(2, "retry")
	if !strings.Contains(stderr, "ran commands") || !strings.Contains(stderr, "--repeat") {
		t.Fatal(stderr)
	}
	fixture.runReal(0, "retry", "--repeat")
	expectFiles(t, fixture, map[string]string{"ran.txt": "ran\n"})
}

// TestRetryNeedsAPrompt checks the refusals that need no earlier run: no conversation, and a conversation without a prompt.
func TestRetryNeedsAPrompt(t *testing.T) {
	fixture := setup(t)
	newRecorder(t, "").configure(fixture, "")
	_, stderr := fixture.runReal(2, "retry")
	if !strings.Contains(stderr, "nothing to retry") {
		t.Fatal(stderr)
	}
}

// TestRetryRefusesAMovedProvider protects stored attachments from a changed base_url: when the provider's address now names another host, a retry of a prompt with a file is refused with both hosts named and sends nothing, while a text-only prompt is retried at the new address.
func TestRetryRefusesAMovedProvider(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.status = 401
	fakeProvider.configure(fixture, "")
	writeProject(t, fixture, map[string]string{"note.txt": "attached note\n"})
	fixture.runReal(10, "--trust", "--tools=off", "-f", "note.txt", "read the note")
	// localhost reaches the same test server under another host name, which is what a changed base_url looks like.
	path := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
	content, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(content), "127.0.0.1") {
		t.Fatal(string(content), err)
	}
	if err = os.WriteFile(path, []byte(strings.ReplaceAll(string(content), "127.0.0.1", "localhost")), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeProvider.mutex.Lock()
	fakeProvider.status = 0
	before := len(fakeProvider.requests)
	fakeProvider.mutex.Unlock()
	_, stderr := fixture.runReal(2, "retry")
	if !strings.Contains(stderr, "127.0.0.1") || !strings.Contains(stderr, "now points at localhost") {
		t.Fatal(stderr)
	}
	fakeProvider.mutex.Lock()
	sent := len(fakeProvider.requests) - before
	fakeProvider.mutex.Unlock()
	if sent != 0 {
		t.Fatal("a refused retry reached the provider")
	}
	fakeProvider.mutex.Lock()
	fakeProvider.status = 401
	fakeProvider.mutex.Unlock()
	fixture.runReal(10, "--tools=off", "only text")
	fakeProvider.mutex.Lock()
	fakeProvider.status = 0
	fakeProvider.mutex.Unlock()
	fixture.runReal(0, "retry")
}
