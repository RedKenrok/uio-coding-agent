// Package projection renders durable neutral events without consulting the filesystem.
//
// Each protocol's rendering and decoding lives in its own file behind a codec. Callers choose the protocol once with For and never branch on it themselves.
package projection

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// codec is one protocol's wire format for request items, tool declarations and replay.
type codec interface {
	event(kind core.EventKind, payload []byte) (core.SegmentRole, []byte, error)
	// notice renders the text and files of a notice in the given role.
	notice(role core.NoticeRole, text string, media []core.Media) ([]byte, error)
	// earlierResult renders a tool result as plain text for an epoch without declared tools.
	earlierResult(text string) ([]byte, error)
	tools(schema []byte, subscription bool) ([]byte, error)
	decode(replay json.RawMessage) (string, []core.Call, error)
	validate(turn core.Turn) error
	reasoning(turn core.Turn) Reasoning
	// checkpoint puts a provider's own compaction in front of the rendered user message that starts a compacted epoch.
	checkpoint(message []byte, checkpoint json.RawMessage) ([]byte, error)
	// resultFiles reports whether a tool result can carry images and PDFs. A late note with files can only be folded into a tool result that can.
	resultFiles() bool
	// fold appends the text and files of a rendered note to the last tool result of a rendered tool results segment. ok is false when the segment holds no tool result to fold into.
	fold(results, note []byte) (folded []byte, ok bool, err error)
}

// Renderer produces request bytes in one protocol's format. Code that stores replay segments asks For(protocol) once instead of choosing a format at every call site.
type Renderer struct {
	codec codec
	// previous is the role of the segment the next event follows in its epoch, which decides whether a note becomes a tool note.
	previous core.SegmentRole
	// undeclared is set while History renders an epoch without declared tools, where no tool call may appear.
	undeclared bool
	// omitImages and omitDocuments replace earlier stored images or PDFs with short text notes when rebuilding an epoch for a model that does not read them.
	omitImages    bool
	omitDocuments bool
}

// For returns the renderer of a protocol. An unknown protocol gets a renderer whose every method fails, so a misconfigured run reports the problem when it renders instead of producing bytes in the wrong format.
func For(protocol core.Protocol) Renderer {
	switch protocol {
	case core.ProtocolResponses:
		return Renderer{codec: responses{}}
	case core.ProtocolChat:
		return Renderer{codec: chat{}}
	case core.ProtocolAnthropic:
		return Renderer{codec: anthropic{}}
	case core.ProtocolGemini:
		return Renderer{codec: gemini{}}
	}
	return Renderer{codec: unsupported{protocol}}
}

// Following returns the renderer for an event that follows a segment of role previous in its epoch. Only a late_results or response_loop notice depends on it: right after tool results, or after another tool note, it becomes a tool note.
func (renderer Renderer) Following(previous core.SegmentRole) Renderer {
	renderer.previous = previous
	return renderer
}

// WithoutMedia returns a renderer that replaces earlier images or PDFs with short text notes during history replay when the model cannot read them.
func (renderer Renderer) WithoutMedia(omitImages, omitDocuments bool) Renderer {
	renderer.omitImages = omitImages
	renderer.omitDocuments = omitDocuments
	return renderer
}

// Event renders one stored event as the request item of the protocol, together with the role of the segment it belongs to. Notices are rendered here, from their stored text and role alone, so a new notice reason needs no codec change.
func (renderer Renderer) Event(kind core.EventKind, payload []byte) (core.SegmentRole, []byte, error) {
	if kind != core.EventNotice {
		return renderer.codec.event(kind, payload)
	}
	var notice core.Notice
	if err := json.Unmarshal(payload, &notice); err != nil {
		return "", nil, err
	}
	// Files travel only in user messages, because no protocol accepts them in a system or developer message.
	if notice.Role != core.NoticeUser && (notice.Role != core.NoticeSystem || len(notice.Media) > 0) {
		return "", nil, fmt.Errorf("unsupported notice role %q", notice.Role)
	}
	rendered, err := renderer.codec.notice(notice.Role, notice.Text, notice.Media)
	role := core.SegmentNotice
	late := notice.Reason == core.NoticeLateResults
	if (late || notice.Reason == core.NoticeResponseLoop) && notice.Role == core.NoticeUser {
		// The note keeps the bytes of a user message; the role only tells the adapters to fold it into the tool results it follows. Results of commands are untrusted data in both places, so folding changes no authority.
		if (renderer.previous == core.SegmentToolResults || renderer.previous == core.SegmentToolNote) && (len(notice.Media) == 0 || renderer.codec.resultFiles()) {
			return core.SegmentToolNote, rendered, err
		}
		// Without tool results to fold into, a notice that uio wrote itself stays a user message. But command output would arrive as the user's own words. A call that uio adds keeps it in a tool result, the place where command output belongs.
		if late && !renderer.undeclared {
			return renderer.lateCall(payload, notice)
		}
	}
	return role, rendered, err
}

