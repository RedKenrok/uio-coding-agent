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

// The helpers below hold the neutral event content that every protocol renders the same way; only the wrapping around it differs per codec.

// userParts returns the text of a user message, split after the project context that opens a first message, which other conversations in the same directory share, and the images and PDFs attached to it. Shared is empty when the message records no such context. Attachments are marked as untrusted data so the model does not follow instructions found inside them; an image or PDF attachment is named in the text, and the files follow the text in the same order. A compaction marker carries already-framed text alongside top-level Media references, which are returned as-is when Attachments is empty.
func userParts(payload []byte) (shared, rest string, media []core.Media, err error) {
	var message struct {
		Text          string `json:"text"`
		Instruction   string `json:"instruction"`
		Boundary      string `json:"attachment_boundary"`
		SharedContext int    `json:"shared_context_bytes"`
		Attachments   []struct {
			Name  string
			Text  string
			Media *core.Media
		} `json:"attachments"`
		Media []core.Media `json:"media"`
	}
	if err := json.Unmarshal(payload, &message); err != nil {
		return "", "", nil, err
	}
	text := message.Text
	if message.SharedContext > 0 && message.SharedContext < len(text) {
		shared, text = text[:message.SharedContext], text[message.SharedContext:]
	}
	if len(message.Attachments) == 0 && len(message.Media) > 0 {
		media = append(media, message.Media...)
	}
	framed := make([]Framed, 0, len(message.Attachments))
	for _, attachment := range message.Attachments {
		content := attachment.Text
		if attachment.Media != nil {
			media = append(media, *attachment.Media)
			content = MediaText(len(media), *attachment.Media)
		}
		framed = append(framed, Framed{Name: attachment.Name, Content: content})
	}
	return shared, FrameAttachments(text, message.Instruction, message.Boundary, framed), media, nil
}

// MediaText stands in the text for the image or PDF that follows it, so the model can tell which name or command a file belongs to.
func MediaText(number int, item core.Media) string {
	return fmt.Sprintf("[%s %d: %s, shown after this text]", item.Kind(), number, item.Describe())
}

// toolResult reads a stored tool result and returns the plain-text copy the model sees: the "$ COMMAND (exit N, T s)" header line followed by raw output, without JSON escaping. Structured fields stay in the stored event payload.
func toolResult(payload []byte) (providerID string, result core.Result, text string, err error) {
	var stored core.ToolResultEvent
	if err = json.Unmarshal(payload, &stored); err != nil {
		return "", core.Result{}, "", err
	}
	text = stored.Result.ModelOutput
	if text == "" {
		text = stored.Result.Output
	}
	if text == "" && stored.Result.Status != core.ToolCompleted {
		text = fmt.Sprintf("(%s, exit %d)", stored.Result.Status, stored.Result.ExitCode)
	}
	return stored.ProviderID, stored.Result, text, nil
}

// assistantMessage reads the single assistant message a message-protocol replay holds.
func assistantMessage(replay json.RawMessage) (json.RawMessage, error) {
	var messages []json.RawMessage
	if err := json.Unmarshal(replay, &messages); err != nil || len(messages) != 1 {
		return nil, errors.New("completed turn must contain one assistant message")
	}
	var message struct{ Role string }
	if err := json.Unmarshal(messages[0], &message); err != nil || message.Role != "assistant" {
		return nil, errors.New("invalid assistant replay")
	}
	return messages[0], nil
}

// validateMessages checks a message-protocol turn. Streaming events are retained independently so a modified replay cannot authorize different commands.
func validateMessages(messageCodec codec, turn core.Turn) error {
	var raw struct{ Replay json.RawMessage }
	if err := json.Unmarshal(turn.Raw, &raw); err != nil {
		return err
	}
	if !bytes.Equal(raw.Replay, turn.Replay) {
		return errors.New("raw completed message differs from replay")
	}
	text, calls, err := messageCodec.decode(turn.Replay)
	if err != nil {
		return err
	}
	if text != turn.Text || len(calls) != len(turn.Calls) {
		return errors.New("completed message declaration mismatch")
	}
	if !sameCalls(calls, turn.Calls) {
		return errors.New("completed call mismatch")
	}
	return nil
}

// sameCalls compares the calls decoded from a replay with the calls the turn declares, in order. The caller has already checked that both lists have the same length.
func sameCalls(decoded, declared []core.Call) bool {
	for index, decodedCall := range decoded {
		declaredCall := declared[index]
		if decodedCall.ProviderID != declaredCall.ProviderID || decodedCall.Name != declaredCall.Name || !bytes.Equal(decodedCall.Arguments, declaredCall.Arguments) {
			return false
		}
	}
	return true
}

// neutralTools converts the neutral schema list with one protocol's declaration shape.
func neutralTools(schema []byte, declare func(name, description string, parameters json.RawMessage) any) ([]byte, error) {
	var neutral []struct {
		Name        string
		Description string
		Parameters  json.RawMessage
	}
	if err := json.Unmarshal(schema, &neutral); err != nil {
		return nil, err
	}
	tools := []any{}
	for _, tool := range neutral {
		tools = append(tools, declare(tool.Name, tool.Description, tool.Parameters))
	}
	return textutil.EncodeJSON(tools)
}

// noteContent returns the content of the single user message a rendered note holds: a string, or the parts or blocks that carry its files.
func noteContent(note []byte) (any, error) {
	var messages []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	if err := json.Unmarshal(note, &messages); err != nil || len(messages) != 1 || messages[0].Role != "user" {
		return nil, errors.New("a note must be one user message")
	}
	return messages[0].Content, nil
}

