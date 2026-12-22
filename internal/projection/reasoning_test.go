package projection

import (
	"encoding/json"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestReasoningFromRecordedTurns protects reading reasoning text and token counts from recorded replays of each protocol, including that a missing count stays unknown and malformed or unknown replays give nothing.
func TestReasoningFromRecordedTurns(t *testing.T) {
	// reported is the reasoning token count the adapter put in the turn's usage; a negative value means the provider reported none.
	turn := func(protocol core.Protocol, replay string, reported int64) core.Turn {
		turn := core.Turn{Protocol: protocol, Replay: json.RawMessage(replay)}
		if reported >= 0 {
			turn.Usage.Reasoning = &reported
		}
		return turn
	}
	for name, testCase := range map[string]struct {
		turn   core.Turn
		text   string
		tokens int64
	}{
		"responses summary": {turn(core.ProtocolResponses,
			`[{"type":"reasoning","encrypted_content":"x","summary":[{"type":"summary_text","text":"first"},{"type":"summary_text","text":" second "}]},{"type":"message","content":[{"type":"output_text","text":"answer"}]}]`, 25), "first\n\nsecond", 25},
		"responses reasoning text": {turn(core.ProtocolResponses,
			`[{"type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"raw thought"}]}]`, 0), "raw thought", 0},
		"responses without details": {turn(core.ProtocolResponses, `[{"type":"reasoning","summary":[]}]`, -1), "", -1},
		"chat details": {turn(core.ProtocolChat,
			`[{"role":"assistant","content":"a","reasoning_details":[{"type":"reasoning.text","text":"step"},{"type":"reasoning.encrypted","data":"x"},{"type":"reasoning.summary","summary":"short"}]}]`, 7), "step\n\nshort", 7},
		"chat plain field": {turn(core.ProtocolChat, `[{"role":"assistant","content":"a","reasoning_content":"plain"}]`, -1), "plain", -1},
		"anthropic thinking": {turn(core.ProtocolAnthropic,
			`[{"role":"assistant","content":[{"type":"thinking","thinking":"pondered","signature":"s"},{"type":"redacted_thinking","data":"x"},{"type":"text","text":"a"}]}]`, -1), "pondered", -1},
		"anthropic redacted": {turn(core.ProtocolAnthropic, `[{"role":"assistant","content":[{"type":"redacted_thinking","data":"x"}]}]`, -1), "", -1},
		"gemini thought": {turn(core.ProtocolGemini,
			`[{"role":"model","parts":[{"text":"checked files","thought":true,"thoughtSignature":"sig1"},{"text":"done"}]}]`, 42), "checked files", 42},
		"malformed":        {turn(core.ProtocolResponses, `{`, -1), "", -1},
		"unknown protocol": {turn("other", `[]`, -1), "", -1},
	} {
		got := For(testCase.turn.Protocol).Reasoning(testCase.turn)
		if got.Text != testCase.text {
			t.Errorf("%s: text %q", name, got.Text)
		}
		switch {
		case testCase.tokens < 0 && got.Tokens != nil:
			t.Errorf("%s: an unreported count must stay unknown, got %d", name, *got.Tokens)
		case testCase.tokens >= 0 && (got.Tokens == nil || *got.Tokens != testCase.tokens):
			t.Errorf("%s: tokens %v", name, got.Tokens)
		}
	}
}
