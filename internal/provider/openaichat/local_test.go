package openaichat

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
)

// TestLocalServer checks interoperability with a real local chat server such as llama.cpp or Ollama. It only runs when an endpoint is given, so the normal suite never needs a model download.
func TestLocalServer(t *testing.T) {
	url := os.Getenv("UIO_LOCAL_CHAT_URL")
	if url == "" {
		t.Skip("set UIO_LOCAL_CHAT_URL for a running llama.cpp or Ollama /v1 endpoint")
	}
	model := os.Getenv("UIO_LOCAL_CHAT_MODEL")
	if model == "" {
		model = "fixture"
	}
	provider := Provider{Options: transport.Options{URL: url, Model: model, MaxOutput: 32, ContextWindow: 4096}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	segments := []core.Segment{{Role: "system", JSON: []byte(`"Tell a short story."`)}, {Role: "user", JSON: []byte(`[{"role":"user","content":"Once upon a time"}]`)}}
	visible := ""
	turn, err := provider.Next(ctx, core.Request{Segments: segments}, func(text string) { visible += text })
	var limit *core.LimitError
	if err != nil && (!errors.As(err, &limit) || limit.Kind != "output_limit" || visible == "") {
		t.Fatal(err)
	}
	if err == nil && turn.Text == "" {
		t.Fatal("empty local answer")
	}
	t.Logf("local response: %d streamed bytes, output limit: %t", len(visible), limit != nil)
}
