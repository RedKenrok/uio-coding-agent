package e2e

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// secretValue is the value the tests put in .env; it must never reach the model or the database.
const secretValue = "tok-abcdef1234567890"

// writeSecrets writes a .env file with secretValue and an example file beside it.
func writeSecrets(t *testing.T, fixture *testFixture) {
	t.Helper()
	writeProject(t, fixture, map[string]string{".env": "API_TOKEN=" + secretValue + "\n", ".env.example": "API_TOKEN=example-placeholder\n"})
}

// storedText returns every event payload of the fixture's database, which is where a leaked value would stay.
func storedText(t *testing.T, fixture *testFixture) string {
	t.Helper()
	rows, err := fixture.database().Query(`SELECT payload_json FROM events ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = rows.Close() }()
	var text strings.Builder
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			t.Fatal(err)
		}
		text.WriteString(payload)
	}
	return text.String()
}

// TestHiddenFilesInSandbox protects secret files from sandboxed commands: cat .env is refused with a note that names sandbox.hidden_files, the example file stays readable, and a uio started from the sandbox cannot attach .env either.
func TestHiddenFilesInSandbox(t *testing.T) {
	fixture := setup(t)
	writeSecrets(t, fixture)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("cat .env; cat .env.example; %q --file .env 'attach'; echo \"file $?\"", binary))
	fakeProvider.configure(fixture, "[sandbox]\nenabled = true\n")
	fixture.runReal(0, "--trust", "read the settings")
	result := toolOutput(fixture)
	if strings.Contains(result, "the shell sandbox is on, but") {
		t.Skip(result)
	}
	if strings.Contains(result, secretValue) || strings.Contains(storedText(t, fixture), secretValue) {
		t.Fatal("the secret reached the stored conversation:", result)
	}
	for _, want := range []string{"example-placeholder", "the shell sandbox hides it", "file 5"} {
		if !strings.Contains(result, want) {
			t.Errorf("tool output lacks %q:\n%s", want, result)
		}
	}
	if !strings.Contains(result, "sandbox.hidden_files") {
		t.Errorf("cat .env must be refused with a note naming sandbox.hidden_files:\n%s", result)
	}
}

// TestSecretValuesRedactedWithoutSandbox protects the second layer: without the sandbox a command can print .env, but its value is replaced before the result is stored, so neither the database nor the next request holds it.
func TestSecretValuesRedactedWithoutSandbox(t *testing.T) {
	fixture := setup(t)
	writeSecrets(t, fixture)
	fakeProvider := delegateRecorder(t, "cat .env")
	fakeProvider.configure(fixture, "[sandbox]\nenabled = false\n")
	fixture.runReal(0, "--trust", "read the settings")
	stored := storedText(t, fixture)
	if strings.Contains(stored, secretValue) || !strings.Contains(stored, "[redacted API_TOKEN]") {
		t.Fatal("the stored result must hold the redacted value:", toolOutput(fixture))
	}
	fakeProvider.mutex.Lock()
	defer fakeProvider.mutex.Unlock()
	last := fakeProvider.requests[len(fakeProvider.requests)-1]
	if bytes.Contains(last, []byte(secretValue)) || !bytes.Contains(last, []byte("[redacted API_TOKEN]")) {
		t.Fatal("the request after the command must hold the redacted value")
	}
}

// TestAttachHiddenFileWarns checks that a person who attaches .env is warned that its contents go to the provider, and that the file is still sent, because the person chose it.
func TestAttachHiddenFileWarns(t *testing.T) {
	fixture := setup(t)
	writeSecrets(t, fixture)
	_, stderr := fixture.run(0, "--trust", "--file", ".env", "check this")
	if !strings.Contains(stderr, ".env matches a hidden file pattern") {
		t.Fatal(stderr)
	}
	if _, stderr = fixture.run(0, "--file", filepath.Join(fixture.workingDirectory, ".env.example"), "and this"); strings.Contains(stderr, "hidden file pattern") {
		t.Fatal("an example file must not warn:", stderr)
	}
	if _, err := os.Stat(filepath.Join(fixture.workingDirectory, ".env")); err != nil {
		t.Fatal(err)
	}
}

// TestUntrackedCredentialsInSandbox protects a key that Git does not track, through a whole run: a command cannot read it, the note names the setting that opens it, a uio started from the sandbox cannot attach it, the model and uio status know the names, and a person who attaches it is warned. A key that a command makes itself is usable in that command.
func TestUntrackedCredentialsInSandbox(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"main.go": "package main\n"})
	writeProject(t, fixture, map[string]string{"certs/server.key": secretValue + "\n"})
	fakeProvider := delegateRecorder(t, fmt.Sprintf("cd certs; cat server.key; %q --file server.key 'attach'; echo \"file $?\"; echo generated-value > new.key; cat new.key", binary))
	fakeProvider.configure(fixture, "[sandbox]\nenabled = true\n")
	fixture.runReal(0, "--trust", "read the key")
	result := toolOutput(fixture)
	if strings.Contains(storedText(t, fixture), secretValue) {
		t.Fatal("the key reached the stored conversation:", result)
	}
	for _, want := range []string{"hides server.key", "sandbox.read_paths", "the shell sandbox hides it", "file 5", "generated-value"} {
		if !strings.Contains(result, want) {
			t.Errorf("tool output lacks %q:\n%s", want, result)
		}
	}
	fakeProvider.mutex.Lock()
	if !bytes.Contains(fakeProvider.requests[0], []byte("when Git does not track them: credentials.json")) {
		t.Error("the first message does not name the credential files")
	}
	fakeProvider.mutex.Unlock()
	if status, _ := fixture.runReal(0, "status", "--json"); !strings.Contains(status, `"hidden_untracked_files":["credentials.json"`) {
		t.Errorf("uio status does not name the credential files:\n%s", status)
	}
	if _, stderr := fixture.run(2, "--references", "explain @certs/server.key"); !strings.Contains(stderr, "visible file") {
		t.Errorf("an inline reference opened the key:\n%s", stderr)
	}
	if _, stderr := fixture.runReal(0, "--file", "certs/server.key", "check this"); !strings.Contains(stderr, "Git does not track it") {
		t.Errorf("no warning about the attached key:\n%s", stderr)
	}
}
