package projection

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// chat renders Chat Completions messages: string content, function tool calls on the assistant message and one tool message per result.
type chat struct{}

// event renders one stored event as Chat Completions messages.
func (chat) event(kind core.EventKind, payload []byte) (core.SegmentRole, []byte, error) {
	switch kind {
	case core.EventUserMessage:
		shared, rest, media, err := userParts(payload)
		if err != nil {
			return "", nil, err
		}
		rendered, err := chatUser(shared+rest, media)
		return core.SegmentUser, rendered, err
	case core.EventAssistantTurn:
		var turn core.Turn
		if err := json.Unmarshal(payload, &turn); err != nil {
			return "", nil, err
		}
		message := map[string]any{"role": "assistant", "content": turn.Text}
		if len(turn.Calls) > 0 {
			calls := []any{}
			for _, call := range turn.Calls {
				calls = append(calls, map[string]any{"id": call.ProviderID, "type": "function", "function": map[string]string{"name": call.Name, "arguments": string(call.Arguments)}})
			}
			message["tool_calls"] = calls
		}
		rendered, err := textutil.EncodeJSON([]any{message})
		return core.SegmentAssistant, rendered, err
	case core.EventToolResult:
		id, result, text, err := toolResult(payload)
		if err != nil {
			return "", nil, err
		}
		messages := []any{map[string]any{"role": "tool", "tool_call_id": id, "content": text}}
		// A tool message carries text only, so the images and PDFs a call's commands printed follow in a user message. The adapter moves such messages after the last tool message of the turn, because the protocol requires the tool messages to follow the assistant's calls without a break.
		if len(result.Media) > 0 {
			messages = append(messages, map[string]any{"role": "user", "content": chatParts("Files printed by the commands of call "+id+":", result.Media)})
		}
		rendered, err := textutil.EncodeJSON(messages)
		return core.SegmentToolResults, rendered, err
	}
	return "", nil, unsupportedEvent(kind)
}

// notice renders a user notice as a user message and a system notice as a system message.
func (chat) notice(role core.NoticeRole, text string, media []core.Media) ([]byte, error) {
	if role == core.NoticeSystem {
		return Message("system", text)
	}
	return chatUser(text, media)
}

// chatUser renders a user message: string content as before images existed, so the stored bytes of text messages stay the same, and content parts when files follow the text.
func chatUser(text string, media []core.Media) ([]byte, error) {
	if len(media) == 0 {
		return Message("user", text)
	}
	return textutil.EncodeJSON([]any{map[string]any{"role": "user", "content": chatParts(text, media)}})
}

// chatParts is a text part followed by one image_url or file part per file. The "high" detail level bounds an image to 2,500 patches on OpenAI models, where "auto" lets a large screenshot cost ten times as much. File parts take no detail level.
func chatParts(text string, media []core.Media) []any {
	parts := []any{map[string]string{"type": "text", "text": text}}
	for _, item := range media {
		if item.IsDocument() {
			parts = append(parts, map[string]any{"type": "file", "file": map[string]any{"filename": item.Name, "file_data": item.Slot(core.MediaFormatDataURL)}})
			continue
		}
		parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": item.Slot(core.MediaFormatDataURL), "detail": "high"}})
	}
	return parts
}

// resultFiles reports that a tool message holds text only, so a note with files stays a user message.
func (chat) resultFiles() bool { return false }

// fold appends the note's text to the content of the last tool message in the segment.
func (chat) fold(results, note []byte) ([]byte, bool, error) {
	content, err := noteContent(note)
	if err != nil {
		return nil, false, err
	}
	text, ok := content.(string)
	if !ok {
		return nil, false, nil
	}
	return foldLast(results, func(item map[string]any) bool {
		output, isText := item["content"].(string)
		if item["role"] != "tool" || !isText {
			return false
		}
		item["content"] = output + noteSeparator + text
		return true
	})
}

// earlierResult renders a tool result as a plain user message for an epoch without declared tools.
func (chat) earlierResult(text string) ([]byte, error) { return Message("user", text) }

// checkpoint refuses a compaction: no Chat Completions endpoint documents one, so no checkpoint request is ever sent on this protocol.
func (chat) checkpoint([]byte, json.RawMessage) ([]byte, error) {
	return nil, errors.New("chat completions has no compaction checkpoint")
}

// tools declares the neutral tools as strict function tools.
func (chat) tools(schema []byte, _ bool) ([]byte, error) {
	return neutralTools(schema, func(name, description string, parameters json.RawMessage) any {
		return map[string]any{"type": "function", "function": map[string]any{"name": name, "description": description, "parameters": parameters, "strict": true}}
	})
}

// decode reads the text and tool calls of the assistant message a completed turn replays.
func (chat) decode(replay json.RawMessage) (string, []core.Call, error) {
	assistant, err := assistantMessage(replay)
	if err != nil {
		return "", nil, err
	}
	var message struct {
		Content   json.RawMessage
		ToolCalls []struct {
			ID       string
			Type     string
			Function struct {
				Name      string
				Arguments string
			}
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(assistant, &message); err != nil {
		return "", nil, errors.New("invalid assistant replay")
	}
	var text strings.Builder
	// Content is null when the assistant only called tools.
	if string(message.Content) != "null" && len(message.Content) > 0 {
		var value string
		if err := json.Unmarshal(message.Content, &value); err != nil {
			return "", nil, errors.New("unsupported chat content")
		}
		text.WriteString(value)
	}
	calls := []core.Call{}
	for _, toolCall := range message.ToolCalls {
		if toolCall.Type != "function" || !json.Valid([]byte(toolCall.Function.Arguments)) {
			return "", nil, errors.New("invalid chat call")
		}
		calls = append(calls, core.Call{ProviderID: toolCall.ID, Name: toolCall.Function.Name, Arguments: json.RawMessage(toolCall.Function.Arguments)})
	}
	return text.String(), calls, nil
}

// validate checks that the turn's replay declares exactly its text and calls.
func (chatCodec chat) validate(turn core.Turn) error { return validateMessages(chatCodec, turn) }
