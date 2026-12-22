// Command tokencount measures how many tokens each Bash output transform saves on the captured corpus, so a transform is kept only for a measured saving.
//
// OpenAI counts come from the o200k_base encoding, which runs offline. Claude has no local tokenizer, so its counts come from Anthropic's token counting endpoint, which is free of charge but rate limited. Every Claude count is cached by model and text hash, so a repeated run makes no requests unless the corpus or a transform changed.
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tiktoken-go/tokenizer"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash"
)

// main reports a failure on standard error and exits non-zero.
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// variant is one rendering of a fixture whose tokens are counted.
type variant struct {
	name string
	text string
}

// count holds the size of one text variant in bytes and in tokens of the two tokenizers being compared. The Claude figure stays zero when Claude counting is switched off.
type count struct{ bytes, openai, claude int }

// run renders every captured fixture in all output variants, counts their tokens and prints a Markdown table with the saving each transform gives.
func run() error {
	corpus := flag.String("corpus", "tools/tokencount/testdata/corpus", "directory of captured *.out files")
	model := flag.String("claude-model", "claude-sonnet-5-5", "model for Anthropic token counts; empty skips them")
	cachePath := flag.String("cache", "tools/tokencount/testdata/claude-counts.json", "cache of Anthropic token counts")
	environmentFilePath := flag.String("env", ".env", "file that may define ANTHROPIC_API_KEY")
	flag.Parse()

	codec, err := tokenizer.Get(tokenizer.O200kBase)
	if err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(*corpus, "*.out"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no *.out files in %s; run tools/tokencount/capture.sh first", *corpus)
	}
	sort.Strings(files)
	var claude *counter
	if *model != "" {
		key := os.Getenv("ANTHROPIC_API_KEY")
		if key == "" {
			if key, err = environmentKey(*environmentFilePath, "ANTHROPIC_API_KEY"); err != nil {
				return err
			}
		}
		if claude, err = newCounter(*cachePath, *model, key); err != nil {
			return err
		}
		// The cache is written even after a failure, so counts already paid for in rate limit are never requested again.
		defer func() {
			if err := claude.save(); err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
		}()
	}

	measured := append(append([]bash.Transform{}, candidates...), bash.Transforms...)
	header := "| Fixture | Bytes | o200k | Claude | frames |"
	for _, transform := range measured {
		header += " " + transform.Name + " |"
	}
	header += " kept |"
	for _, transform := range bash.FitTransforms {
		header += " " + transform.Name + " at limit |"
	}
	fmt.Println(header)
	fmt.Println("|" + strings.Repeat(" --- |", 6+len(measured)+len(bash.FitTransforms)))
	totals := make([]count, 3+len(measured)+len(bash.FitTransforms))
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		variants := render(string(raw), measured)
		counts := make([]count, len(variants))
		for variantIndex, variant := range variants {
			tokens, err := codec.Count(variant.text)
			if err != nil {
				return err
			}
			counts[variantIndex] = count{bytes: len(variant.text), openai: tokens}
			if claude != nil {
				if counts[variantIndex].claude, err = claude.count(variant.text); err != nil {
					return fmt.Errorf("%s %s: %w", filepath.Base(file), variant.name, err)
				}
			}
			totals[variantIndex].bytes += counts[variantIndex].bytes
			totals[variantIndex].openai += counts[variantIndex].openai
			totals[variantIndex].claude += counts[variantIndex].claude
		}
		fmt.Println(row(strings.TrimSuffix(filepath.Base(file), ".out"), counts, claude != nil))
	}
	fmt.Println(row("**total**", totals, claude != nil))
	return nil
}

// fits reports whether text is within the default tools.output_tokens in o200k tokens, the limit above which the Bash tool applies its lossy fit transforms to an OpenAI model's output.
func fits(text string) bool { return tokens.Within(tokens.O200k, text, bash.DefaultModelTokens) }

// render produces every counted variant of one raw capture. "joined frames" is the output as it was stored before carriage returns were applied; every saving below is relative to "captured", the text the transforms receive. Each measured transform is applied alone; "kept" chains the lossless transforms the Bash tool applies, in its order. Each fit transform is then applied to the kept text as the Bash tool would at the default model limit for an OpenAI model, which leaves output under the limit unchanged.
func render(raw string, measured []bash.Transform) []variant {
	capture := bash.Capture{Limit: len(raw) + 1}
	// Capture writes to bounded memory and always returns a nil error.
	_, _ = capture.Write([]byte(raw))
	captured := capture.Text()
	variants := []variant{{"joined frames", textutil.Clean(raw)}, {"captured", captured}}
	for _, transform := range measured {
		variants = append(variants, variant{transform.Name, transform.Apply(captured)})
	}
	kept := captured
	for _, transform := range bash.Transforms {
		kept = transform.Apply(kept)
	}
	variants = append(variants, variant{"kept", kept})
	for _, transform := range bash.FitTransforms {
		fitted := kept
		if !fits(kept) {
			fitted = transform.Apply(kept, fits)
		}
		variants = append(variants, variant{transform.Name, fitted})
	}
	return variants
}

