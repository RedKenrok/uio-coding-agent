package fake

import (
	"context"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
)

// TestTurnsHaveChatShape protects that scripted turns look like real chat turns: the same protocol, streamed text, tool calls and known usage, and they pass the chat projection's validation.
func TestTurnsHaveChatShape(t *testing.T) {
	user, err := projection.Message("user", "context\n---\nUser request\nearlier")
	if err != nil {
		t.Fatal(err)
	}
	system := core.Segment{Role: core.SegmentSystem, JSON: []byte(`"system"`)}
	for _, test := range []struct {
		instruction string
		tools       bool
		text        string
		calls       int
	}{
		{instruction: "héllo wörld", text: "héllo wörld"},
		{instruction: "what did I say?", text: "You said: earlier"},
		{instruction: "fake:tools", tools: true, text: "Checking with the fake tool.", calls: 2},
		{instruction: "fake:tools", text: "Checking with the fake tool.", calls: 2},
	} {
		provider := &Provider{Options: transport.Options{ProviderName: "fake", Model: "echo", Tools: test.tools}, Instruction: test.instruction}
		var streamed strings.Builder
		turn, err := provider.Next(context.Background(), core.Request{Segments: []core.Segment{system, {Role: core.SegmentUser, JSON: user}}}, func(text string) { streamed.WriteString(text) })
		if err != nil {
			t.Fatal(test.instruction, err)
		}
		if turn.Protocol != core.ProtocolChat || turn.Text != test.text || streamed.String() != test.text || len(turn.Calls) != test.calls {
			t.Fatalf("%s: %+v streamed %q", test.instruction, turn, streamed.String())
		}
		if err = projection.For(turn.Protocol).Validate(turn); err != nil {
			t.Fatal(test.instruction, err)
		}
		if !turn.Usage.Known() {
			t.Fatal(test.instruction, "usage unknown")
		}
	}
}

// TestFailure protects the scripted failure instruction, which tests use to exercise error handling.
func TestFailure(t *testing.T) {
	provider := &Provider{Instruction: "fake:fail"}
	if _, err := provider.Next(context.Background(), core.Request{}, func(string) {}); err == nil {
		t.Fatal("scripted failure succeeded")
	}
}
