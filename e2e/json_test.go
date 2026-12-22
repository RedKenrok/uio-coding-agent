package e2e

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestEveryJSONResultIsAVersionedObject protects the JSON contract that scripts rely on: every command prints one object, and schema_version is its first member, so a reader can check the version before it reads anything else. login and logout are left out because they need a real sign-in.
func TestEveryJSONResultIsAVersionedObject(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	fakeProvider := delegateRecorder(t, editingCommand)
	fakeProvider.configure(fixture, "")
	check := func(arguments []string, content []byte) string {
		t.Helper()
		output := string(content)
		var object map[string]json.RawMessage
		if err := json.Unmarshal(content, &object); err != nil || !strings.HasPrefix(output, `{"schema_version":1,`) {
			t.Errorf("%q: %v\n%s", arguments, err, output)
		}
		return output
	}
	run := func(arguments ...string) string {
		t.Helper()
		arguments = append(arguments, "--json")
		// The exit code is not checked: an exit such as 11 for kept files still prints the result.
		content, _ := fixture.real(arguments...).Output()
		return check(arguments, content)
	}
	for _, arguments := range [][]string{
		{"--trust", "edit the files"},
		{"status"}, {"status", "--files", "--instructions"}, {"list"}, {"list", "--active"}, {"history"}, {"history", "--events"}, {"history", "--runs"}, {"history", "--reasoning"},
		{"usage"}, {"usage", "cache"}, {"search", "edit"}, {"diff"}, {"undo"}, {"redo"}, {"compact"}, {"name", "first"}, {"status", "--requests", "-c", "first"},
		{"cleanup", "--dry-run"}, {"trust"}, {"settings"}, {"settings", "describe"}, {"settings", "get", "model"},
		{"settings", "set", "output.verbosity", "tools"}, {"settings", "unset", "output.verbosity"}, {"doctor"}, {"--version"},
	} {
		run(arguments...)
	}
	var forked struct {
		Conversation struct {
			ID string `json:"id"`
		} `json:"conversation"`
	}
	if err := json.Unmarshal([]byte(run("fork", "second")), &forked); err != nil {
		t.Fatal(err)
	}
	run("continue", "first")
	run("clear")
	run("delete", forked.Conversation.ID)
	run("restore", forked.Conversation.ID)
	// Without credentials the model commands fall back to the built-in records, so they need no server; the recorder does not answer a model listing.
	for _, arguments := range [][]string{{"models", "anthropic", "--json"}, {"models", "refresh", "--json"}} {
		content, _ := fixture.command(arguments...).Output()
		check(arguments, content)
	}
}
