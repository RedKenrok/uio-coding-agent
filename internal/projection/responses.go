package projection

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// responses renders Responses input items: messages, function calls and function call outputs as separate items, with notices as developer messages.
type responses struct{}

// event renders one stored event as Responses input items.
func (responses) event(kind core.EventKind, payload []byte) (core.SegmentRole, []byte, error) {
	switch kind {
	case core.EventUserMessage:
		shared, rest, media, err := userParts(payload)
		if err != nil {
			return "", nil, err
		}
		rendered, err := responsesUser(shared+rest, media)
		return core.SegmentUser, rendered, err
	case core.EventAssistantTurn:
		var turn core.Turn
		if err := json.Unmarshal(payload, &turn); err != nil {
			return "", nil, err
		}
		// Resets omit old reasoning permanently, including when switching back to the original model.
		items := []any{}
		if turn.Text != "" {
			items = append(items, map[string]any{"role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": turn.Text}}})
		}
		for _, call := range turn.Calls {
			items = append(items, map[string]any{"type": "function_call", "call_id": call.ProviderID, "name": call.Name, "arguments": string(call.Arguments)})
		}
		rendered, err := textutil.EncodeJSON(items)
		return core.SegmentAssistant, rendered, err
	case core.EventToolResult:
		id, result, text, err := toolResult(payload)
		if err != nil {
			return "", nil, err
		}
		var output any = text
		if len(result.Media) > 0 {
			output = responsesParts(text, result.Media)
		}
		rendered, err := textutil.EncodeJSON([]any{map[string]any{"type": "function_call_output", "call_id": id, "output": output}})
		return core.SegmentToolResults, rendered, err
	}
	return "", nil, unsupportedEvent(kind)
}

// notice renders a user notice as a user message and a system notice as a developer message, the role Responses gives instructions inside the input.
func (responses) notice(role core.NoticeRole, text string, media []core.Media) ([]byte, error) {
	if role == core.NoticeSystem {
		return Message("developer", text)
	}
	return responsesUser(text, media)
}

// responsesUser renders a user message: string content as before images existed, so the stored bytes of text messages stay the same, and input parts when files follow the text.
func responsesUser(text string, media []core.Media) ([]byte, error) {
	if len(media) == 0 {
		return Message("user", text)
	}
	return textutil.EncodeJSON([]any{map[string]any{"role": "user", "content": responsesParts(text, media)}})
}

// responsesParts is an input_text part followed by one input_image or input_file part per file, the shape both a message and a function_call_output accept. The "high" detail level bounds an image to 2,500 patches on OpenAI models, where "auto" lets a large screenshot cost ten times as much. A document takes the provider's default detail, which reads its page images at high detail on current models.
func responsesParts(text string, media []core.Media) []any {
	parts := []any{map[string]string{"type": "input_text", "text": text}}
	for _, item := range media {
		if item.IsDocument() {
			parts = append(parts, map[string]any{"type": "input_file", "filename": item.Name, "file_data": item.Slot(core.MediaFormatDataURL)})
			continue
		}
		parts = append(parts, map[string]any{"type": "input_image", "image_url": item.Slot(core.MediaFormatDataURL), "detail": "high"})
	}
	return parts
}

// resultFiles reports that a function_call_output can carry images and PDFs.
func (responses) resultFiles() bool { return true }

// fold appends the note to the output of the last function_call_output in the segment: to its text when both are text, and as further input parts when either carries files.
func (responses) fold(results, note []byte) ([]byte, bool, error) {
	content, err := noteContent(note)
	if err != nil {
		return nil, false, err
	}
	return foldLast(results, func(item map[string]any) bool {
		if item["type"] != "function_call_output" {
			return false
		}
		output, outputText := item["output"].(string)
		text, noteText := content.(string)
		if outputText && noteText {
			item["output"] = output + noteSeparator + text
			return true
		}
		item["output"] = append(inputParts(item["output"]), inputParts(content)...)
		return true
	})
}

// inputParts returns content as a list of input parts, with plain text as one input_text part.
func inputParts(content any) []any {
	if text, ok := content.(string); ok {
		return []any{map[string]any{"type": "input_text", "text": text}}
	}
	parts, _ := content.([]any)
	return parts
}

// earlierResult renders a tool result as a developer message for an epoch without declared tools.
func (responses) earlierResult(text string) ([]byte, error) { return Message("developer", text) }

// checkpoint puts the output items of a compaction_trigger request in front of the message items, because the compaction guide replays that output first in the next input.
func (responses) checkpoint(message []byte, checkpoint json.RawMessage) ([]byte, error) {
	var items, messages []json.RawMessage
	if err := json.Unmarshal(checkpoint, &items); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(message, &messages); err != nil {
		return nil, err
	}
	return textutil.EncodeJSON(append(items, messages...))
}

// tools declares the neutral tools as strict function tools, inside a namespace for subscription endpoints.
func (responses) tools(schema []byte, subscription bool) ([]byte, error) {
	var tools []map[string]any
	if err := json.Unmarshal(schema, &tools); err != nil {
		return nil, err
	}
	for _, tool := range tools {
		tool["type"] = "function"
		tool["strict"] = true
	}
	if subscription {
		return textutil.EncodeJSON([]any{map[string]any{"type": "namespace", "name": "functions", "description": "Coding tools", "tools": tools}})
	}
	return textutil.EncodeJSON(tools)
}

// decode reads the text and tool calls from the output items a completed turn replays.
func (responses) decode(output json.RawMessage) (string, []core.Call, error) {
	var items []struct {
		Type      string
		Name      string
		Arguments string
		CallID    string `json:"call_id"`
		Content   []struct {
			Type    string
			Text    string
			Refusal string
		}
	}
	if err := json.Unmarshal(output, &items); err != nil {
		return "", nil, err
	}
	var text strings.Builder
	var calls []core.Call
	for _, item := range items {
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				if part.Type == "output_text" {
					text.WriteString(part.Text)
				}
				if part.Type == "refusal" {
					text.WriteString(part.Refusal)
				}
			}
		case "function_call":
			if !json.Valid([]byte(item.Arguments)) {
				return "", nil, errors.New("invalid function arguments")
			}
			// Subscription endpoints declare tools inside the "functions" namespace and may return the qualified name; the neutral call uses the bare tool name.
			calls = append(calls, core.Call{ProviderID: item.CallID, Name: strings.TrimPrefix(item.Name, "functions."), Arguments: json.RawMessage(item.Arguments)})
		// A compaction item is replayed without anything to read; only a checkpoint request returns one.
		case "reasoning", "compaction":
		default:
			return "", nil, fmt.Errorf("unsupported output item %q", item.Type)
		}
	}
	return text.String(), calls, nil
}

// validate checks that the completed response's raw output, its replay and the declared text and calls all agree, so a modified replay cannot authorize different commands.
func (responsesCodec responses) validate(turn core.Turn) error {
	var raw struct {
		Status string
		Output json.RawMessage
	}
	if err := json.Unmarshal(turn.Raw, &raw); err != nil {
		return err
	}
	if raw.Status != string(core.StatusCompleted) {
		return errors.New("response is not completed")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw.Output); err != nil {
		return err
	}
	if !bytes.Equal(compact.Bytes(), turn.Replay) {
		return errors.New("raw output differs from replay")
	}
	text, calls, err := responsesCodec.decode(turn.Replay)
	if err != nil {
		return err
	}
	if text != turn.Text || len(calls) != len(turn.Calls) {
		return errors.New("response declaration mismatch")
	}
	if !sameCalls(calls, turn.Calls) {
		return errors.New("response call mismatch")
	}
	return nil
}
