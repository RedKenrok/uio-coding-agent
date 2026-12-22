package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// The endpoints the probes call. Each answer is requested without streaming, so a recording holds one complete JSON body per request.
const (
	anthropicURL  = "https://api.anthropic.com/v1/messages"
	responsesURL  = "https://api.openai.com/v1/responses"
	openAIChatURL = "https://api.openai.com/v1/chat/completions"
	openRouterURL = "https://openrouter.ai/api/v1/chat/completions"
	haikuModel    = "claude-haiku-5-5"
	lunaModel     = "gpt-6-luna"
)

// probeModels are the models the probes run on, with their prices in dollars per million tokens from the providers' pricing pages. They cost a fraction of the models uio defaults to and cache by the same rules, and the built-in catalog has no prices for them. Haiku's prices hold up to 100,000 input tokens, which every probe stays under.
var probeModels = map[string]config.Capability{
	"anthropic/" + haikuModel: {InputPrice: pointer(0.10), OutputPrice: pointer(0.50), CachePrice: pointer(0.01), CacheWritePrice: pointer(0.125), CacheWrite1hPrice: pointer(0.20), CacheBreakpoints: true, CacheMinTokens: pointer(int64(512)), CacheLifetime: pointer(int64(300))},
	"openai/" + lunaModel:     {InputPrice: pointer(0.10), OutputPrice: pointer(0.50), CachePrice: pointer(0.01), CacheWritePrice: pointer(0.125), CacheMinTokens: pointer(int64(1024)), CacheLifetime: pointer(int64(1800))},
}

// pointer returns the address of a copy of value, for the optional fields of a record.
func pointer[T any](value T) *T {
	return &value
}

// exchange is one recorded request and the provider's answer. Elapsed is the time since the scenario started, so a replay can show when each request was sent without waiting. The request is kept as a hash: the scenario and its nonce rebuild it exactly, and the full bodies of a long conversation would take megabytes.
type exchange struct {
	Label    string          `json:"label"`
	Elapsed  float64         `json:"elapsed_seconds"`
	URL      string          `json:"url"`
	Request  string          `json:"request_sha256"`
	Status   int             `json:"status"`
	Response json.RawMessage `json:"response"`
}

// recording is everything one scenario sent and received. The nonce starts every prompt of the scenario, so no other scenario or earlier recording shares its cache entries, and a replay reuses it to build the same requests.
type recording struct {
	Scenario  string     `json:"scenario"`
	Started   string     `json:"started"`
	Nonce     string     `json:"nonce"`
	Exchanges []exchange `json:"exchanges"`
}

// session sends the requests of one scenario. Live, it calls the provider, waits for real and saves the recording after every answer, so an interrupted run keeps what it got. Otherwise it answers from the recording and does not wait, so the report costs nothing to produce again.
type session struct {
	live      bool
	path      string
	recording recording
	next      int
	started   time.Time
	client    *http.Client
}

// at waits until offset after the scenario started. Waiting for a point in time instead of for a duration keeps the request latency from adding up over a long scenario.
func (current *session) at(offset time.Duration) {
	if current.live {
		time.Sleep(time.Until(current.started.Add(offset)))
	}
}

// send posts one request body and returns the exchange. A replay checks that the request is the recorded one, because an answer to a different request would make the report wrong.
func (current *session) send(label, url string, body any) (exchange, error) {
	request, err := json.Marshal(body)
	if err != nil {
		return exchange{}, err
	}
	if !current.live {
		if current.next >= len(current.recording.Exchanges) {
			return exchange{}, fmt.Errorf("%s: no recorded answer for %q; record again with -record", current.recording.Scenario, label)
		}
		recorded := current.recording.Exchanges[current.next]
		current.next++
		if recorded.Label != label || recorded.URL != url || recorded.Request != digest(request) {
			return exchange{}, fmt.Errorf("%s: request %q differs from the recording; record again with -record", current.recording.Scenario, label)
		}
		return recorded, nil
	}
	sent := time.Since(current.started)
	status, response, err := current.post(url, request)
	if err != nil {
		return exchange{}, fmt.Errorf("%s: %s: %w", current.recording.Scenario, label, err)
	}
	recorded := exchange{Label: label, Elapsed: sent.Round(time.Second).Seconds(), URL: url, Request: digest(request), Status: status, Response: response}
	current.recording.Exchanges = append(current.recording.Exchanges, recorded)
	return recorded, current.save()
}

