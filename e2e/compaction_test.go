package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/summary"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// smallWindow gives fake/echo a context window that "fake:long N 8000" fills within a few steps, with an output ceiling small enough to leave room for a summary.
const smallWindow = "[limits]\nmax_output_tokens = 1000\n[models.\"fake/echo\"]\ncontext_window = 40000\n"

// writeConfig replaces the fixture's user settings file so a test controls providers and models without touching the real configuration.
func writeConfig(fixture *testFixture, content string) {
	fixture.t.Helper()
	directory := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(directory, 0700); err != nil {
		fixture.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "config.toml"), []byte(content), 0600); err != nil {
		fixture.t.Fatal(err)
	}
}

// envelope is the part of a prompt's JSON result that compaction adds to.
type envelope struct {
	Status      string            `json:"status"`
	Cause       string            `json:"cause"`
	Response    string            `json:"response"`
	Compactions []core.Compaction `json:"compactions"`
}

// decodeEnvelope parses the JSON result of a prompt run and fails the test when the output is not valid JSON.
func decodeEnvelope(t *testing.T, output string) envelope {
	t.Helper()
	var decoded envelope
	if err := json.Unmarshal([]byte(output), &decoded); err != nil {
		t.Fatal(err, output)
	}
	return decoded
}

// countKind returns how many stored events have the given kind, so tests can assert that compaction events were or were not written.
func countKind(fixture *testFixture, kind core.EventKind) int {
	fixture.t.Helper()
	var count int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM events WHERE kind=?`, kind).Scan(&count); err != nil {
		fixture.t.Fatal(err)
	}
	return count
}

// A long task compacts twice and finishes. The run reports each compaction on stderr, in the footer and in its JSON result, the request after a compaction starts with the shared project context and the marker, and history shows the marker as one line.
func TestAutomaticCompactionContinuesTheRun(t *testing.T) {
	fixture := setup(t)
	writeConfig(fixture, smallWindow)
	writeFixtureFile(t, filepath.Join(fixture.workingDirectory, "AGENTS.md"), "project instructions\n")
	request := filepath.Join(filepath.Dir(fixture.dataDirectory), "request.json")
	command := fixture.command("--trust", "fake:long 20 8000")
	command.Env = append(command.Env, "UIO_TEST_REQUEST="+request)
	var stdout, stderr strings.Builder
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		t.Fatal(err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Long task finished after 20 steps.") {
		t.Fatal(stdout.String())
	}
	if count := strings.Count(stderr.String(), "; compacted (summary 200 tokens, kept the last 2 steps)"); count != 2 || !strings.Contains(stderr.String(), "\ncontext ") || !strings.Contains(stderr.String(), " of 40k") {
		t.Fatal("notices", stderr.String())
	}
	// The one-line footer leaves compactions to the notices above it and the verbose list.
	if !strings.Contains(stderr.String(), "↹21 ↑") && !strings.Contains(stderr.String(), "turns 21 in ") || strings.Contains(stderr.String(), "compacted 2") {
		t.Fatal("footer", stderr.String())
	}
	if countKind(fixture, core.EventContextCompacted) != 2 {
		t.Fatal("markers")
	}
	// The last request was sent on the second compacted epoch: system, tools, the marker.
	var segments []core.Segment
	content, err := os.ReadFile(request)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(content, &segments); err != nil {
		t.Fatal(err)
	}
	var first store.Message
	var payload string
	if err = fixture.database().QueryRow(`SELECT payload_json FROM events WHERE kind='user_message' ORDER BY id LIMIT 1`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal([]byte(payload), &first); err != nil || first.SharedContext == 0 {
		t.Fatal("first message has no shared context", err)
	}
	var start []struct{ Content string }
	if err = json.Unmarshal(segments[2].JSON, &start); err != nil || len(start) != 1 {
		t.Fatal(string(segments[2].JSON), err)
	}
	marker := start[0].Content
	if !strings.HasPrefix(marker, first.Text[:first.SharedContext]) || !strings.Contains(marker, "Automatic compaction") || !strings.Contains(marker, "Latest user message, event") || !strings.Contains(marker, "fake:long 20 8000") {
		t.Fatal("compacted start", marker)
	}
	output, _ := fixture.run(0, "history")
	if strings.Count(output, "[compacted: summarized through event ") != 2 || !strings.Contains(output, ", kept from event ") {
		t.Fatal(output)
	}
	output, _ = fixture.run(0, "status", "--requests", "-c", fixture.status().ID, "--json")
	var rows []struct {
		Intent string          `json:"intent"`
		Usage  usageReportJSON `json:"usage"`
	}
	if err = member(output, "requests", &rows); err != nil {
		t.Fatal(err)
	}
	compactions := 0
	for _, row := range rows {
		if row.Intent == "compaction" {
			compactions++
			// The summary request repeats the previous request and reads it from the cache.
			if row.Usage.CacheRead == nil || *row.Usage.CacheRead == 0 {
				t.Fatal("summary request read nothing from the cache", output)
			}
		}
	}
	if compactions != 2 || len(rows) != 23 {
		t.Fatal("usage rows", len(rows), compactions)
	}
	// The run's totals include the summary requests.
	output, _ = fixture.run(0, "history", "--runs", "--json")
	if !strings.Contains(output, `"input_tokens":`) || strings.Contains(output, `"input_tokens":0,`) {
		t.Fatal("run totals omit the summary requests", output)
	}
}

// The JSON result lists each compaction, and a later prompt that starts above the threshold compacts before its first request.
func TestCompactionAtTheFirstRequestOfALaterPrompt(t *testing.T) {
	fixture := setup(t)
	writeConfig(fixture, smallWindow)
	output, _ := fixture.run(0, "--trust", "--json", "fake:long 8 8000")
	if decoded := decodeEnvelope(t, output); decoded.Status != "completed" || len(decoded.Compactions) != 0 {
		t.Fatal(output)
	}
	// A long request pushes the next request over the threshold before its first step.
	output, _ = fixture.run(0, "--json", "fake:long 2 8000 "+strings.Repeat("pad ", 6000))
	decoded := decodeEnvelope(t, output)
	if len(decoded.Compactions) != 1 || decoded.Compactions[0].Cause != "threshold" || decoded.Compactions[0].EstimateBefore <= decoded.Compactions[0].EstimateAfter || decoded.Compactions[0].EventID == "" {
		t.Fatal(output)
	}
	var firstTurn, marker int64
	if err := fixture.database().QueryRow(`SELECT (SELECT min(e.id) FROM events e WHERE e.kind='assistant_turn' AND e.run_id=m.run_id),m.id FROM events m WHERE m.key=?`, decoded.Compactions[0].EventID).Scan(&firstTurn, &marker); err != nil {
		t.Fatal(err)
	}
	if firstTurn < marker {
		t.Fatal("compacted after the first request", firstTurn, marker)
	}
	if !strings.Contains(output, `"compactions":[{"event_id":`) {
		t.Fatal(output)
	}
}

// A fresh conversation whose first message fits the window answers directly, although a summary request would not fit beside it. TestCompactionAtTheFirstRequestOfALaterPrompt covers the same place in a conversation with a history.
func TestFirstMessageThatFitsIsNotCompacted(t *testing.T) {
	fixture := setup(t)
	writeConfig(fixture, smallWindow)
	output, _ := fixture.run(0, "--trust", "--json", strings.Repeat("pad ", 21500))
	if decoded := decodeEnvelope(t, output); decoded.Status != "completed" || len(decoded.Compactions) != 0 {
		t.Fatal(decoded.Status, decoded.Compactions)
	}
}

// An invalid summary is generated once more; a second invalid one ends the run with the context limit.
func TestInvalidSummaryRetriesOnceThenStops(t *testing.T) {
	fixture := setup(t)
	writeConfig(fixture, smallWindow)
	output, _ := fixture.run(0, "--trust", "--json", "fake:long 12 8000 bad-summary-once")
	if decoded := decodeEnvelope(t, output); len(decoded.Compactions) == 0 {
		t.Fatal(output)
	}
	var rejected int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM provider_requests WHERE intent='compaction' AND status='failed'`).Scan(&rejected); err != nil || rejected != 1 {
		t.Fatal("rejected summary requests", rejected, err)
	}
	fixture.run(0, "clear")
	output, stderr := fixture.run(4, "--json", "fake:long 12 8000 bad-summary")
	if decoded := decodeEnvelope(t, output); decoded.Status != "stopped" || decoded.Cause != "limit.context" || len(decoded.Compactions) != 0 {
		t.Fatal(output)
	}
	if !strings.Contains(stderr, "context window full and compaction failed: summary failed validation") || !strings.Contains(stderr, "use uio clear") {
		t.Fatal(stderr)
	}
}

// A summary request the token budget cannot hold stops the run with the token limit.
func TestCompactionRespectsTheTokenBudget(t *testing.T) {
	fixture := setup(t)
	writeConfig(fixture, smallWindow)
	_, stderr := fixture.run(4, "--trust", "--max-tokens", "6000", "fake:long 12 8000")
	if !strings.Contains(stderr, "estimated request exceeds run token limit") || countKind(fixture, core.EventContextCompacted) != 0 {
		t.Fatal(stderr)
	}
}

// An interrupt during the summary request cancels the run without changing the epoch; a kill during it or just before the commit leaves the old epoch for the next run, which recovers the request without repeating it and compacts again.
func TestInterruptAndKillDuringCompaction(t *testing.T) {
	for _, testCase := range []struct {
		point  string
		signal syscall.Signal
	}{{"mid_compaction", syscall.SIGINT}, {"mid_compaction", syscall.SIGKILL}, {"before_compaction_commit", syscall.SIGKILL}} {
		t.Run(testCase.point+"/"+testCase.signal.String(), func(t *testing.T) {
			fixture := setup(t)
			writeConfig(fixture, smallWindow)
			command, _ := paused(fixture, testCase.point, "fake:long 12 8000")
			var epochs int
			if err := fixture.database().QueryRow(`SELECT count(*) FROM projection_epochs`).Scan(&epochs); err != nil {
				t.Fatal(err)
			}
			if err := command.Process.Signal(testCase.signal); err != nil {
				t.Fatal(err)
			}
			err := command.Wait()
			if exitError := (*exec.ExitError)(nil); testCase.signal == syscall.SIGINT && (!errors.As(err, &exitError) || exitError.ExitCode() != 130) {
				t.Fatal(err)
			}
			if testCase.signal == syscall.SIGINT {
				var status string
				if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.status') FROM events WHERE kind='run_finished'`).Scan(&status); err != nil || status != "cancelled" {
					t.Fatal(status, err)
				}
			}
			var after int
			if err := fixture.database().QueryRow(`SELECT count(*) FROM projection_epochs`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after != epochs || countKind(fixture, core.EventContextCompacted) != 0 {
				t.Fatal("interrupted compaction changed the epoch", epochs, after)
			}
			output, _ := fixture.run(0, "--json", "fake:long 2 8000")
			if decoded := decodeEnvelope(t, output); len(decoded.Compactions) != 1 {
				t.Fatal(output)
			}
			var pending, interrupted int
			if err := fixture.database().QueryRow(`SELECT count(*) FILTER (WHERE status='pending'),count(*) FILTER (WHERE status IN ('failed','interrupted') AND intent='compaction') FROM provider_requests`).Scan(&pending, &interrupted); err != nil {
				t.Fatal(err)
			}
			if pending != 0 || testCase.point == "mid_compaction" && interrupted != 1 {
				t.Fatal("summary request recovery", pending, interrupted)
			}
		})
	}
}

// "uio compact" compacts an idle conversation once, reads the history from the cache, and refuses an empty conversation and the options of the removed review workflow.
func TestManualCompact(t *testing.T) {
	fixture := setup(t)
	fixture.run(2, "compact")
	fixture.run(0, "--trust", "first task")
	fixture.run(0, "fake:tools")
	output, stderr := fixture.run(0, "compact", "--json")
	decoded := decodeEnvelope(t, output)
	if decoded.Status != "completed" || len(decoded.Compactions) != 1 || decoded.Compactions[0].Cause != "manual" {
		t.Fatal(output)
	}
	if !strings.Contains(stderr, "; compacted (summary 200 tokens, kept the last 2 steps)") || strings.Contains(stderr, "compacted 1") {
		t.Fatal(stderr)
	}
	var read int64
	if err := fixture.database().QueryRow(`SELECT a.cache_read_tokens FROM provider_requests p JOIN provider_attempts a ON a.request_id=p.id AND a.status='completed' WHERE p.intent='compaction'`).Scan(&read); err != nil || read == 0 {
		t.Fatal("manual summary read nothing from the cache", read, err)
	}
	// The compacted start quotes only the latest user message; the earlier request is left to the summary. The next prompt continues from it.
	var start string
	if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.text') FROM events WHERE kind='context_compacted'`).Scan(&start); err != nil || !strings.Contains(start, "which the task continues from:\n") || !strings.Contains(start, "User request\nfake:tools") || strings.Contains(start, "User request\nfirst task") {
		t.Fatal(start, err)
	}
	fixture.run(0, "next")
	runs, _ := fixture.run(0, "history", "--runs", "--json")
	if strings.Count(runs, `"kind":"compaction"`) != 1 || strings.Count(runs, `"kind":"prompt"`) != 3 {
		t.Fatal("a manual compaction must show as kind compaction and every prompt as kind prompt:", runs)
	}
	for _, arguments := range [][]string{{"compact", "one", "two"}, {"compact", "--list"}, {"compact", "--show", "x"}, {"compact", "--accept", "x"}, {"compact", "--discard", "x"}, {"compact", "--at", "3"}, {"compact", "--model", "fake/echo"}, {"compact", "--max-tokens", "9"}, {"compact", "--timeout", "9"}} {
		fixture.run(2, arguments...)
	}
}