// lateCall renders late results as an assistant turn with one bash call that uio adds, followed by that call's result. The call's ID comes from the stored payload, so replay gives the same bytes, and two notices never share an ID.
func (renderer Renderer) lateCall(payload []byte, notice core.Notice) (core.SegmentRole, []byte, error) {
	digest := sha256.Sum256(payload)
	id := "uio_late_" + hex.EncodeToString(digest[:6])
	turn, err := textutil.EncodeJSON(core.Turn{Calls: []core.Call{{ProviderID: id, Name: "bash", Arguments: json.RawMessage(`{"commands":[],"timeout_seconds":null}`)}}})
	if err != nil {
		return "", nil, err
	}
	_, call, err := renderer.codec.event(core.EventAssistantTurn, turn)
	if err != nil {
		return "", nil, err
	}
	result, err := textutil.EncodeJSON(core.ToolResultEvent{ProviderID: id, Result: core.Result{Status: core.ToolCompleted, ModelOutput: notice.Text, Media: notice.Media}})
	if err != nil {
		return "", nil, err
	}
	_, output, err := renderer.codec.event(core.EventToolResult, result)
	if err != nil {
		return "", nil, err
	}
	var items, results []json.RawMessage
	if err := json.Unmarshal(call, &items); err != nil {
		return "", nil, err
	}
	if err := json.Unmarshal(output, &results); err != nil {
		return "", nil, err
	}
	combined, err := textutil.EncodeJSON(append(items, results...))
	return core.SegmentToolResults, combined, err
}

// FoldNotes returns the segments of a request with each tool note folded into the tool results segment right before it, so the note's text ends the last tool result instead of following it as a user message. A tool note without tool results before it stays the user message it is. The stored segments are never changed: a folded segment is a new value, and a list without tool notes is returned as it is.
func (renderer Renderer) FoldNotes(segments []core.Segment) ([]core.Segment, error) {
	if !slices.ContainsFunc(segments, func(segment core.Segment) bool { return segment.Role == core.SegmentToolNote }) {
		return segments, nil
	}
	folded := make([]core.Segment, 0, len(segments))
	for _, segment := range segments {
		last := len(folded) - 1
		if segment.Role != core.SegmentToolNote || last < 0 || folded[last].Role != core.SegmentToolResults {
			folded = append(folded, segment)
			continue
		}
		combined, ok, err := renderer.codec.fold(folded[last].JSON, segment.JSON)
		if err != nil {
			return nil, err
		}
		if !ok {
			folded = append(folded, segment)
			continue
		}
		folded[last].JSON = combined
	}
	return folded, nil
}

// History renders an event for a rebuilt epoch. Without declared tools, for a model profile that does not support them, earlier calls and results become readable text, because such an endpoint rejects tool blocks.
func (renderer Renderer) History(kind core.EventKind, payload []byte, declared bool) (core.SegmentRole, []byte, error) {
	role, encoded, _, err := renderer.HistoryWithMedia(kind, payload, declared)
	return role, encoded, err
}

// HistoryWithMedia renders an event for a rebuilt epoch, replacing omitted earlier images or PDFs with short text notes and returning how many media items were omitted.
func (renderer Renderer) HistoryWithMedia(kind core.EventKind, payload []byte, declared bool) (core.SegmentRole, []byte, int, error) {
	omittedCount := 0
	if renderer.omitImages || renderer.omitDocuments {
		var err error
		payload, omittedCount, err = stripOmittedMedia(kind, payload, renderer.omitImages, renderer.omitDocuments)
		if err != nil {
			return "", nil, 0, err
		}
	}
	if !declared {
		// Earlier results become plain text without declared tools, so there is no tool result to fold a note into, and no call may be added.
		renderer.previous = ""
		renderer.undeclared = true
	}
	if declared || kind != core.EventAssistantTurn && kind != core.EventToolResult {
		role, encoded, err := renderer.Event(kind, payload)
		return role, encoded, omittedCount, err
	}
	if kind == core.EventAssistantTurn {
		var turn core.Turn
		if err := json.Unmarshal(payload, &turn); err != nil {
			return "", nil, 0, err
		}
		for _, call := range turn.Calls {
			turn.Text += "\nEarlier tool call " + call.Name + ": " + string(call.Arguments)
		}
		turn.Calls = nil
		encoded, err := textutil.EncodeJSON(turn)
		if err != nil {
			return "", nil, 0, err
		}
		role, rendered, err := renderer.Event(kind, encoded)
		return role, rendered, omittedCount, err
	}
	var stored struct{ Result core.Result }
	if err := json.Unmarshal(payload, &stored); err != nil {
		return "", nil, 0, err
	}
	text := stored.Result.ModelOutput
	if text == "" {
		text = stored.Result.Output
	}
	rendered, err := renderer.codec.earlierResult("Earlier tool result (" + string(stored.Result.Status) + "):\n" + text)
	return core.SegmentToolResults, rendered, omittedCount, err
}