// digest returns the hexadecimal SHA-256 hash of a request body.
func digest(request []byte) string {
	sum := sha256.Sum256(request)
	return hex.EncodeToString(sum[:])
}

// post sends one request with the key of its provider and returns the status and body. The body is refused if it contains a key, so a recording can be committed safely.
func (current *session) post(url string, request []byte) (int, json.RawMessage, error) {
	httpRequest, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(request))
	if err != nil {
		return 0, nil, err
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	secrets, err := authorize(httpRequest)
	if err != nil {
		return 0, nil, err
	}
	response, err := current.client.Do(httpRequest)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return 0, nil, err
	}
	for _, secret := range secrets {
		if bytes.Contains(body, []byte(secret)) {
			return 0, nil, errors.New("the answer contains a credential")
		}
	}
	if !json.Valid(body) {
		// Error pages from a proxy are not JSON; keeping them as a string still records what came back.
		body, _ = json.Marshal(string(body))
	}
	return response.StatusCode, body, nil
}

// authorize sets the headers that carry the key of the request's provider, read from the environment, and returns the values that must never appear in a recording.
func authorize(request *http.Request) ([]string, error) {
	variable := map[string]string{"api.anthropic.com": "ANTHROPIC_API_KEY", "api.openai.com": "OPENAI_API_KEY", "openrouter.ai": "OPENROUTER_API_KEY"}[request.URL.Host]
	key := os.Getenv(variable)
	if variable == "" || key == "" {
		return nil, fmt.Errorf("no key for %s: load .env first", request.URL.Host)
	}
	secrets := []string{key}
	switch request.URL.Host {
	case "api.anthropic.com":
		request.Header.Set("x-api-key", key)
		request.Header.Set("anthropic-version", "2023-06-01")
	case "api.openai.com":
		request.Header.Set("Authorization", "Bearer "+key)
		if organization := os.Getenv("OPENAI_API_ORG"); organization != "" {
			request.Header.Set("OpenAI-Organization", organization)
			secrets = append(secrets, organization)
		}
	default:
		request.Header.Set("Authorization", "Bearer "+key)
	}
	return secrets, nil
}

// save writes the recording through a temporary file, so a run stopped halfway never leaves half a file.
func (current *session) save() error {
	data, err := json.MarshalIndent(current.recording, "", "  ")
	if err != nil {
		return err
	}
	temporary := current.path + ".partial"
	if err := os.WriteFile(temporary, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, current.path)
}

// templates are the lines filler text is made of: plain Go statements, the kind of text a coding agent's prompts hold. Random words from a fixed list were tried first and were refused by Anthropic's safety filter in most requests, which made the cache results unusable.
var templates = []string{
	"total%d := count%d + index%d",
	"if value%d > limit%d { return nil }",
	"for index := range items%d { sum%d += index }",
	"result%d = append(result%d, item%d)",
	"name%d := strings.TrimSpace(line%d)",
	"// keep the order of items%d stable for the report",
}

// filler returns about words words of code-like text that is the same for the same seed and differs between seeds, so prompts are cacheable but no two scenarios share a prefix.
func filler(seed string, words int) string {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(seed))
	state := hash.Sum64()
	var builder strings.Builder
	for written := 0; written < words; {
		state = state*6364136223846793005 + 1442695040888963407
		template := templates[state>>32%uint64(len(templates))]
		number := state >> 40 % 1000
		arguments := make([]any, strings.Count(template, "%d"))
		for index := range arguments {
			arguments[index] = number + uint64(index)
		}
		line := fmt.Sprintf(template, arguments...)
		builder.WriteString(line)
		builder.WriteByte('\n')
		written += len(strings.Fields(line))
	}
	return builder.String()
}

// part is one text block of a prompt. A non-empty ttl puts a cache breakpoint with that lifetime on it.
type part struct {
	role string
	text string
	ttl  string
}

// anthropicBody builds a Messages request. The first part is the system prompt and the rest alternate between user and assistant.
func anthropicBody(parts []part) map[string]any {
	block := func(item part) map[string]any {
		value := map[string]any{"type": "text", "text": item.text}
		if item.ttl != "" {
			value["cache_control"] = map[string]string{"type": "ephemeral", "ttl": item.ttl}
		}
		return value
	}
	var messages []map[string]any
	for _, item := range parts[1:] {
		messages = append(messages, map[string]any{"role": item.role, "content": []map[string]any{block(item)}})
	}
	return map[string]any{"model": haikuModel, "max_tokens": 8, "system": []map[string]any{block(parts[0])}, "messages": messages}
}

