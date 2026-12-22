package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/search"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// searchFor runs a search for query and fails the test on an error.
func searchFor(t *testing.T, store *Store, query string) []SearchMatch {
	t.Helper()
	parsed, err := search.Parse(query)
	if err != nil {
		t.Fatal(err)
	}
	matches, err := store.Search(context.Background(), parsed.Find, false)
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// TestSearch covers where a match is reported: user messages and answers are found, a message a fork inherited belongs to the parent and names the fork, the fork's own message belongs to the fork, a parent message after the fork point is not shared, and a deleted conversation is not searched.
func TestSearch(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	owner, _ := procinfo.Self()
	if _, err := store.Assistant(ctx, run, chatTurn("The provider has a Rate Limit of 50 requests per minute.", nil)); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	parent, _, err := store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := store.Fork(ctx, parent, procinfo.Route{Key: "test"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Admit(ctx, chat(parent), owner, Message{Instruction: "add a retry budget", Text: "add a retry budget", Cwd: run.WorkDir}, true); err != nil {
		t.Fatal(err)
	}
	child, _, err := store.Acquire(ctx, fork.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Admit(ctx, chat(child), owner, Message{Instruction: "try a token bucket instead", Text: "try a token bucket instead", Cwd: run.WorkDir}, true); err != nil {
		t.Fatal(err)
	}

	// Searching from the fork must stop before the new parent turn and return the fork as the visible holder.
	var visible []InspectionEvent
	if err := store.WalkInspection(ctx, InspectionFilter{Conversations: []string{fork.ID}, Search: true}, func(event InspectionEvent) bool { visible = append(visible, event); return true }); err != nil {
		t.Fatal(err)
	}
	if len(visible) != 3 || visible[0].Text != "try a token bucket instead" || visible[1].Conversation != fork.ID || visible[2].Text != "hello" {
		t.Fatal(visible)
	}
	var remaining []InspectionEvent
	if err := store.WalkInspection(ctx, InspectionFilter{Conversations: []string{fork.ID}, Search: true, After: visible[1].Key}, func(event InspectionEvent) bool { remaining = append(remaining, event); return true }); err != nil || len(remaining) != 1 || remaining[0].Text != "hello" {
		t.Fatal(remaining, err)
	}
	matches := searchFor(t, store, "rate limit")
	if len(matches) != 1 || matches[0].Conversation.ID != conversation.ID || matches[0].Kind != core.EventAssistantTurn || len(matches[0].Forks) != 1 || matches[0].Forks[0].ID != fork.ID {
		t.Fatalf("%+v", matches)
	}
	if match := matches[0]; match.Text[match.Start:match.End] != "Rate" {
		t.Fatal(match.Text[match.Start:match.End])
	}
	if matches = searchFor(t, store, "hello"); len(matches) != 1 || matches[0].Kind != core.EventUserMessage || len(matches[0].Forks) != 1 {
		t.Fatalf("%+v", matches)
	}
	if matches = searchFor(t, store, "retry budget"); len(matches) != 1 || matches[0].Conversation.ID != conversation.ID || len(matches[0].Forks) != 0 {
		t.Fatalf("%+v", matches)
	}
	if matches = searchFor(t, store, "bucket"); len(matches) != 1 || matches[0].Conversation.ID != fork.ID {
		t.Fatalf("%+v", matches)
	}

	other, err := store.Select(ctx, procinfo.Route{Key: "other"}, Selection{New: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	deleted, _, err := store.Acquire(ctx, other.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if deleted, err = store.Admit(ctx, chat(deleted), owner, Message{Instruction: "a secret plan", Text: "a secret plan", Cwd: run.WorkDir}, true); err != nil {
		t.Fatal(err)
	}
	if matches = searchFor(t, store, "secret plan"); len(matches) != 1 {
		t.Fatalf("%+v", matches)
	}
	if err = store.Finish(ctx, deleted, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	if deleted, _, err = store.Acquire(ctx, other.ID, owner); err != nil {
		t.Fatal(err)
	}
	if err = store.Delete(ctx, deleted); err != nil {
		t.Fatal(err)
	}
	if matches = searchFor(t, store, "secret plan"); len(matches) != 0 {
		t.Fatalf("%+v", matches)
	}
}

// BenchmarkSearch times a search over 500 conversations of 30 days of use, three tasks each, with the event sizes of the multi-tool task workload: per task one user message, ten assistant turns, eleven tool results and one build log of 188 KiB. It decided that a plain scan is fast enough and no full-text index is needed. UIO_SEARCH_FIXTURE names a new data directory to build the database in and keep, so the release binary can be timed against it too.
func BenchmarkSearch(b *testing.B) {
	directory := os.Getenv("UIO_SEARCH_FIXTURE")
	if directory == "" {
		directory = b.TempDir()
	}
	store, err := Open(context.Background(), directory, testOptions())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close() })
	if err = searchFixture(store, 500, 3); err != nil {
		b.Fatal(err)
	}
	for _, query := range []string{"absentword", "retry budget", "provider"} {
		parsed, err := search.Parse(query)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(strings.ReplaceAll(query, " ", "_"), func(b *testing.B) {
			for b.Loop() {
				if _, err := store.Search(context.Background(), parsed.Find, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// searchWords is the vocabulary of the fixture's messages. "absentword" is not in it, so searching for it reads every message to the end.
var searchWords = strings.Fields("the a to of and in for is that it with on this be as we can test build file function error provider request retry budget limit rate cache token model output command result change fix bug lib multiply calc script shell run step line value return check pass fail update read write config setting path project folder history conversation answer question code review patch commit branch merge")

// searchFixture inserts conversations of tasks shaped like the multi-tool task workload, directly as rows, because admitting 1500 runs through the run loop would take minutes.
func searchFixture(store *Store, conversations, tasks int) error {
	ctx := context.Background()
	random := rand.New(rand.NewPCG(1, 2))
	words := func(count int) string {
		chosen := make([]string, count)
		for index := range chosen {
			chosen[index] = searchWords[random.IntN(len(searchWords))]
		}
		return strings.Join(chosen, " ")
	}
	blob := func(size int) string {
		var builder strings.Builder
		for builder.Len() < size {
			builder.WriteString(words(12) + "\n")
		}
		return builder.String()[:size]
	}
	encode := func(value any) string {
		encoded, err := textutil.EncodeJSON(value)
		if err != nil {
			panic(err)
		}
		return string(encoded)
	}
	// The sizes of the eleven tool outputs, in task order; the fourth is the build log, of which the model reads an excerpt.
	outputs := []int{1100, 600, 500, 400, 192512, 300, 200, 200, 200, 300, 150}
	start := time.Now().Add(-30 * 24 * time.Hour).UnixMilli()
	return store.transaction(ctx, func(connection *sql.Conn) error {
		insert := func(query string, arguments ...any) (int64, error) {
			result, err := connection.ExecContext(ctx, query, arguments...)
			if err != nil {
				return 0, err
			}
			return result.LastInsertId()
		}
		for conversation := range conversations {
			id := fmt.Sprintf("%032x", conversation+1)
			at := start + int64(conversation)*30*24*3600*1000/int64(conversations)
			if _, err := insert(`INSERT INTO conversations(id,origin,work_dir,created_at_ms,last_active_at_ms) VALUES(?,'new',?,?,?)`, id, fmt.Sprintf("/work/project-%d", conversation%20), at, at); err != nil {
				return err
			}
			for task := range tasks {
				run := fmt.Sprintf("%028x%04d", conversation+1, task)
				if _, err := insert(`INSERT INTO runs(id,conversation_id,role,owner_boot_id,owner_pid,owner_start_us,provider,model,finished_at_ms,status) VALUES(?,?,'primary','boot',1,1,'openai','model',?,'completed')`, run, id, at); err != nil {
					return err
				}
				event := func(kind core.EventKind, call string, payload string) (int64, error) {
					var callValue any
					if call != "" {
						callValue = call
					}
					return insert(`INSERT INTO events(key,conversation_id,run_id,kind,call_id,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),?,?,?,?,?,?)`, id, run, kind, callValue, at, payload)
				}
				if _, err := event(core.EventRunStarted, "", `{"model":"openai/model"}`); err != nil {
					return err
				}
				instruction := words(25)
				if _, err := event(core.EventUserMessage, "", encode(Message{Instruction: instruction, Text: blob(1500) + instruction, Cwd: "/work/project"})); err != nil {
					return err
				}
				output := 0
				for step := range 10 {
					text, callCount := "", 1
					switch {
					case step == 0:
						callCount = 3
					case step == 9:
						text, callCount = words(120), 0
					case step%2 == 1:
						text = words(15)
					}
					var calls []core.Call
					for range callCount {
						calls = append(calls, core.Call{ProviderID: fmt.Sprintf("call_%d", random.Int()), Name: "bash", Arguments: json.RawMessage(`{"commands":["sh scripts/build.sh"]}`)})
					}
					replay := encode(map[string]any{"content": text, "tool_calls": calls, "reasoning": blob(800)})
					turn := core.Turn{Protocol: core.ProtocolResponses, Provider: "openai", Model: "model", Text: text, Calls: calls, Replay: json.RawMessage(replay)}
					assistant, err := event(core.EventAssistantTurn, "", encode(turn))
					if err != nil {
						return err
					}
					for ordinal, call := range calls {
						callID := fmt.Sprintf("%d-%d", step, ordinal)
						if _, err := insert(`INSERT INTO tool_calls(conversation_id,run_id,call_id,assistant_event_id,ordinal) VALUES(?,?,?,?,?)`, id, run, callID, assistant, ordinal); err != nil {
							return err
						}
						full := blob(outputs[output])
						excerpt := full[:min(len(full), 16384)]
						result := core.ToolResultEvent{CallID: callID, ProviderID: call.ProviderID, Result: core.Result{Status: core.ToolCompleted, Output: full, ModelOutput: excerpt}}
						if _, err := event(core.EventToolResult, callID, encode(result)); err != nil {
							return err
						}
						output++
					}
				}
				if _, err := event(core.EventRunFinished, "", `{"status":"completed"}`); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
