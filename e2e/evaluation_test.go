package e2e

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// evaluationServer answers every protocol with reasoning and usage that the evaluation views report: Responses with a reasoning summary only when the request asks for one, Chat with reasoning details and Anthropic with a thinking block. Each stream pauses before its first output and again before it ends, so stored timing is never zero.
type evaluationServer struct {
	mutex    sync.Mutex
	requests map[string][][]byte
	server   *httptest.Server
}

// newEvaluationServer starts a fake provider server that answers the responses, chat and native protocols on separate paths and records each path's request bodies.
func newEvaluationServer(t *testing.T) *evaluationServer {
	server := &evaluationServer{requests: map[string][][]byte{}}
	server.server = httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		content, _ := io.ReadAll(request.Body)
		server.mutex.Lock()
		server.requests[request.URL.Path] = append(server.requests[request.URL.Path], content)
		server.mutex.Unlock()
		write := func(value any) {
			encoded, err := textutil.EncodeJSON(value)
			if err != nil {
				panic(err)
			}
			if _, err := fmt.Fprintf(responseWriter, "data: %s\n\n", encoded); err != nil {
				t.Error(err)
			}
			responseWriter.(http.Flusher).Flush()
		}
		// The pauses give each stream a measurable time to first output and duration. They order nothing: a slower machine only lengthens them.
		time.Sleep(30 * time.Millisecond)
		switch request.URL.Path {
		case "/responses":
			summary := []any{}
			if bytes.Contains(content, []byte(`"summary":"auto"`)) {
				summary = []any{map[string]string{"type": "summary_text", "text": "weighed the options"}}
			}
			reasoning := map[string]any{"type": "reasoning", "id": "rs_1", "encrypted_content": "opaque", "summary": summary}
			write(map[string]any{"type": "response.output_item.added", "output_index": 0, "item": reasoning})
			time.Sleep(60 * time.Millisecond)
			write(map[string]any{"type": "response.output_text.delta", "delta": "responses answer"})
			output := []any{reasoning, map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": "responses answer"}}}}
			write(map[string]any{"type": "response.completed", "response": map[string]any{"id": "response", "status": "completed", "output": output, "usage": map[string]any{"input_tokens": 1000, "output_tokens": 40, "input_tokens_details": map[string]int{"cached_tokens": 600}, "output_tokens_details": map[string]int{"reasoning_tokens": 25}}}})
		case "/chat/completions":
			write(map[string]any{"id": "chat", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "reasoning_details": []any{map[string]any{"type": "reasoning.text", "text": "chat thinking", "index": 0}}}, "finish_reason": nil}}})
			time.Sleep(60 * time.Millisecond)
			write(map[string]any{"id": "chat", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "chat answer"}, "finish_reason": "stop"}}})
			write(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 500, "completion_tokens": 20, "completion_tokens_details": map[string]int{"reasoning_tokens": 7}}})
			if _, err := io.WriteString(responseWriter, "data: [DONE]\n\n"); err != nil {
				t.Error(err)
			}
		case "/messages":
			write(map[string]any{"type": "message_start", "message": map[string]any{"id": "message", "usage": map[string]int{"input_tokens": 300, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}}})
			blocks := []any{map[string]string{"type": "thinking", "thinking": "claude thinking", "signature": "signed"}, map[string]string{"type": "text", "text": "anthropic answer"}}
			for i, block := range blocks {
				write(map[string]any{"type": "content_block_start", "index": i, "content_block": block})
				write(map[string]any{"type": "content_block_stop", "index": i})
				time.Sleep(30 * time.Millisecond)
			}
			write(map[string]any{"type": "message_delta", "delta": map[string]string{"stop_reason": "end_turn"}, "usage": map[string]int{"output_tokens": 30}})
			write(map[string]string{"type": "message_stop"})
		default:
			responseWriter.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.server.Close)
	return server
}

// configure writes settings for three providers (responses, chat and native) that all point at this server, with prices so cost columns can be checked. The summary flag turns reasoning summaries on or off.
func (server *evaluationServer) configure(fixture *testFixture, summary bool) {
	base := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(base, 0700); err != nil {
		fixture.t.Fatal(err)
	}
	configuration := fmt.Sprintf("model = \"resp/m\"\neffort = \"\"\n[output]\nreasoning_summary = %t\n", summary)
	for name, protocol := range map[string]string{"resp": "openai-responses", "chat": "openai-chat", "native": "anthropic"} {
		configuration += fmt.Sprintf("[providers.%s]\nprotocol = %q\nbase_url = %q\napi_key_env = \"UIO_RECORDER_KEY\"\nreplay_fields = [\"reasoning_details\"]\n[models.\"%s/m\"]\ncontext_window = 1000000\nmax_output_tokens = 4096\nefforts = [\"low\"]\ninput_price = 1.0\noutput_price = 2.0\n", name, protocol, server.server.URL, name)
	}
	if err := os.WriteFile(filepath.Join(base, "config.toml"), []byte(configuration), 0600); err != nil {
		fixture.t.Fatal(err)
	}
}