// chatBody builds a Chat Completions request with Anthropic-style breakpoints on content parts, the form OpenRouter passes on to Anthropic.
func chatBody(model string, parts []part) map[string]any {
	var messages []map[string]any
	for _, item := range parts {
		content := map[string]any{"type": "text", "text": item.text}
		if item.ttl != "" {
			content["cache_control"] = map[string]string{"type": "ephemeral", "ttl": item.ttl}
		}
		messages = append(messages, map[string]any{"role": item.role, "content": []map[string]any{content}})
	}
	return map[string]any{"model": model, "max_tokens": 8, "messages": messages}
}

// responsesBody builds a Responses request with the given cache options. The parts carry no breakpoints: OpenAI places one at the end of the latest message, and the options set its lifetime.
func responsesBody(key string, parts []part, options map[string]any) map[string]any {
	var input []map[string]any
	for _, item := range parts {
		kind := "input_text"
		if item.role == "assistant" {
			kind = "output_text"
		}
		input = append(input, map[string]any{"role": item.role, "content": []map[string]any{{"type": kind, "text": item.text}}})
	}
	body := map[string]any{"model": lunaModel, "input": input, "max_output_tokens": 16, "store": false, "reasoning": map[string]string{"effort": "none"}, "prompt_cache_key": key}
	for name, value := range options {
		body[name] = value
	}
	return body
}

// scenario is one live check. Conversation scenarios also name the simulated policy they are compared with.
type scenario struct {
	name   string
	model  string
	policy string
	run    func(current *session, nonce string) error
}

// conversationShape is the conversation of the live check: the shape of the plan, with the pauses before its five prompts.
var conversationShape = shape{prompts: 5, steps: 5, promptTokens: 300, stepTokens: 1500, answerTokens: 500, stepTime: 15 * time.Second}

// The tokens one filler word makes, measured from the acceptance recordings. Without them, Haiku's conversation would be more than twice as long as the shape and cross the 100,000 tokens from which Haiku costs five times as much.
const (
	haikuTokensPerWord = 2.2
	lunaTokensPerWord  = 1.55
)

// conversationStart is the history before the first prompt, in tokens.
const conversationStart = 10000

// conversationPauses are the waits before each prompt of the live check.
var conversationPauses = []time.Duration{0, 2 * time.Minute, 8 * time.Minute, 25 * time.Minute, 50 * time.Minute}

// conversation runs the live check conversation. Every request has about the token shape that tools/cachecost simulates, given how many tokens the model's tokenizer makes of one filler word, and the model's answer is ignored: the conversation adds fixed text as tool steps and answers, so each policy sends the same tokens. send builds the request for the parts so far and the length of the history before the current prompt.
func conversation(current *session, nonce string, tokensPerWord float64, send func(label string, parts []part, history int) error) error {
	words := func(tokens int64) int { return int(math.Round(float64(tokens) / tokensPerWord)) }
	parts := []part{{role: "system", text: nonce + " " + filler(nonce+"start", words(conversationStart))}}
	offset := time.Duration(0)
	for prompt, pause := range conversationPauses {
		offset += pause
		history := len(parts)
		parts = append(parts, part{role: "user", text: filler(fmt.Sprint(nonce, "prompt", prompt), words(conversationShape.promptTokens))})
		for step := range conversationShape.steps {
			if step > 0 {
				offset += conversationShape.stepTime
				half := words(conversationShape.stepTokens / 2)
				parts = append(parts, part{role: "assistant", text: filler(fmt.Sprint(nonce, "call", prompt, step), half)}, part{role: "user", text: filler(fmt.Sprint(nonce, "result", prompt, step), half)})
			}
			current.at(offset)
			if err := send(fmt.Sprintf("prompt %d step %d", prompt+1, step+1), parts, history); err != nil {
				return err
			}
		}
		parts = append(parts, part{role: "assistant", text: filler(fmt.Sprint(nonce, "answer", prompt), words(conversationShape.answerTokens))})
	}
	return nil
}

