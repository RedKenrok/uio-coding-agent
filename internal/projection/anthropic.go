package projection

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// anthropic renders Messages content blocks. The protocol has no system or tool roles inside the message list, so notices and tool results travel as user messages.
type anthropic struct{}

// message renders one message holding a single text block.
func (anthropic) message(role, text string) ([]byte, error) {
	return textutil.EncodeJSON([]any{map[string]any{"role": role, "content": []any{map[string]string{"type": "text", "text": text}}}})
}

// event renders one stored event as Messages API messages.
func (anthropicCodec anthropic) event(kind core.EventKind, payload []byte) (core.SegmentRole, []byte, error) {
	switch kind {
	case core.EventUserMessage:
		shared, rest, media, err := userParts(payload)
		if err != nil {
			return "", nil, err
		}
		if shared == "" && len(media) == 0 {
			rendered, err := anthropicCodec.message("user", rest)
			return core.SegmentUser, rendered, err
		}
		blocks := []any{}
		// Anthropic reads a cached prefix only where an earlier request placed a cache breakpoint, and a breakpoint marks the end of a content block. Giving the shared project context a block of its own lets the adapter mark it, so the next conversation in the same directory can read it although its request differs.
		if shared != "" {
			blocks = append(blocks, map[string]string{"type": "text", "text": shared})
		}
		rendered, err := textutil.EncodeJSON([]any{map[string]any{"role": "user", "content": append(blocks, anthropicBlocks(rest, media)...)}})
		return core.SegmentUser, rendered, err
	case core.EventAssistantTurn:
		var turn core.Turn
		if err := json.Unmarshal(payload, &turn); err != nil {
			return "", nil, err
		}
		blocks := []any{}
		if turn.Text != "" {
			blocks = append(blocks, map[string]string{"type": "text", "text": turn.Text})
		}
		for _, call := range turn.Calls {
			blocks = append(blocks, map[string]any{"type": "tool_use", "id": call.ProviderID, "name": call.Name, "input": call.Arguments})
		}
		// The endpoint rejects an assistant message without content blocks.
		if len(blocks) == 0 {
			blocks = append(blocks, map[string]string{"type": "text", "text": "Earlier response contained no transferable text."})
		}
		rendered, err := textutil.EncodeJSON([]any{map[string]any{"role": "assistant", "content": blocks}})
		return core.SegmentAssistant, rendered, err
	case core.EventToolResult:
		id, result, text, err := toolResult(payload)
		if err != nil {
			return "", nil, err
		}
		failed := result.ExitCode != 0 || result.Status != core.ToolCompleted && result.Status != core.ToolExited
		var content any = text
		if len(result.Media) > 0 {
			content = anthropicBlocks(text, result.Media)
		}
		rendered, err := textutil.EncodeJSON([]any{map[string]any{"role": "user", "content": []any{map[string]any{"type": string(core.EventToolResult), "tool_use_id": id, "content": content, "is_error": failed}}}})
		return core.SegmentToolResults, rendered, err
	}
	return "", nil, unsupportedEvent(kind)
}

// notice renders every notice as a user message, because the message list has no system role.
func (anthropic) notice(_ core.NoticeRole, text string, media []core.Media) ([]byte, error) {
	return textutil.EncodeJSON([]any{map[string]any{"role": "user", "content": anthropicBlocks(text, media)}})
}

// anthropicBlocks is a text block followed by one base64 image or document block per file, the content a user message and a tool_result both accept.
func anthropicBlocks(text string, media []core.Media) []any {
	blocks := []any{map[string]string{"type": "text", "text": text}}
	for _, item := range media {
		kind := "image"
		if item.IsDocument() {
			kind = "document"
		}
		blocks = append(blocks, map[string]any{"type": kind, "source": map[string]any{"type": "base64", "media_type": item.MediaType, "data": item.Slot(core.MediaFormatBase64)}})
	}
	return blocks
}

// resultFiles reports that a tool_result can carry images and PDFs.
func (anthropic) resultFiles() bool { return true }

// fold appends the note's blocks to the content of the last tool_result block in the segment, turning text content into a text block first.
func (anthropic) fold(results, note []byte) ([]byte, bool, error) {
	content, err := noteContent(note)
	if err != nil {
		return nil, false, err
	}
	blocks, ok := content.([]any)
	if !ok {
		return nil, false, nil
	}
	return foldLast(results, func(message map[string]any) bool {
		parts, _ := message["content"].([]any)
		for index := len(parts) - 1; index >= 0; index-- {
			block, _ := parts[index].(map[string]any)
			if block["type"] != string(core.EventToolResult) {
				continue
			}
			existing, isText := block["content"].(string)
			current, _ := block["content"].([]any)
			if isText {
				current = []any{map[string]any{"type": "text", "text": existing}}
			}
			block["content"] = append(current, blocks...)
			return true
		}
		return false
	})
}

// earlierResult renders a tool result as a plain user message for an epoch without declared tools.
func (anthropicCodec anthropic) earlierResult(text string) ([]byte, error) {
	return anthropicCodec.message("user", text)
}

// checkpoint makes the compaction block the first content block of the user message, one of the two places compaction on demand accepts it. The block stays in the user message rather than in an assistant message of its own, so the conversation still opens with a user turn, as uio's other epochs do.
func (anthropic) checkpoint(message []byte, checkpoint json.RawMessage) ([]byte, error) {
	var messages []struct {
		Role    string            `json:"role"`
		Content []json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(message, &messages); err != nil || len(messages) != 1 {
		return nil, errors.New("a checkpoint needs one rendered user message")
	}
	messages[0].Content = append([]json.RawMessage{checkpoint}, messages[0].Content...)
	return textutil.EncodeJSON(messages)
}

// tools declares the neutral tools with the input_schema shape of the Messages API.
func (anthropic) tools(schema []byte, _ bool) ([]byte, error) {
	return neutralTools(schema, func(name, description string, parameters json.RawMessage) any {
		return map[string]any{"name": name, "description": description, "input_schema": parameters}
	})
}

// decode reads the text and tool calls of the assistant message a completed turn replays.
func (anthropic) decode(replay json.RawMessage) (string, []core.Call, error) {
	assistant, err := assistantMessage(replay)
	if err != nil {
		return "", nil, err
	}
	var message struct {
		Content []struct {
			Type      string
			ID        string
			Name      string
			Text      string
			Signature string
			Input     json.RawMessage
		}
	}
	if err := json.Unmarshal(assistant, &message); err != nil {
		return "", nil, err
	}
	var text strings.Builder
	calls := []core.Call{}
	for _, block := range message.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "tool_use":
			if !json.Valid(block.Input) || len(block.Input) == 0 || block.Input[0] != '{' {
				return "", nil, errors.New("invalid tool input")
			}
			calls = append(calls, core.Call{ProviderID: block.ID, Name: block.Name, Arguments: block.Input})
		case "thinking":
			// Replaying unsigned thinking would be rejected, so it cannot have come from the endpoint.
			if block.Signature == "" {
				return "", nil, errors.New("unsigned thinking")
			}
		case "redacted_thinking":
		default:
			return "", nil, fmt.Errorf("unsupported content block %s", block.Type)
		}
	}
	return text.String(), calls, nil
}

// validate checks that the turn's replay declares exactly its text and calls.
func (anthropicCodec anthropic) validate(turn core.Turn) error {
	return validateMessages(anthropicCodec, turn)
}