// usageJSON is the shape of one row of the JSON usage listing that the evaluation tests decode.
type usageJSON struct {
	Conversation    string          `json:"conversation_id"`
	EventID         string          `json:"event_id"`
	Model           string          `json:"model"`
	Effort          *string         `json:"effort"`
	Usage           usageReportJSON `json:"usage"`
	DurationMS      *int64          `json:"duration_ms"`
	FirstOutputMS   *int64          `json:"first_output_ms"`
	TokensPerSecond *float64        `json:"output_tokens_per_second"`
}

// usageReportJSON is the usage object that every JSON result reporting tokens shares; null means unknown.
type usageReportJSON struct {
	Input      *int64   `json:"input_tokens"`
	Output     *int64   `json:"output_tokens"`
	CacheRead  *int64   `json:"cache_read_tokens"`
	CacheWrite *int64   `json:"cache_write_tokens"`
	Uncached   *int64   `json:"uncached_input_tokens"`
	Reasoning  *int64   `json:"reasoning_tokens"`
	Billed     *int64   `json:"billed_tokens"`
	Cost       *float64 `json:"estimated_cost_usd"`
	Equivalent *float64 `json:"api_equivalent_cost_usd"`
}

// runJSON is the shape of one row of the JSON run listing that the evaluation tests decode.
type runJSON struct {
	Conversation string          `json:"conversation_id"`
	RunID        string          `json:"run_id"`
	Turn         int             `json:"turn"`
	Inherited    bool            `json:"inherited"`
	Model        string          `json:"model"`
	Effort       *string         `json:"effort"`
	Status       *string         `json:"status"`
	Steps        int             `json:"steps"`
	Usage        usageReportJSON `json:"usage"`
	ReadShare    *float64        `json:"cache_read_share"`
	DurationMS   *int64          `json:"duration_ms"`
	Answer       string          `json:"answer_preview"`
}

