package projection

import (
	"encoding/json"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// Reasoning is what a completed turn reveals about the model's reasoning: the readable text the provider returned, if any, and the reasoning token count it reported. Both are for display only, so a malformed or missing part leaves the field empty instead of failing the history that shows it.
type Reasoning struct {
	Text string
	// Tokens is nil when the provider did not report reasoning tokens separately.
	Tokens *int64
}

// Reasoning reads the reasoning text of a completed turn from its replay, and the token count from the usage the adapter reported.
func (renderer Renderer) Reasoning(turn core.Turn) Reasoning { return renderer.codec.reasoning(turn) }

// reasoning of an unsupported protocol reveals nothing.
func (unsupported) reasoning(core.Turn) Reasoning { return Reasoning{} }

// reasoning returns Responses reasoning as output items. Their summary is readable only when the request asked for one, and some endpoints also return the reasoning text itself.
func (responses) reasoning(turn core.Turn) Reasoning {
	var items []struct {
		Type    string
		Summary []struct{ Text string }
		Content []struct {
			Type string
			Text string
		}
	}
	var parts []string
	if json.Unmarshal(turn.Replay, &items) == nil {
		for _, item := range items {
			if item.Type != "reasoning" {
				continue
			}
			for _, summary := range item.Summary {
				parts = appendText(parts, summary.Text)
			}
			for _, content := range item.Content {
				if content.Type == "reasoning_text" {
					parts = appendText(parts, content.Text)
				}
			}
		}
	}
	return Reasoning{Text: strings.Join(parts, "\n\n"), Tokens: turn.Usage.Reasoning}
}

// reasoning reads the reasoning that chat endpoints return in the assistant message: OpenRouter as reasoning_details with text or summary entries, others as a plain reasoning or reasoning_content string. Only the fields a profile replays are stored.
func (chat) reasoning(turn core.Turn) Reasoning {
	var result Reasoning
	var messages []struct {
		Reasoning        string
		ReasoningContent string `json:"reasoning_content"`
		Details          []struct {
			Type    string
			Text    string
			Summary string
		} `json:"reasoning_details"`
	}
	var parts []string
	if json.Unmarshal(turn.Replay, &messages) == nil && len(messages) == 1 {
		message := messages[0]
		for _, detail := range message.Details {
			switch detail.Type {
			case "reasoning.text":
				parts = appendText(parts, detail.Text)
			case "reasoning.summary":
				parts = appendText(parts, detail.Summary)
			}
		}
		if len(parts) == 0 {
			parts = appendText(appendText(parts, message.Reasoning), message.ReasoningContent)
		}
	}
	result.Text = strings.Join(parts, "\n\n")
	result.Tokens = turn.Usage.Reasoning
	return result
}

// reasoning returns Anthropic thinking blocks with their text, or redacted blocks without any. It counts thinking as output without reporting it separately, so Tokens stays nil.
func (anthropic) reasoning(turn core.Turn) Reasoning {
	var messages []struct {
		Content []struct {
			Type     string
			Thinking string
		}
	}
	var parts []string
	if json.Unmarshal(turn.Replay, &messages) == nil && len(messages) == 1 {
		for _, block := range messages[0].Content {
			if block.Type == "thinking" {
				parts = appendText(parts, block.Thinking)
			}
		}
	}
	return Reasoning{Text: strings.Join(parts, "\n\n")}
}

// appendText adds trimmed text to the parts and skips blank text.
func appendText(parts []string, text string) []string {
	if text = strings.TrimSpace(text); text != "" {
		parts = append(parts, text)
	}
	return parts
}