// A rule stated only in the first prompt survives two compactions in a row. The compacted start does not repeat earlier requests, so the rule reaches the last request only because the second summary request replays the first summary and the scripted summary carries its constraints on, as the instructions ask of a model.
func TestRuleSurvivesTwoCompactions(t *testing.T) {
	fixture := setup(t)
	writeConfig(fixture, smallWindow)
	fixture.run(0, "--trust", "rule: never touch main")
	request := filepath.Join(filepath.Dir(fixture.dataDirectory), "request.json")
	command := fixture.command("fake:long 20 8000")
	command.Env = append(command.Env, "UIO_TEST_REQUEST="+request)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	if countKind(fixture, core.EventContextCompacted) != 2 {
		t.Fatal("markers", countKind(fixture, core.EventContextCompacted))
	}
	content, err := os.ReadFile(request)
	if err != nil {
		t.Fatal(err)
	}
	var segments []core.Segment
	var start []struct{ Content string }
	if err = json.Unmarshal(content, &segments); err != nil || len(segments) < 3 || json.Unmarshal(segments[2].JSON, &start) != nil || len(start) != 1 {
		t.Fatal("last request", string(content), err)
	}
	if !strings.Contains(start[0].Content, "\nConstraints\n- never touch main\n") || strings.Contains(start[0].Content, "User request\nrule: never touch main") {
		t.Fatal("compacted start", start[0].Content)
	}
}

