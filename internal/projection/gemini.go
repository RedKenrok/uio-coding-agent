package projection

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// geminiSkipThoughtSignature is the sentinel Google accepts on historical function calls that originated on another model or provider without a native Gemini thought signature.
const geminiSkipThoughtSignature = "skip_thought_signature_validator"

// gemini renders Google's native generateContent wire format: contents entries with user and model roles, inlineData media parts, functionCall and functionResponse parts, and thoughtSignature preservation.
type gemini struct{}

// message renders one content entry holding a single text part.
func (gemini) message(role, text string) ([]byte, error) {
	return textutil.EncodeJSON([]any{map[string]any{"role": role, "parts": []any{map[string]string{"text": text}}}})
}

// event renders one stored event as native Gemini contents items.
func (geminiCodec gemini) event(kind core.EventKind, payload []byte) (core.SegmentRole, []byte, error) {
	switch kind {
	case core.EventUserMessage:
		shared, rest, media, err := userParts(payload)
		if err != nil {
			return "", nil, err
		}
		if shared == "" && len(media) == 0 {
			rendered, err := geminiCodec.message("user", rest)
			return core.SegmentUser, rendered, err
		}
		parts := []any{}
		if shared != "" {
			parts = append(parts, map[string]string{"text": shared})
		}
		rendered, err := textutil.EncodeJSON([]any{map[string]any{"role": "user", "parts": append(parts, geminiParts(rest, media)...)}})
		return core.SegmentUser, rendered, err
	case core.EventAssistantTurn:
		var turn core.Turn
		if err := json.Unmarshal(payload, &turn); err != nil {
			return "", nil, err
		}
		parts := []any{}
		if turn.Text != "" {
			parts = append(parts, map[string]string{"text": turn.Text})
		}
		for index, call := range turn.Calls {
			part := map[string]any{
				"functionCall": map[string]any{
					"args": call.Arguments,
					"id":   call.ProviderID,
					"name": call.Name,
				},
			}
			// Gemini 3 and 4 require a thoughtSignature on the first functionCall of a model turn; replayed turns from another model carry Google's skip sentinel so validation accepts them.
			if index == 0 {
				part["thoughtSignature"] = geminiSkipThoughtSignature
			}
			parts = append(parts, part)
		}
		if len(parts) == 0 {
			parts = append(parts, map[string]string{"text": "Earlier response contained no transferable text."})
		}
		rendered, err := textutil.EncodeJSON([]any{map[string]any{"role": "model", "parts": parts}})
		return core.SegmentAssistant, rendered, err
	case core.EventToolResult:
		id, result, text, err := toolResult(payload)
		if err != nil {
			return "", nil, err
		}
		functionResponse := map[string]any{
			"id":       id,
			"name":     "bash",
			"response": map[string]any{"output": text},
		}
		if len(result.Media) > 0 {
			functionResponse["parts"] = geminiMediaParts(result.Media)
		}
		rendered, err := textutil.EncodeJSON([]any{map[string]any{"role": "user", "parts": []any{map[string]any{"functionResponse": functionResponse}}}})
		return core.SegmentToolResults, rendered, err
	}
	return "", nil, unsupportedEvent(kind)
}

// notice renders every notice as a user content entry, because Gemini carries system instructions in top-level systemInstruction and allows only user and model roles inside contents.
func (gemini) notice(_ core.NoticeRole, text string, media []core.Media) ([]byte, error) {
	return textutil.EncodeJSON([]any{map[string]any{"role": "user", "parts": geminiParts(text, media)}})
}

// geminiParts returns a text part followed by one inlineData part per image or PDF.
func geminiParts(text string, media []core.Media) []any {
	parts := []any{map[string]string{"text": text}}
	return append(parts, geminiMediaParts(media)...)
}

// geminiMediaParts encodes images and PDFs as Gemini inlineData parts referencing stored media slots.
func geminiMediaParts(media []core.Media) []any {
	parts := make([]any, 0, len(media))
	for _, item := range media {
		parts = append(parts, map[string]any{
			"inlineData": map[string]any{
				"data":     item.Slot(core.MediaFormatBase64),
				"mimeType": item.MediaType,
			},
		})
	}
	return parts
}

// resultFiles reports that Gemini functionResponse parts accept multimodal inlineData attachments directly.
func (gemini) resultFiles() bool { return true }

