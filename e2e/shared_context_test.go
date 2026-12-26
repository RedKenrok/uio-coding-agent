package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// promptBytes serializes a request in the order a provider reads it for prompt caching: every field except the conversation items first, then each item. prompt_cache_key only routes the request, so it is returned separately.
func promptBytes(t *testing.T, body []byte) ([]byte, string) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	key := string(fields["prompt_cache_key"])
	delete(fields, "prompt_cache_key")
	items := requestItems(t, body)
	delete(fields, "messages")
	delete(fields, "input")
	head, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		head = append(append(head, '\n'), item...)
	}
	return head, key
}

// Two conversations in the same directory must send identical bytes up to the request: system text, tools, and the project context that opens the first message. Only then can a provider serve that context from the cache the first of them wrote. On the Responses API, and on a Chat endpoint that accepts it, they also share the cache key, which routes them to the same cache. A subagent shares the bytes of the system prompt up to the delegation guidance, which only its parent gets, and its first message opens with the same project context.
func TestFirstRequestsShareProjectContext(t *testing.T) {
	for _, protocol := range []string{"openai-chat", "openai-responses", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			fixture := setup(t)
			if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "AGENTS.md"), []byte("project-specific instructions\n"), 0600); err != nil {
				t.Fatal(err)
			}
			skill := filepath.Join(fixture.workingDirectory, ".agents", "skills", "notes")
			if err := os.MkdirAll(skill, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: notes\ndescription: Write release notes.\n---\nSteps.\n"), 0600); err != nil {
				t.Fatal(err)
			}
			fakeProvider := newProtocolRecorder(t, fmt.Sprintf("%q --name child 'child task'", binary))
			fakeProvider.configure(fixture, protocol)
			if protocol == "openai-chat" {
				path := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
				content, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(path, append(content, "\n[providers.chat.chat]\ncache_key = 'standard'\n"...), 0600); err != nil {
					t.Fatal(err)
				}
			}
			fixture.runReal(0, "--trust", "parent task")
			fixture.runReal(0, "--new", "another task")
			requests := fakeProvider.snapshot()
			// The parent's first request, the child's, the parent's continuation after the tool result and the new conversation.
			if len(requests) != 4 {
				t.Fatal("request count", len(requests))
			}
			// The declaration holds the name of the tool and one mention in its description; no other text names it.
			if first := []byte(requests[0]); bytes.Count(first, []byte(`"name":"bash_session"`)) != 1 || bytes.Count(first, []byte("bash_session")) != 2 {
				t.Fatal("bash_session is not declared once, or a prompt names it", string(first))
			}
			parent, parentKey := promptBytes(t, requests[0])
			// Anthropic routes by content alone; the OpenAI protocols carry the project key.
			if (protocol == "anthropic") != (parentKey == "") || protocol != "anthropic" && !strings.HasPrefix(parentKey, `"uio:`) {
				t.Fatal("unexpected cache key", protocol, parentKey)
			}
			for _, testCase := range []struct {
				request int
				parent  string
				other   string
				whole   bool
			}{
				{1, "\nDelegate with uio", "", false},
				{3, "parent task", "another task", true},
			} {
				other, otherKey := promptBytes(t, requests[testCase.request])
				count := 0
				for count < len(parent) && count < len(other) && parent[count] == other[count] {
					count++
				}
				if !bytes.HasPrefix(parent[count:], []byte(jsonText(testCase.parent))) || !bytes.HasPrefix(other[count:], []byte(jsonText(testCase.other))) {
					t.Fatalf("request %d diverges at the wrong place:\n%s\n---\n%s", testCase.request, parent[count:min(len(parent), count+80)], other[count:min(len(other), count+80)])
				}
				if !testCase.whole {
					if !bytes.Contains(other, []byte(jsonText("AGENTS.md\nproject-specific instructions\n---\nIf relevant read the file\n"))) {
						t.Fatal("the subagent lacks the project context", string(other))
					}
					continue
				}
				if !bytes.Contains(parent[:count], []byte("project-specific instructions")) || !bytes.Contains(parent[:count], []byte("Write release notes.")) {
					t.Fatal("shared prefix lacks the project context", string(parent[:count]))
				}
				if otherKey != parentKey {
					t.Fatal("cache key differs for the same project context", otherKey, parentKey)
				}
			}
		})
	}
}

// jsonText is text as it appears inside an encoded JSON string.
func jsonText(text string) string {
	content, err := json.Marshal(text)
	if err != nil {
		panic(err)
	}
	return strings.TrimSuffix(strings.TrimPrefix(string(content), `"`), `"`)
}