// marked copies parts and puts breakpoints on them: ttl on the last part and, when history is positive, historyTTL on the last part before the current prompt.
func marked(parts []part, history int, historyTTL, ttl string) []part {
	copied := slices.Clone(parts)
	if history > 0 && historyTTL != "" {
		copied[history-1].ttl = historyTTL
	}
	copied[len(copied)-1].ttl = ttl
	return copied
}

// anthropicConversation is the live check on Anthropic for one placement of lifetimes.
func anthropicConversation(name, policyName, historyTTL, ttl string) scenario {
	return scenario{name: name, model: "anthropic/" + haikuModel, policy: policyName, run: func(current *session, nonce string) error {
		return conversation(current, nonce, haikuTokensPerWord, func(label string, parts []part, history int) error {
			_, err := current.send(label, anthropicURL, anthropicBody(marked(parts, history, historyTTL, ttl)))
			return err
		})
	}}
}

// openAIConversation is the live check on the OpenAI Responses API for one lifetime.
func openAIConversation(name, policyName, ttl string) scenario {
	return scenario{name: name, model: "openai/" + lunaModel, policy: policyName, run: func(current *session, nonce string) error {
		return conversation(current, nonce, lunaTokensPerWord, func(label string, parts []part, _ int) error {
			parts = slices.Clone(parts)
			parts[0].role = "developer"
			_, err := current.send(label, responsesURL, responsesBody(nonce, parts, map[string]any{"prompt_cache_options": map[string]string{"ttl": ttl}}))
			return err
		})
	}}
}

// prefix returns a system prompt of about words tokens that only this scenario and label use.
func prefix(nonce, label string, words int) string {
	return nonce + " " + label + " " + filler(nonce+label, words)
}

// pauseScenario writes a prefix, waits, and sends the same prefix again, to see whether the entry outlived the pause. Two short requests a few seconds apart come first, so the read after the pause is not the first read of the entry.
func pauseScenario(name, model string, pause time.Duration, send func(current *session, label string) error) scenario {
	return scenario{name: name, model: model, run: func(current *session, _ string) error {
		if err := send(current, "write"); err != nil {
			return err
		}
		current.at(10 * time.Second)
		if err := send(current, "read at once"); err != nil {
			return err
		}
		current.at(10*time.Second + pause)
		return send(current, fmt.Sprintf("read after %s", pause))
	}}
}

// growing sends six requests ten seconds apart, each one step longer than the one before, with a breakpoint at the end. Each request should read what the one before it wrote. With rolling, the request also keeps a breakpoint where the request before it ended, so the read does not depend on the lookback from the new end.
func growing(name, ttl string, rolling bool) scenario {
	return scenario{name: name, model: "anthropic/" + haikuModel, run: func(current *session, nonce string) error {
		parts := []part{{role: "system", text: prefix(nonce, "system", 3000)}, {role: "user", text: filler(nonce+"prompt", 200)}}
		for step := range 6 {
			if step > 0 {
				parts = append(parts, part{role: "assistant", text: filler(fmt.Sprint(nonce, "call", step), 300)}, part{role: "user", text: filler(fmt.Sprint(nonce, "result", step), 300)})
			}
			current.at(time.Duration(step) * 10 * time.Second)
			marks := marked(parts, 0, "", ttl)
			if rolling && step > 0 {
				marks[len(marks)-3].ttl = ttl
			}
			if _, err := current.send(fmt.Sprintf("step %d", step+1), anthropicURL, anthropicBody(marks)); err != nil {
				return err
			}
		}
		return nil
	}}
}