// Checkpoint puts the provider's own compaction, as a checkpoint request returned it, in front of message, the rendered user message that starts a compacted epoch. Both providers require it to come first and byte for byte as returned.
func (renderer Renderer) Checkpoint(message []byte, checkpoint json.RawMessage) ([]byte, error) {
	return renderer.codec.checkpoint(message, checkpoint)
}

// Tools converts the neutral tool schema. Subscription endpoints expect the Responses tools inside a namespace; the message protocols ignore the flag.
func (renderer Renderer) Tools(schema []byte, subscription bool) ([]byte, error) {
	return renderer.codec.tools(schema, subscription)
}

// Decode reads the text and tool calls that a completed turn's replay bytes declare.
func (renderer Renderer) Decode(replay json.RawMessage) (string, []core.Call, error) {
	return renderer.codec.decode(replay)
}

// Validate checks that a completed turn's replay bytes declare exactly its text and calls.
func (renderer Renderer) Validate(turn core.Turn) error { return renderer.codec.validate(turn) }

// Request renders a standalone request: system instructions and one user message. It serves requests outside a conversation's history, such as summary generation.
func (renderer Renderer) Request(system, user string) ([]core.Segment, error) {
	instructions, err := textutil.EncodeJSON(system)
	if err != nil {
		return nil, err
	}
	payload, err := textutil.EncodeJSON(map[string]string{"text": user})
	if err != nil {
		return nil, err
	}
	role, message, err := renderer.Event(core.EventUserMessage, payload)
	if err != nil {
		return nil, err
	}
	return []core.Segment{{Role: core.SegmentSystem, JSON: instructions}, {Role: role, JSON: message}}, nil
}

// Message renders one plain text message in the shape the Responses and Chat protocols share.
func Message(role, text string) ([]byte, error) {
	return textutil.EncodeJSON([]any{map[string]any{"role": role, "content": text}})
}

// unsupported is the codec of a protocol this build does not know; every method returns the same error.
type unsupported struct{ protocol core.Protocol }

// err reports which protocol is unsupported.
func (unsupportedCodec unsupported) err() error {
	return fmt.Errorf("unsupported renderer %s", unsupportedCodec.protocol)
}

// event refuses to render an event, because no renderer exists for the protocol.
func (unsupportedCodec unsupported) event(core.EventKind, []byte) (core.SegmentRole, []byte, error) {
	return "", nil, unsupportedCodec.err()
}

// notice refuses to render a notice, because no renderer exists for the protocol.
func (unsupportedCodec unsupported) notice(core.NoticeRole, string, []core.Media) ([]byte, error) {
	return nil, unsupportedCodec.err()
}

// earlierResult refuses to render an earlier result, because no renderer exists for the protocol.
func (unsupportedCodec unsupported) earlierResult(string) ([]byte, error) {
	return nil, unsupportedCodec.err()
}

// tools refuses to render tool definitions, because no renderer exists for the protocol.
func (unsupportedCodec unsupported) tools([]byte, bool) ([]byte, error) {
	return nil, unsupportedCodec.err()
}

// checkpoint refuses a compaction, because no renderer exists for the protocol.
func (unsupportedCodec unsupported) checkpoint([]byte, json.RawMessage) ([]byte, error) {
	return nil, unsupportedCodec.err()
}

// resultFiles reports no files, because no renderer exists for the protocol.
func (unsupportedCodec unsupported) resultFiles() bool { return false }

// fold refuses to fold a note, because no renderer exists for the protocol.
func (unsupportedCodec unsupported) fold([]byte, []byte) ([]byte, bool, error) {
	return nil, false, unsupportedCodec.err()
}

// validate rejects every turn, because a response of an unknown protocol cannot be replayed.
func (unsupportedCodec unsupported) validate(core.Turn) error { return unsupportedCodec.err() }

// decode refuses to read a response, because no renderer exists for the protocol.
func (unsupportedCodec unsupported) decode(json.RawMessage) (string, []core.Call, error) {
	return "", nil, unsupportedCodec.err()
}