// A fork at a run before the compaction inherits the full history; history keeps every event of the compacted conversation.
func TestForkBeforeCompaction(t *testing.T) {
	fixture := setup(t)
	writeConfig(fixture, smallWindow)
	fixture.run(0, "--trust", "early rule: never touch main")
	var before string
	if err := fixture.database().QueryRow(`SELECT key FROM events WHERE kind='run_finished' ORDER BY id DESC LIMIT 1`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "fake:long 12 8000")
	if countKind(fixture, core.EventContextCompacted) == 0 {
		t.Fatal("no compaction")
	}
	output, _ := fixture.run(0, "history")
	if !strings.Contains(output, "user: early rule: never touch main") || !strings.Contains(output, "Step 1 of 12.") {
		t.Fatal("history lost events", output)
	}
	fixture.run(0, "fork", "--at", before)
	output, _ = fixture.run(0, "what did I say?")
	if !strings.Contains(output, "early rule: never touch main") {
		t.Fatal(output)
	}
	if strings.Contains(output, "fake:long") {
		t.Fatal("fork before the compaction saw later requests", output)
	}
}

// chatServer answers openai-chat requests with a scripted reply per request. A summary request gets a valid summary that cites every listed event.
type chatServer struct {
	server   *httptest.Server
	mutex    sync.Mutex
	requests []string
	reply    func(count int, model, last string) chatReply
}