// Two forks answer the same second request with different models; the evaluation views report each request's output, reasoning and timing and line the runs up side by side.
func TestModelEvaluationViews(t *testing.T) {
	fixture := setup(t)
	server := newEvaluationServer(t)
	server.configure(fixture, false)
	fixture.runReal(0, "--tools=off", "--name", "base", "--effort", "low", "first question")
	fixture.runReal(0, "continue", "base")
	fixture.runReal(0, "fork", "alt")
	fixture.runReal(0, "--tools=off", "--model", "chat/m", "second question")
	fixture.runReal(0, "--tools=off", "-c", "base", "--model", "native/m", "second question")

	output, _ := fixture.runReal(0, "status", "--requests", "-c", "base", "--json")
	var rows []usageJSON
	if err := member(output, "requests", &rows); err != nil || len(rows) != 2 {
		t.Fatal(err, output)
	}
	first, second := rows[0], rows[1]
	if first.Model != "resp/m" || first.Effort == nil || *first.Effort != "low" || *first.Usage.Output != 40 || first.Usage.Reasoning == nil || *first.Usage.Reasoning != 25 {
		t.Fatal(output)
	}
	// The server waits 30 ms before its first byte and 60 ms more before it finishes, so those are lower bounds. The time between the two events is not asserted: a client process that is descheduled after the first event reads both events at once and stamps them in the same millisecond, which is correct behavior for a loaded machine. The rate is then absent, because no time is left to divide by.
	if first.FirstOutputMS == nil || *first.FirstOutputMS < 25 || first.DurationMS == nil || *first.DurationMS < 85 || *first.FirstOutputMS > *first.DurationMS || first.TokensPerSecond != nil && *first.TokensPerSecond <= 0 || (first.TokensPerSecond == nil) != (*first.FirstOutputMS == *first.DurationMS) {
		t.Fatal("timing not stored", output)
	}
	if second.Model != "native/m" || second.Effort == nil || *second.Effort != "low" || second.Usage.Reasoning != nil || *second.Usage.Output != 30 || second.FirstOutputMS == nil {
		t.Fatal("anthropic reports no reasoning tokens", output)
	}
	var stored int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM provider_requests p JOIN provider_attempts a ON a.request_id=p.id AND a.status='completed' WHERE p.event_id=(SELECT id FROM events WHERE key=?) AND a.first_output_at_ms>p.started_at_ms AND a.first_output_at_ms<=p.finished_at_ms`, first.EventID).Scan(&stored); err != nil || stored != 1 {
		t.Fatal("first output time not stored with the request", err, stored)
	}
	text, _ := fixture.runReal(0, "status", "--requests", "-c", "base")
	if header := strings.Fields(strings.SplitN(text, "\n", 2)[0]); strings.Join(header, " ") != "Turn Step Input Cache read Cache write Read share Output Reasoning Time tok/s Cost Miss reason" {
		t.Fatal(text)
	}

	output, _ = fixture.runReal(0, "history", "--runs", "base", "alt", "--json")
	var views []struct {
		Conversation string    `json:"id"`
		Name         string    `json:"name"`
		Runs         []runJSON `json:"runs"`
	}
	if err := member(output, "conversations", &views); err != nil || len(views) != 2 || views[0].Name != "base" || views[1].Name != "alt" {
		t.Fatal(err, output)
	}
	base, alternative := views[0].Runs, views[1].Runs
	if len(base) != 2 || len(alternative) != 2 {
		t.Fatal(output)
	}
	if base[0].Inherited || !alternative[0].Inherited || alternative[0].RunID != base[0].RunID || alternative[0].Conversation != views[0].Conversation || alternative[1].Inherited {
		t.Fatal("inherited runs", output)
	}
	if base[1].Model != "native/m" || alternative[1].Model != "chat/m" || alternative[1].Turn != 2 || base[1].Turn != 2 {
		t.Fatal("models", output)
	}
	if first := base[0]; first.Status == nil || *first.Status != "completed" || first.Steps != 1 || *first.Usage.Input != 1000 || *first.Usage.Output != 40 || *first.Usage.Reasoning != 25 || *first.ReadShare != 0.6 || first.Usage.Cost != nil || base[1].Usage.Cost == nil || first.DurationMS == nil || first.Answer != "responses answer" {
		t.Fatal("run totals", output)
	}
	if alternative[1].Usage.Reasoning == nil || *alternative[1].Usage.Reasoning != 7 || base[1].Usage.Reasoning != nil || alternative[1].Answer != "chat answer" {
		t.Fatal("reasoning totals", output)
	}

	text, _ = fixture.runReal(0, "history", "--runs", "base", "alt")
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 9 || !strings.HasPrefix(lines[0], "base (") || !strings.HasPrefix(lines[5], "alt (") || lines[4] != "" {
		t.Fatalf("%q", lines)
	}
	if !strings.HasPrefix(lines[6], "Turn ") || !strings.HasPrefix(lines[7], "1 (inherited)  resp/m") || !strings.Contains(lines[8], "chat/m") || !strings.HasSuffix(lines[8], "chat answer") {
		t.Fatalf("%q", lines)
	}
	// One table for both blocks keeps every column at the same offset.
	if strings.Index(lines[2], "40") != strings.Index(lines[7], "40") || len(lines[1]) != len(lines[6]) {
		t.Fatalf("columns differ between blocks: %q", lines)
	}

	text, _ = fixture.runReal(0, "history", "-c", "base", "--reasoning")
	if !strings.Contains(text, "(reasoning not available, 25 tokens)\nassistant: responses answer") || !strings.Contains(text, "reasoning: claude thinking\nassistant: anthropic answer") {
		t.Fatal(text)
	}
	text, _ = fixture.runReal(0, "history", "-c", "alt", "--reasoning")
	if !strings.Contains(text, "reasoning: chat thinking\nassistant: chat answer") {
		t.Fatal(text)
	}

	server.configure(fixture, true)
	fixture.runReal(0, "--tools=off", "--name", "summary", "third question")
	output, _ = fixture.runReal(0, "history", "-c", "summary", "--reasoning", "--json")
	var reasoning []struct {
		Text  *string         `json:"reasoning"`
		Usage usageReportJSON `json:"usage"`
		Turn  int             `json:"turn"`
		Step  int             `json:"step"`
	}
	if err := member(output, "requests", &reasoning); err != nil || len(reasoning) != 1 || reasoning[0].Text == nil || *reasoning[0].Text != "weighed the options" || *reasoning[0].Usage.Reasoning != 25 || reasoning[0].Turn != 1 {
		t.Fatal(err, output)
	}
	server.mutex.Lock()
	requests := server.requests["/responses"]
	server.mutex.Unlock()
	if len(requests) != 2 || bytes.Contains(requests[0], []byte(`"summary"`)) || !bytes.Contains(requests[1], []byte(`"reasoning":{"summary":"auto"}`)) {
		t.Fatalf("summary request: %s", requests)
	}

	fixture.runReal(2, "history", "--runs", "usage")
	fixture.runReal(2, "history", "base", "alt")
	fixture.runReal(2, "history", "--runs", "base", "-c", "alt")
}