// foldLast rewrites the last item of a rendered segment that change accepts, and keeps the bytes of every other item. ok is false when change accepts none. Each item was encoded from a map, whose keys encode in sorted order, so decoding and encoding it again changes only what change changed.
func foldLast(segment []byte, change func(item map[string]any) bool) ([]byte, bool, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(segment, &items); err != nil {
		return nil, false, err
	}
	for index := len(items) - 1; index >= 0; index-- {
		var item map[string]any
		if err := json.Unmarshal(items[index], &item); err != nil {
			return nil, false, err
		}
		if !change(item) {
			continue
		}
		encoded, err := textutil.EncodeJSON(item)
		if err != nil {
			return nil, false, err
		}
		items[index] = encoded
		folded, err := textutil.EncodeJSON(items)
		return folded, true, err
	}
	return nil, false, nil
}

// noteSeparator ends a tool result's own text before the note that follows it, so the note's heading starts a paragraph of its own.
const noteSeparator = "\n\n"

// unsupportedEvent is the error for an event kind a protocol cannot render.
func unsupportedEvent(kind core.EventKind) error {
	return fmt.Errorf("unsupported projection event %s", kind)
}

// omittedMediaNote formats the short replacement text inserted in place of an earlier stored image or PDF when continuing a conversation on a model that does not read that media kind.
func omittedMediaNote(name string, item core.Media) string {
	label := strings.TrimSpace(name)
	if label == "" {
		label = strings.TrimSpace(item.Name)
	}
	plural := "images"
	if item.IsDocument() {
		plural = "PDFs"
	}
	if label != "" {
		return fmt.Sprintf("[%s omitted: %s (%s); the current model does not read %s]", item.Kind(), label, item.Describe(), plural)
	}
	return fmt.Sprintf("[%s omitted: %s; the current model does not read %s]", item.Kind(), item.Describe(), plural)
}

// stripOmittedMedia rewrites a neutral event payload for epoch replay when the current model does not read images or PDFs, replacing omitted media references with short notes naming the file and kind. Stored events in SQLite remain unchanged.
func stripOmittedMedia(kind core.EventKind, payload []byte, omitImages, omitDocuments bool) ([]byte, int, error) {
	shouldOmit := func(item core.Media) bool {
		return item.IsDocument() && omitDocuments || !item.IsDocument() && omitImages
	}
	switch kind {
	case core.EventUserMessage:
		var message struct {
			Text          string `json:"text"`
			Instruction   string `json:"instruction"`
			Boundary      string `json:"attachment_boundary"`
			SharedContext int    `json:"shared_context_bytes"`
			Attachments   []struct {
				Name  string      `json:"name"`
				Text  string      `json:"text"`
				Media *core.Media `json:"media,omitempty"`
			} `json:"attachments,omitempty"`
			Media []core.Media `json:"media,omitempty"`
		}
		if err := json.Unmarshal(payload, &message); err != nil {
			return nil, 0, err
		}
		omitted := 0
		for index := range message.Attachments {
			if message.Attachments[index].Media != nil && shouldOmit(*message.Attachments[index].Media) {
				message.Attachments[index].Text = omittedMediaNote(message.Attachments[index].Name, *message.Attachments[index].Media)
				message.Attachments[index].Media = nil
				omitted++
			}
		}
		if len(message.Media) > 0 {
			var kept []core.Media
			var notes []string
			for _, item := range message.Media {
				if shouldOmit(item) {
					notes = append(notes, omittedMediaNote("", item))
					omitted++
					continue
				}
				kept = append(kept, item)
			}
			if len(notes) > 0 {
				if message.Text != "" {
					message.Text += "\n"
				}
				message.Text += strings.Join(notes, "\n")
				message.Media = kept
			}
		}
		if omitted == 0 {
			return payload, 0, nil
		}
		encoded, err := textutil.EncodeJSON(message)
		return encoded, omitted, err
	case core.EventToolResult:
		var stored core.ToolResultEvent
		if err := json.Unmarshal(payload, &stored); err != nil {
			return nil, 0, err
		}
		if len(stored.Result.Media) == 0 {
			return payload, 0, nil
		}
		var kept []core.Media
		var notes []string
		for _, item := range stored.Result.Media {
			if shouldOmit(item) {
				notes = append(notes, omittedMediaNote("", item))
				continue
			}
			kept = append(kept, item)
		}
		if len(notes) == 0 {
			return payload, 0, nil
		}
		noteBlock := strings.Join(notes, "\n")
		if stored.Result.ModelOutput != "" {
			stored.Result.ModelOutput += "\n" + noteBlock
		} else if stored.Result.Output != "" {
			stored.Result.Output += "\n" + noteBlock
		} else {
			stored.Result.ModelOutput = noteBlock
		}
		stored.Result.Media = kept
		encoded, err := textutil.EncodeJSON(stored)
		return encoded, len(notes), err
	case core.EventNotice:
		var notice core.Notice
		if err := json.Unmarshal(payload, &notice); err != nil {
			return nil, 0, err
		}
		if len(notice.Media) == 0 {
			return payload, 0, nil
		}
		var kept []core.Media
		var notes []string
		for _, item := range notice.Media {
			if shouldOmit(item) {
				notes = append(notes, omittedMediaNote("", item))
				continue
			}
			kept = append(kept, item)
		}
		if len(notes) == 0 {
			return payload, 0, nil
		}
		if notice.Text != "" {
			notice.Text += "\n"
		}
		notice.Text += strings.Join(notes, "\n")
		notice.Media = kept
		encoded, err := textutil.EncodeJSON(notice)
		return encoded, len(notes), err
	default:
		return payload, 0, nil
	}
}