// fold appends a late-results note's text and media parts into the last functionResponse of the preceding tool results segment.
func (gemini) fold(results, note []byte) ([]byte, bool, error) {
	var messages []struct {
		Role  string `json:"role"`
		Parts []any  `json:"parts"`
	}
	if err := json.Unmarshal(note, &messages); err != nil || len(messages) != 1 || messages[0].Role != "user" {
		return nil, false, errors.New("a note must be one user message")
	}
	var extraTexts []string
	var extraMedia []any
	for _, rawPart := range messages[0].Parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		if text, ok := part["text"].(string); ok {
			extraTexts = append(extraTexts, text)
		} else if _, hasInline := part["inlineData"]; hasInline {
			extraMedia = append(extraMedia, part)
		}
	}
	return foldLast(results, func(message map[string]any) bool {
		parts, _ := message["parts"].([]any)
		for index := len(parts) - 1; index >= 0; index-- {
			part, _ := parts[index].(map[string]any)
			functionResponse, ok := part["functionResponse"].(map[string]any)
			if !ok {
				continue
			}
			responseMap, _ := functionResponse["response"].(map[string]any)
			if responseMap == nil {
				responseMap = map[string]any{}
				functionResponse["response"] = responseMap
			}
			existing, _ := responseMap["output"].(string)
			if len(extraTexts) > 0 {
				if existing != "" {
					existing += noteSeparator
				}
				responseMap["output"] = existing + strings.Join(extraTexts, "\n")
			}
			if len(extraMedia) > 0 {
				currentMedia, _ := functionResponse["parts"].([]any)
				functionResponse["parts"] = append(currentMedia, extraMedia...)
			}
			return true
		}
		return false
	})
}

// earlierResult renders a tool result as a plain user content entry for an epoch without declared tools.
func (geminiCodec gemini) earlierResult(text string) ([]byte, error) {
	return geminiCodec.message("user", text)
}

// checkpoint reports that native Gemini does not support provider-side compaction checkpoints.
func (gemini) checkpoint([]byte, json.RawMessage) ([]byte, error) {
	return nil, errors.New("gemini does not support native compaction")
}

// tools converts the neutral tool schema into Gemini's functionDeclarations wrapper using parametersJsonSchema.
func (gemini) tools(schema []byte, _ bool) ([]byte, error) {
	var neutral []struct {
		Name        string
		Description string
		Parameters  json.RawMessage
	}
	if err := json.Unmarshal(schema, &neutral); err != nil {
		return nil, err
	}
	declarations := make([]any, 0, len(neutral))
	for _, tool := range neutral {
		declarations = append(declarations, map[string]any{
			"description":          tool.Description,
			"name":                 tool.Name,
			"parametersJsonSchema": tool.Parameters,
		})
	}
	return textutil.EncodeJSON([]any{map[string]any{"functionDeclarations": declarations}})
}

// decode reads the visible answer text and tool calls of the model content entry a completed Gemini turn replays.
func (gemini) decode(replay json.RawMessage) (string, []core.Call, error) {
	var messages []struct {
		Role  string `json:"role"`
		Parts []struct {
			Text         string `json:"text"`
			Thought      bool   `json:"thought"`
			FunctionCall *struct {
				ID   string          `json:"id"`
				Name string          `json:"name"`
				Args json.RawMessage `json:"args"`
			} `json:"functionCall"`
		} `json:"parts"`
	}
	if err := json.Unmarshal(replay, &messages); err != nil || len(messages) != 1 || messages[0].Role != "model" {
		return "", nil, errors.New("completed Gemini turn must contain one model content entry")
	}
	var text strings.Builder
	calls := []core.Call{}
	for _, part := range messages[0].Parts {
		if part.FunctionCall != nil {
			call := part.FunctionCall
			if call.Name == "" || call.ID == "" {
				return "", nil, errors.New("gemini functionCall missing id or name")
			}
			if !json.Valid(call.Args) || len(call.Args) == 0 || call.Args[0] != '{' {
				return "", nil, errors.New("invalid Gemini functionCall args")
			}
			calls = append(calls, core.Call{ProviderID: call.ID, Name: call.Name, Arguments: call.Args})
			continue
		}
		if !part.Thought && part.Text != "" {
			text.WriteString(part.Text)
		}
	}
	return text.String(), calls, nil
}

// validate checks that the turn's replay declares exactly its text and calls.
func (geminiCodec gemini) validate(turn core.Turn) error {
	return validateMessages(geminiCodec, turn)
}

// reasoning extracts thought parts returned when includeThoughts is enabled, along with reported thinking tokens.
func (gemini) reasoning(turn core.Turn) Reasoning {
	var messages []struct {
		Parts []struct {
			Text    string `json:"text"`
			Thought bool   `json:"thought"`
		} `json:"parts"`
	}
	var parts []string
	if json.Unmarshal(turn.Replay, &messages) == nil && len(messages) == 1 {
		for _, part := range messages[0].Parts {
			if part.Thought {
				parts = appendText(parts, part.Text)
			}
		}
	}
	return Reasoning{Text: strings.Join(parts, "\n\n"), Tokens: turn.Usage.Reasoning}
}