// scenarios lists every live check of the cache lifetimes plan.
func scenarios() []scenario {
	list := []scenario{
		{name: "anthropic-mixed-lifetimes", model: "anthropic/" + haikuModel, run: func(current *session, nonce string) error {
			// One request with a one-hour breakpoint on the system prompt and a five-minute one on the message, then the same request again, shows whether the endpoint accepts mixed lifetimes and how it reports their writes.
			parts := []part{{role: "system", text: prefix(nonce, "system", 3000), ttl: "1h"}, {role: "user", text: filler(nonce+"message", 2000), ttl: "5m"}}
			for _, label := range []string{"write", "read"} {
				if _, err := current.send(label, anthropicURL, anthropicBody(parts)); err != nil {
					return err
				}
			}
			return nil
		}},
		{name: "anthropic-one-hour-over-five-minutes", model: "anthropic/" + haikuModel, run: func(current *session, nonce string) error {
			// The simulation assumes that a one-hour breakpoint over a prefix read from a five-minute entry stores nothing new. If it did store an hour, the request after ten minutes would read.
			system := prefix(nonce, "system", 3000)
			message := filler(nonce+"message", 200)
			send := func(label, ttl string) error {
				_, err := current.send(label, anthropicURL, anthropicBody([]part{{role: "system", text: system, ttl: ttl}, {role: "user", text: message}}))
				return err
			}
			if err := send("write 5m", "5m"); err != nil {
				return err
			}
			current.at(10 * time.Second)
			if err := send("1h over the 5m entry", "1h"); err != nil {
				return err
			}
			current.at(10*time.Second + 10*time.Minute)
			return send("1h after 10 minutes", "1h")
		}},
		{name: "anthropic-read-renews-one-entry", model: "anthropic/" + haikuModel, run: func(current *session, nonce string) error {
			// The simulation assumes that a read renews only the entry it read. Both entries are written at once; at four minutes only the longer one is read; at eight minutes the shorter one is alive only if that read renewed it too.
			system := prefix(nonce, "system", 3000)
			message := filler(nonce+"message", 2000)
			question := filler(nonce+"question", 100)
			both := []part{{role: "system", text: system, ttl: "5m"}, {role: "user", text: message, ttl: "5m"}}
			if _, err := current.send("write both", anthropicURL, anthropicBody(both)); err != nil {
				return err
			}
			current.at(4 * time.Minute)
			if _, err := current.send("read the longer one", anthropicURL, anthropicBody([]part{both[0], both[1]})); err != nil {
				return err
			}
			current.at(8 * time.Minute)
			_, err := current.send("read the shorter one", anthropicURL, anthropicBody([]part{{role: "system", text: system, ttl: "5m"}, {role: "user", text: question}}))
			return err
		}},
		{name: "anthropic-unread-entry-after-eight-minutes", model: "anthropic/" + haikuModel, run: func(current *session, nonce string) error {
			// The control for the renewal check: the same two entries, but nothing reads them before eight minutes. If the shorter one is still read, five-minute entries simply live longer than five minutes, and the renewal check proves nothing.
			system := prefix(nonce, "system", 3000)
			both := []part{{role: "system", text: system, ttl: "5m"}, {role: "user", text: filler(nonce+"message", 2000), ttl: "5m"}}
			if _, err := current.send("write both", anthropicURL, anthropicBody(both)); err != nil {
				return err
			}
			current.at(8 * time.Minute)
			_, err := current.send("read the shorter one", anthropicURL, anthropicBody([]part{{role: "system", text: system, ttl: "5m"}, {role: "user", text: filler(nonce+"question", 100)}}))
			return err
		}},
		{name: "openai-cache-options", model: "openai/" + lunaModel, run: func(current *session, nonce string) error {
			// Which cache settings the Responses and Chat Completions endpoints accept for this model, each on its own prefix so one cannot read another's entry.
			attempts := []struct {
				label, url string
				options    map[string]any
			}{
				{"responses ttl 30m", responsesURL, map[string]any{"prompt_cache_options": map[string]string{"ttl": "30m"}}},
				{"responses ttl 12h", responsesURL, map[string]any{"prompt_cache_options": map[string]string{"ttl": "12h"}}},
				{"responses retention 24h", responsesURL, map[string]any{"prompt_cache_retention": "24h"}},
				{"chat ttl 12h", openAIChatURL, map[string]any{"prompt_cache_options": map[string]string{"ttl": "12h"}}},
			}
			for _, attempt := range attempts {
				parts := []part{{role: "developer", text: prefix(nonce, attempt.label, 2000)}, {role: "user", text: "Say ok."}}
				body := responsesBody(nonce+attempt.label, parts, attempt.options)
				if attempt.url == openAIChatURL {
					body = chatBody(lunaModel, parts)
					body["prompt_cache_key"] = nonce + attempt.label
					delete(body, "max_tokens")
					body["max_completion_tokens"] = 16
					body["reasoning_effort"] = "none"
					for name, value := range attempt.options {
						body[name] = value
					}
				}
				for _, round := range []string{"write", "read"} {
					if _, err := current.send(attempt.label+" "+round, attempt.url, body); err != nil {
						return err
					}
				}
			}
			return nil
		}},
		{name: "openrouter-cache-options", model: "openai/" + lunaModel, run: func(current *session, nonce string) error {
			// Whether OpenRouter passes the lifetimes on: Anthropic breakpoints with mixed lifetimes, and OpenAI's twelve-hour option.
			anthropicParts := []part{{role: "system", text: prefix(nonce, "anthropic", 3000), ttl: "1h"}, {role: "user", text: filler(nonce+"message", 2000), ttl: "5m"}}
			openAIParts := []part{{role: "system", text: prefix(nonce, "openai", 2000)}, {role: "user", text: "Say ok."}}
			openAI := chatBody("openai/"+lunaModel, openAIParts)
			openAI["prompt_cache_options"] = map[string]string{"ttl": "12h"}
			openAI["reasoning"] = map[string]string{"effort": "none"}
			for _, attempt := range []struct {
				label string
				body  map[string]any
			}{{"anthropic mixed", chatBody("anthropic/claude-haiku-5.5", anthropicParts)}, {"openai ttl 12h", openAI}} {
				for _, round := range []string{"write", "read"} {
					if _, err := current.send(attempt.label+" "+round, openRouterURL, attempt.body); err != nil {
						return err
					}
				}
			}
			return nil
		}},
		anthropicConversation("conversation-anthropic-5m", "5 minutes", "", "5m"),
		anthropicConversation("conversation-anthropic-1h", "1 hour", "", "1h"),
		anthropicConversation("conversation-anthropic-1h-before-prompt", "1 hour before the prompt", "1h", "5m"),
		openAIConversation("conversation-openai-30m", "default 30m0s", "30m"),
		openAIConversation("conversation-openai-12h", "12 hours", "12h"),
	}
	list = append(list, growing("anthropic-growing-5m", "5m", false), growing("anthropic-growing-1h", "1h", false), growing("anthropic-growing-5m-rolling", "5m", true))
	for _, minutes := range []int{2, 3, 4} {
		list = append(list, pauseScenario(fmt.Sprintf("anthropic-pause-%d-5m", minutes), "anthropic/"+haikuModel, time.Duration(minutes)*time.Minute, func(current *session, label string) error {
			_, err := current.send(label, anthropicURL, anthropicBody([]part{{role: "system", text: prefix(current.recording.Nonce, "system", 3000), ttl: "5m"}, {role: "user", text: "Say ok."}}))
			return err
		}))
	}
	for _, minutes := range []int{10, 20, 40, 70} {
		pause := time.Duration(minutes) * time.Minute
		list = append(list, pauseScenario(fmt.Sprintf("anthropic-pause-%d-1h", minutes), "anthropic/"+haikuModel, pause, func(current *session, label string) error {
			_, err := current.send(label, anthropicURL, anthropicBody([]part{{role: "system", text: prefix(current.recording.Nonce, "system", 3000), ttl: "1h"}, {role: "user", text: "Say ok."}}))
			return err
		}))
		for _, ttl := range []string{"30m", "12h"} {
			list = append(list, pauseScenario(fmt.Sprintf("openai-pause-%d-%s", minutes, ttl), "openai/"+lunaModel, pause, func(current *session, label string) error {
				parts := []part{{role: "developer", text: prefix(current.recording.Nonce, "system", 2000)}, {role: "user", text: "Say ok."}}
				_, err := current.send(label, responsesURL, responsesBody(current.recording.Nonce, parts, map[string]any{"prompt_cache_options": map[string]string{"ttl": ttl}}))
				return err
			}))
		}
	}
	return list
}