// chatReply describes what the fake chat server answers to one request: reply text or commands, or an error status and body.
type chatReply struct {
	text     string
	commands []string
	// calls are tool calls with their own name and arguments, sent instead of commands.
	calls  []chatCall
	status int
	body   string
	// cost is the usage.cost the answer reports, as OpenRouter does; zero reports none.
	cost float64
}

// chatCall is one tool call of a scripted reply. Its arguments are encoded as JSON.
type chatCall struct {
	name      string
	arguments any
}

// newChatServer starts an OpenAI-chat compatible server whose answers come from the reply callback, which receives the request number, the model and the last message. The server records every request body and stops when the test ends.
func newChatServer(t *testing.T, reply func(count int, model, last string) chatReply) *chatServer {
	server := &chatServer{reply: reply}
	server.server = httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodGet {
			// uio asks for the limits of a model that the settings do not state. That is no request to the model, so it takes no reply of the script.
			http.NotFound(responseWriter, request)
			return
		}
		content, _ := io.ReadAll(request.Body)
		var payload struct {
			Model    string `json:"model"`
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(content, &payload)
		last := ""
		if count := len(payload.Messages); count > 0 {
			last, _ = payload.Messages[count-1].Content.(string)
		}
		server.mutex.Lock()
		server.requests = append(server.requests, string(content))
		count := len(server.requests)
		server.mutex.Unlock()
		var answer chatReply
		if events, ok := summary.ContinuationEvents(last); ok {
			document := summary.Reply{Document: summary.Document{Schema: 1, Objective: "Continue the scripted task.", Constraints: []string{}, Completed: []string{}, Decisions: []string{}, Pending: []string{}, Uncertainties: []string{}}, References: events}
			text, _ := textutil.EncodeJSON(document)
			answer = chatReply{text: string(text)}
		} else {
			crossProcessBoundary()
			answer = server.reply(count, payload.Model, last)
			crossProcessBoundary()
		}
		if answer.status != 0 {
			responseWriter.WriteHeader(answer.status)
			_, _ = io.WriteString(responseWriter, answer.body)
			return
		}
		delta := map[string]any{"role": "assistant", "content": answer.text}
		finish := "stop"
		calls := answer.calls
		if len(answer.commands) > 0 {
			calls = []chatCall{{name: "bash", arguments: map[string]any{"commands": answer.commands, "timeout_seconds": nil}}}
		}
		if len(calls) > 0 {
			var encoded []any
			for index, call := range calls {
				arguments, _ := textutil.EncodeJSON(call.arguments)
				encoded = append(encoded, map[string]any{"index": index, "id": fmt.Sprintf("call-%d-%d", count, index), "type": "function", "function": map[string]string{"name": call.name, "arguments": string(arguments)}})
			}
			delta["tool_calls"] = encoded
			finish = "tool_calls"
		}
		usage := map[string]any{"prompt_tokens": len(content) * 3 / 10, "completion_tokens": 10}
		if answer.cost != 0 {
			usage["cost"] = answer.cost
		}
		for _, event := range []any{
			map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}}},
			map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}},
			map[string]any{"choices": []any{}, "usage": usage},
		} {
			encoded, _ := textutil.EncodeJSON(event)
			_, _ = fmt.Fprintf(responseWriter, "data: %s\n\n", encoded)
		}
		_, _ = io.WriteString(responseWriter, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.server.Close)
	return server
}