// row prints the captured size and, per transform, the share of tokens it saves as "o200k% / Claude%". The frames column compares the captured text with the joined frames.
func row(name string, counts []count, withClaude bool) string {
	captured := counts[1]
	claudeText := "n/a"
	if withClaude {
		claudeText = strconv.Itoa(captured.claude)
	}
	line := fmt.Sprintf("| %s | %d | %d | %s | %s |", name, captured.bytes, captured.openai, claudeText, saving(counts[0], captured, withClaude))
	for _, after := range counts[2:] {
		line += " " + saving(captured, after, withClaude) + " |"
	}
	return line
}

// saving formats the percentage of tokens that after saves compared with before, for OpenAI tokens and, when counted, for Claude tokens as well.
func saving(before, after count, withClaude bool) string {
	percent := func(beforeTokens, afterTokens int) string {
		if beforeTokens == 0 {
			return "0%"
		}
		return fmt.Sprintf("%.0f%%", 100*float64(beforeTokens-afterTokens)/float64(beforeTokens))
	}
	if !withClaude {
		return percent(before.openai, after.openai)
	}
	return percent(before.openai, after.openai) + " / " + percent(before.claude, after.claude)
}

// counter asks Anthropic's token counting endpoint and remembers every answer.
type counter struct {
	path     string
	model    string
	key      string
	cache    map[string]int
	client   *http.Client
	overhead int
}

// newCounter opens the persistent cache of Claude token counts and measures the fixed request overhead once. The cache keeps repeated runs free of API calls and rate limit use.
func newCounter(path, model, key string) (*counter, error) {
	counter := &counter{path: path, model: model, key: key, cache: map[string]int{}, client: &http.Client{Timeout: time.Minute}}
	content, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(content, &counter.cache)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	// The endpoint counts the whole request, including the message wrapper. Counting a one-character message measures that wrapper, so it can be subtracted; the result is one token low, which does not change any saving noticeably.
	if counter.overhead, err = counter.request("."); err != nil {
		return nil, err
	}
	return counter, nil
}

// count returns the Claude tokens of text alone, without the request wrapper tokens.
func (counter *counter) count(text string) (int, error) {
	if text == "" {
		return 0, nil
	}
	tokens, err := counter.request(text)
	return max(tokens-counter.overhead, 0), err
}

// request returns the token count of one user message from the cache, or asks the token counting endpoint and caches the answer. Without an API key an uncached count is an error.
func (counter *counter) request(text string) (int, error) {
	sum := sha256.Sum256([]byte(text))
	id := counter.model + ":" + hex.EncodeToString(sum[:])
	if tokens, ok := counter.cache[id]; ok {
		return tokens, nil
	}
	if counter.key == "" {
		return 0, errors.New("ANTHROPIC_API_KEY absent and the count is not cached")
	}
	body, err := json.Marshal(map[string]any{"model": counter.model, "messages": []map[string]string{{"role": "user", "content": text}}})
	if err != nil {
		return 0, err
	}
	for attempt := 0; ; attempt++ {
		request, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages/count_tokens", bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		request.Header.Set("x-api-key", counter.key)
		request.Header.Set("anthropic-version", "2023-06-01")
		request.Header.Set("content-type", "application/json")
		response, err := counter.client.Do(request)
		if err != nil {
			return 0, err
		}
		content, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		// The body is fully read; closing it is cleanup only.
		_ = response.Body.Close()
		if err != nil {
			return 0, err
		}
		// The endpoint is rate limited per minute, so waiting is enough to continue.
		if (response.StatusCode == http.StatusTooManyRequests || response.StatusCode == 529) && attempt < 5 {
			wait, _ := strconv.Atoi(response.Header.Get("retry-after"))
			time.Sleep(time.Duration(max(wait, 5)) * time.Second)
			continue
		}
		if response.StatusCode != http.StatusOK {
			return 0, fmt.Errorf("token counting returned %s: %s", response.Status, textutil.Redact(string(content), counter.key))
		}
		var result struct {
			InputTokens int `json:"input_tokens"`
		}
		if err = json.Unmarshal(content, &result); err != nil {
			return 0, err
		}
		counter.cache[id] = result.InputTokens
		return result.InputTokens, nil
	}
}

// save writes the cache to disk so later runs reuse the counts.
func (counter *counter) save() error {
	content, err := json.MarshalIndent(counter.cache, "", "\t")
	if err != nil {
		return err
	}
	return os.WriteFile(counter.path, append(content, '\n'), 0600)
}

// environmentKey reads one variable from a dotenv file, accepting the "export NAME=value" form and quoted values that shells and most dotenv loaders write.
func environmentKey(path, name string) (string, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// Only reads were made; closing the handle is cleanup only.
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		variableName, variableValue, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(scanner.Text()), "export "), "=")
		if ok && strings.TrimSpace(variableName) == name {
			return strings.Trim(strings.TrimSpace(variableValue), "\"'"), nil
		}
	}
	return "", scanner.Err()
}