// measured is the usage one answer reports, in the provider's own split: total input, the tokens read and written per lifetime, and output.
type measured struct {
	input, read, writeShort, writeLong, output int64
	cost                                       *float64
	failure                                    string
	refused                                    bool
}

// measure reads the usage from an answer of any of the probed endpoints. Fields an endpoint does not have stay zero.
func measure(recorded exchange) measured {
	var body struct {
		Usage struct {
			InputTokens   int64 `json:"input_tokens"`
			OutputTokens  int64 `json:"output_tokens"`
			CacheRead     int64 `json:"cache_read_input_tokens"`
			CacheCreation int64 `json:"cache_creation_input_tokens"`
			Creation      struct {
				Short int64 `json:"ephemeral_5m_input_tokens"`
				Long  int64 `json:"ephemeral_1h_input_tokens"`
			} `json:"cache_creation"`
			InputDetails struct {
				Cached  int64 `json:"cached_tokens"`
				Written int64 `json:"cache_write_tokens"`
				Split   struct {
					Short int64 `json:"ttl_30m_tokens"`
					Long  int64 `json:"ttl_12h_tokens"`
				} `json:"cache_write_tokens_details"`
			} `json:"input_tokens_details"`
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			PromptDetails    struct {
				Cached  int64 `json:"cached_tokens"`
				Written int64 `json:"cache_write_tokens"`
			} `json:"prompt_tokens_details"`
			Cost *float64 `json:"cost"`
		} `json:"usage"`
		Error      json.RawMessage `json:"error"`
		StopReason string          `json:"stop_reason"`
	}
	if err := json.Unmarshal(recorded.Response, &body); err != nil {
		return measured{failure: fmt.Sprintf("HTTP %d: %s", recorded.Status, strings.TrimSpace(string(recorded.Response)))}
	}
	result := measured{cost: body.Usage.Cost, refused: body.StopReason == "refusal"}
	if recorded.Status != http.StatusOK || len(body.Error) > 0 && string(body.Error) != "null" {
		var detail struct {
			Message string `json:"message"`
		}
		message := string(body.Error)
		if json.Unmarshal(body.Error, &detail) == nil && detail.Message != "" {
			message = detail.Message
		}
		result.failure = fmt.Sprintf("HTTP %d: %s", recorded.Status, message)
		return result
	}
	usage := body.Usage
	switch {
	case strings.HasSuffix(recorded.URL, "/messages"):
		result.input = usage.InputTokens + usage.CacheRead + usage.CacheCreation
		result.read, result.writeShort, result.writeLong, result.output = usage.CacheRead, usage.Creation.Short, usage.Creation.Long, usage.OutputTokens
	case strings.HasSuffix(recorded.URL, "/responses"):
		result.input, result.read, result.output = usage.InputTokens, usage.InputDetails.Cached, usage.OutputTokens
		result.writeShort, result.writeLong = usage.InputDetails.Split.Short, usage.InputDetails.Split.Long
	default:
		// Chat Completions reports no split by lifetime, so every write counts as short.
		result.input, result.read, result.output = usage.PromptTokens, usage.PromptDetails.Cached, usage.CompletionTokens
		result.writeShort = usage.PromptDetails.Written
	}
	return result
}