// configure points the fixture at this server through a settings file with a parent and a child model, and appends the given model settings.
func (server *chatServer) configure(fixture *testFixture, models string) {
	writeConfig(fixture, fmt.Sprintf("model = \"local/parent\"\n[subagents]\nmodel = \"local/child\"\n[providers.local]\nprotocol = \"openai-chat\"\nbase_url = %q\napi_key_env = \"\"\n%s", server.server.URL+"/v1", models))
}

// snapshot returns a copy of the request bodies received so far, so a test can read them while the server keeps handling requests.
func (server *chatServer) snapshot() []string {
	server.mutex.Lock()
	defer server.mutex.Unlock()
	return append([]string(nil), server.requests...)
}

const localModels = "[models.\"local/parent\"]\ncontext_window = %d\nmax_output_tokens = 1000\nefforts = []\n[models.\"local/child\"]\ncontext_window = 40000\nmax_output_tokens = 1000\nefforts = []\n"

// A provider that refuses a request as too long, although the local estimate let it pass, makes the run compact and retry the step.
func TestOverflowErrorCompactsAndRetries(t *testing.T) {
	fixture := setup(t)
	turns := 0
	server := newChatServer(t, func(count int, _, last string) chatReply {
		turns++
		switch {
		case turns <= 4:
			return chatReply{text: "step " + strings.Repeat("filler ", 400), commands: []string{"true"}}
		case turns == 5:
			return chatReply{status: 400, body: `{"error":{"code":"context_length_exceeded","message":"too long"}}`}
		}
		return chatReply{text: "done after overflow"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	output, _ := fixture.runReal(0, "--trust", "--json", "task")
	decoded := decodeEnvelope(t, output)
	if decoded.Response != "done after overflow" || len(decoded.Compactions) != 1 || decoded.Compactions[0].Cause != "overflow" {
		t.Fatal(output)
	}
	// The refused request is retried after the summary request, not before.
	requests := server.snapshot()
	if len(requests) != 7 || !strings.Contains(requests[5], "The context window is full") {
		t.Fatal("requests after the overflow", len(requests))
	}
}

// A command still running when the history is compacted delivers its late result on the compacted epoch.
func TestRunningCommandAcrossCompaction(t *testing.T) {
	fixture := setup(t)
	turns := 0
	server := newChatServer(t, func(count int, _, last string) chatReply {
		turns++
		switch {
		case turns == 1:
			// Sleep past the 5-second early-result grace window and subsequent turns so the command stays running across compaction even under parallel load.
			return chatReply{text: "start", commands: []string{"sleep 15; echo LATE-RESULT", "echo fast"}}
		case turns <= 9:
			return chatReply{text: "working " + strings.Repeat("filler ", 1500), commands: []string{"true"}}
		}
		return chatReply{text: "all done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 30000))
	output, _ := fixture.runReal(0, "--trust", "--json", "task")
	decoded := decodeEnvelope(t, output)
	if len(decoded.Compactions) == 0 {
		t.Fatal("no compaction", output)
	}
	var late, marker int64
	if err := fixture.database().QueryRow(`SELECT max(id),(SELECT id FROM events WHERE key=?) FROM events WHERE kind='notice' AND json_extract(payload_json,'$.reason')='late_results' AND payload_json LIKE '%LATE-RESULT%'`, decoded.Compactions[0].EventID).Scan(&late, &marker); err != nil || late < marker {
		t.Fatal("late result not delivered after the compaction", late, decoded.Compactions, err)
	}
}

// A subagent compacts its own conversation by the same rules while its parent waits; the parent's history is untouched.
func TestSubagentCompactsWhileParentWaits(t *testing.T) {
	fixture := setup(t)
	child := 0
	server := newChatServer(t, func(count int, model, last string) chatReply {
		if model == "child" {
			child++
			if child <= 16 {
				return chatReply{text: "child step " + strings.Repeat("filler ", 1100), commands: []string{"true"}}
			}
			return chatReply{text: "child done"}
		}
		if strings.Contains(last, "child task") || strings.Contains(last, "conversation ") {
			return chatReply{text: "parent done"}
		}
		return chatReply{text: "delegating", commands: []string{fmt.Sprintf("%q --name child 'child task'", binary)}}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 1000000))
	output, _ := fixture.runReal(0, "--trust", "--json", "parent task")
	if decoded := decodeEnvelope(t, output); len(decoded.Compactions) != 0 {
		t.Fatal("the parent compacted", output)
	}
	var childMarkers, parentMarkers int
	if err := fixture.database().QueryRow(`SELECT count(*) FILTER (WHERE c.origin='subagent'),count(*) FILTER (WHERE c.origin<>'subagent') FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.kind='context_compacted'`).Scan(&childMarkers, &parentMarkers); err != nil {
		t.Fatal(err)
	}
	if childMarkers == 0 || parentMarkers != 0 {
		t.Fatal("compaction markers", childMarkers, parentMarkers)
	}
	assertTreeFinished(fixture)
}

// A history too large for a summary request, here after the window was made smaller, is cut before an earlier step: the summary covers what fits and the rest, including the user message after the cut, is kept verbatim.
func TestTooLargeHistoryIsCutBeforeAnEarlierStep(t *testing.T) {
	fixture := setup(t)
	writeConfig(fixture, smallWindow)
	fixture.run(0, "--trust", "fake:long 8 8000")
	writeConfig(fixture, strings.Replace(smallWindow, "40000", "30000", 1))
	output, _ := fixture.run(0, "--json", "fake:long 1 8000")
	decoded := decodeEnvelope(t, output)
	if len(decoded.Compactions) != 1 || decoded.Compactions[0].Cause != "threshold" {
		t.Fatal(output)
	}
	var through, tail int64
	if err := fixture.database().QueryRow(`SELECT through.id,tail.id FROM events m JOIN events through ON through.key=json_extract(m.payload_json,'$.through') JOIN events tail ON tail.key=json_extract(m.payload_json,'$.tail_from') WHERE m.kind='context_compacted'`).Scan(&through, &tail); err != nil {
		t.Fatal(err)
	}
	if tail == 0 || through != tail-1 {
		t.Fatal("a cut history keeps everything after the cut", through, tail)
	}
}