// usage converts a measurement to the usage uio prices, with the long writes in the one-hour field as the simulation reports them.
func (result measured) usage() core.Usage {
	written := result.writeShort + result.writeLong
	return core.Usage{Input: result.input, Output: result.output, Cached: pointer(result.read), CacheWrite: &written, CacheWrite5m: pointer(result.writeShort), CacheWrite1h: pointer(result.writeLong)}
}

// runProbe runs or replays the live checks and prints a report. Recording calls the providers, waits through every pause (the longest scenario takes about 90 minutes) and replaces the recordings it runs; replaying reads them and takes no time.
func runProbe(arguments []string) error {
	flags := flag.NewFlagSet("probe", flag.ContinueOnError)
	live := flags.Bool("record", false, "call the providers and replace the recordings (costs money; load .env first)")
	only := flags.String("only", "", "comma-separated scenario names; empty runs all")
	directory := flags.String("recordings", filepath.Join("tools", "cachecost", "testdata", "probe"), "folder of the recordings")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	var chosen []scenario
	for _, item := range scenarios() {
		if *only == "" || slices.Contains(strings.Split(*only, ","), item.name) {
			chosen = append(chosen, item)
		}
	}
	if len(chosen) == 0 {
		return fmt.Errorf("no scenario matches %q", *only)
	}
	if *live {
		if err := os.MkdirAll(*directory, 0o700); err != nil {
			return err
		}
	}
	sessions := make([]*session, len(chosen))
	failures := make([]error, len(chosen))
	var group sync.WaitGroup
	for index, item := range chosen {
		current := &session{live: *live, path: filepath.Join(*directory, item.name+".json"), started: time.Now(), client: &http.Client{Timeout: 2 * time.Minute}}
		if *live {
			random := make([]byte, 6)
			_, _ = rand.Read(random)
			current.recording = recording{Scenario: item.name, Started: current.started.UTC().Format(time.DateOnly), Nonce: "probe-" + hex.EncodeToString(random)}
		} else {
			replayed, err := replaying(item, *directory)
			if err != nil {
				failures[index] = err
				continue
			}
			current = replayed
		}
		sessions[index] = current
		group.Add(1)
		go func() {
			defer group.Done()
			failures[index] = item.run(current, current.recording.Nonce)
		}()
	}
	group.Wait()
	return report(os.Stdout, chosen, sessions, failures)
}

// replaying loads the recording of one scenario from directory for a replay.
func replaying(item scenario, directory string) (*session, error) {
	current := &session{path: filepath.Join(directory, item.name+".json")}
	data, err := os.ReadFile(current.path)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &current.recording); err != nil {
		return nil, fmt.Errorf("%s: %w", current.path, err)
	}
	return current, nil
}

// printf writes to the report. A failed write to standard output leaves nothing useful to do, so its error is dropped here once instead of at every line.
func printf(output io.Writer, format string, arguments ...any) {
	_, _ = fmt.Fprintf(output, format, arguments...)
}

// report prints one table per scenario and, for the conversation scenarios, the measured cost of each policy beside the simulated cost.
func report(output io.Writer, chosen []scenario, sessions []*session, failures []error) error {
	var problems []error
	type total struct {
		measured, simulated float64
		model, policy       string
	}
	var totals []total
	for index, item := range chosen {
		if failures[index] != nil {
			problems = append(problems, failures[index])
		}
		if sessions[index] == nil {
			continue
		}
		recorded := sessions[index].recording
		printf(output, "\n### %s (%s, recorded %s)\n\n| Request | Time | Input | Read | Write short | Write long | Billed | Result |\n| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |\n", item.name, item.model, recorded.Started)
		var usages []core.Usage
		for _, sent := range recorded.Exchanges {
			result := measure(sent)
			outcome := "ok"
			if result.refused {
				// A refused request is still billed, but whether its prefix stays cached is unknown, so a scenario with refusals proves nothing about the cache.
				outcome = "refused"
			}
			if result.failure != "" {
				outcome = strings.ReplaceAll(result.failure, "|", "/")
			}
			billed := ""
			if result.cost != nil {
				billed = fmt.Sprintf("%.7f", *result.cost)
			}
			printf(output, "| %s | %s | %d | %d | %d | %d | %s | %s |\n", sent.Label, time.Duration(sent.Elapsed)*time.Second, result.input, result.read, result.writeShort, result.writeLong, billed, outcome)
			usages = append(usages, result.usage())
		}
		if item.policy == "" {
			continue
		}
		record := probeModels[item.model]
		compared, record, subdivided := policies(record)
		index := slices.IndexFunc(compared, func(candidate policy) bool { return candidate.name == item.policy })
		if index < 0 {
			return fmt.Errorf("%s: no simulated policy %q", item.name, item.policy)
		}
		simulated := simulate(conversationShape, conversationStart, conversationPauses, compared[index])
		for position := range usages {
			// Output is the same under every policy, so the comparison leaves it out as the simulation does.
			usages[position].Output = 0
		}
		measuredCost, simulatedCost := price(record, usages, subdivided), price(record, simulated, subdivided)
		if measuredCost == nil || simulatedCost == nil || len(usages) != len(simulated) {
			printf(output, "\nThe conversation is incomplete or cannot be priced.\n")
			continue
		}
		// Filler words do not make exactly the planned number of tokens, so the simulated cost is scaled by how much longer the first measured request was. Every part of the conversation is the same filler, so the error grows evenly and scaling removes most of it.
		scale := float64(usages[0].Input) / float64(simulated[0].Input)
		printf(output, "\nInput cost: measured %.6f dollars, simulated %.6f dollars (scaled by %.3f to the measured tokens).\n", *measuredCost, *simulatedCost*scale, scale)
		totals = append(totals, total{measured: *measuredCost, simulated: *simulatedCost * scale, model: item.model, policy: item.policy})
	}
	if len(totals) > 0 {
		printf(output, "\n### Live check against the simulation\n\n| Model | Policy | Measured | Against the first policy | Simulated | Against the first policy |\n| --- | --- | ---: | ---: | ---: | ---: |\n")
		first := map[string]total{}
		for _, row := range totals {
			if _, ok := first[row.model]; !ok {
				first[row.model] = row
			}
			base := first[row.model]
			printf(output, "| %s | %s | %.6f | %+.0f%% | %.6f | %+.0f%% |\n", row.model, row.policy, row.measured, (row.measured/base.measured-1)*100, row.simulated, (row.simulated/base.simulated-1)*100)
		}
	}
	return errors.Join(problems...)
}
