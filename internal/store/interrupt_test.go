package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// protocolTurn builds a completed turn in the replay shape the protocol's adapter records. With reasoning, the turn carries the protocol's opaque reasoning (Chat reasoning_details, a Responses reasoning item or a signed Anthropic thinking block) holding the marker "opaque-reasoning", so a test can check that a later request still replays it. With a call ID, the turn ends in one Bash call.
func protocolTurn(t *testing.T, protocol core.Protocol, text string, reasoning bool, call string) core.Turn {
	t.Helper()
	arguments := map[string]any{"commands": []string{"pwd"}, "timeout_seconds": nil}
	encodedArguments, err := textutil.EncodeJSON(arguments)
	if err != nil {
		t.Fatal(err)
	}
	var replay any
	switch protocol {
	case core.ProtocolChat:
		message := map[string]any{"role": "assistant", "content": text}
		if reasoning {
			message["reasoning_details"] = []any{map[string]any{"type": "reasoning.encrypted", "data": "opaque-reasoning", "index": 0}}
		}
		if call != "" {
			message["tool_calls"] = []any{map[string]any{"id": call, "type": "function", "function": map[string]string{"name": "bash", "arguments": string(encodedArguments)}}}
		}
		replay = []any{message}
	case core.ProtocolResponses:
		var items []any
		if reasoning {
			items = append(items, map[string]any{"id": "rs_1", "type": "reasoning", "summary": []any{}, "encrypted_content": "opaque-reasoning"})
		}
		items = append(items, map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}})
		if call != "" {
			items = append(items, map[string]any{"id": "fc_1", "type": "function_call", "call_id": call, "name": "bash", "arguments": string(encodedArguments), "status": "completed"})
		}
		replay = items
	case core.ProtocolAnthropic:
		var blocks []any
		if reasoning {
			blocks = append(blocks, map[string]any{"type": "thinking", "thinking": "worked it out", "signature": "opaque-reasoning"})
		}
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
		if call != "" {
			blocks = append(blocks, map[string]any{"type": "tool_use", "id": call, "name": "bash", "input": arguments})
		}
		replay = []any{map[string]any{"role": "assistant", "content": blocks}}
	case core.ProtocolGemini:
		var parts []any
		if reasoning {
			parts = append(parts, map[string]any{"text": "worked it out", "thought": true, "thoughtSignature": "opaque-reasoning"})
		}
		parts = append(parts, map[string]any{"text": text})
		if call != "" {
			parts = append(parts, map[string]any{"functionCall": map[string]any{"id": call, "name": "bash", "args": arguments}, "thoughtSignature": "opaque-reasoning"})
		}
		replay = []any{map[string]any{"role": "model", "parts": parts}}
	}
	encodedReplay, err := textutil.EncodeJSON(replay)
	if err != nil {
		t.Fatal(err)
	}
	// Responses validates the replay against the completed response's output; the other protocols keep the replay in the raw record.
	record := map[string]any{"replay": json.RawMessage(encodedReplay)}
	if protocol == core.ProtocolResponses {
		record = map[string]any{"status": "completed", "output": json.RawMessage(encodedReplay)}
	}
	raw, err := textutil.EncodeJSON(record)
	if err != nil {
		t.Fatal(err)
	}
	decodedText, calls, err := projection.For(protocol).Decode(encodedReplay)
	if err != nil {
		t.Fatal(err)
	}
	return core.Turn{Protocol: protocol, Text: decodedText, Calls: calls, Raw: raw, Replay: encodedReplay}
}

// protocols lists every protocol uio renders requests for. Each one appends the next prompt after an interrupted response.
var protocols = []core.Protocol{core.ProtocolChat, core.ProtocolResponses, core.ProtocolAnthropic, core.ProtocolGemini}

// onProtocol moves the conversation of a fresh setup to protocol, the way a prompt with another model does, and returns the admitted run. The setup's first run uses the Chat protocol, so any other protocol records one endpoint reset here, before the test interrupts anything.
func onProtocol(t *testing.T, store *Store, run core.Run, protocol core.Protocol) core.Run {
	t.Helper()
	if protocol == core.ProtocolChat {
		return run
	}
	cancel(t, store, run)
	return admitAfter(t, store, run, protocol, true)
}

// cancel finishes run the way Ctrl+C does: the run is canceled and every declared call without a result gets one.
func cancel(t *testing.T, store *Store, run core.Run) {
	t.Helper()
	if err := store.Finish(context.Background(), run, finish("cancelled", "interrupted", false, true)); err != nil {
		t.Fatal(err)
	}
}

// admitAfter admits the next message of the finished run's conversation under protocol, as the next prompt does.
func admitAfter(t *testing.T, store *Store, run core.Run, protocol core.Protocol, tools bool) core.Run {
	t.Helper()
	ctx := context.Background()
	owner, _ := procinfo.Self()
	admitted, _, err := store.Acquire(ctx, run.Conversation, owner)
	if err != nil {
		t.Fatal(err)
	}
	admission := chat(admitted)
	admission.Protocol = protocol
	admitted, err = store.Admit(ctx, admission, owner, Message{Instruction: "next", Text: "next", Cwd: run.WorkDir}, tools)
	if err != nil {
		t.Fatal(err)
	}
	return admitted
}

// projectionBytes returns the bytes of every segment the run's next request sends, in order.
func projectionBytes(t *testing.T, store *Store, run core.Run) []string {
	t.Helper()
	segments, err := store.Projection(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, segment := range segments {
		parts = append(parts, string(segment.JSON))
	}
	return parts
}

// resetCauses lists the cause of every projection_reset event of the conversation, oldest first.
func resetCauses(t *testing.T, store *Store, conversation string) []string {
	t.Helper()
	rows, err := store.DB.Query(`SELECT json_extract(payload_json,'$.cause') FROM events WHERE conversation_id=? AND kind='projection_reset' ORDER BY id`, conversation)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var causes []string
	for rows.Next() {
		var cause string
		if err := rows.Scan(&cause); err != nil {
			t.Fatal(err)
		}
		causes = append(causes, cause)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return causes
}

// TestInterruptAppendsToEpoch covers each interrupt point on every protocol. Live runs found that Chat Completions, Responses and Anthropic Messages all accept the next prompt appended after the partial notice, so the next request repeats the interrupted epoch byte for byte, including replayed reasoning, adds only the new message and records no projection_reset.
func TestInterruptAppendsToEpoch(t *testing.T) {
	for _, protocol := range protocols {
		for _, testCase := range []struct {
			name      string
			interrupt func(t *testing.T, store *Store, run core.Run)
			notice    bool
			reasoning bool
		}{
			{"during a final answer", func(t *testing.T, store *Store, run core.Run) {
				if err := store.Partial(context.Background(), run, "partial answer"); err != nil {
					t.Fatal(err)
				}
			}, true, false},
			{"after a turn with reasoning", func(t *testing.T, store *Store, run core.Run) {
				if _, err := store.Assistant(context.Background(), run, protocolTurn(t, protocol, "earlier answer", true, "")); err != nil {
					t.Fatal(err)
				}
				if err := store.Partial(context.Background(), run, "partial answer"); err != nil {
					t.Fatal(err)
				}
			}, true, true},
			// No partial is recorded while a tool runs; finishing the run records the call's result as unknown.
			{"while a tool runs", func(t *testing.T, store *Store, run core.Run) {
				if _, err := store.Assistant(context.Background(), run, protocolTurn(t, protocol, "checking", true, "wire")); err != nil {
					t.Fatal(err)
				}
			}, false, true},
		} {
			t.Run(string(protocol)+"/"+testCase.name, func(t *testing.T) {
				store, conversation, run := setup(t)
				run = onProtocol(t, store, run, protocol)
				resets := resetCauses(t, store, conversation.ID)
				testCase.interrupt(t, store, run)
				cancel(t, store, run)
				before := projectionBytes(t, store, run)
				if testCase.notice && !strings.Contains(before[len(before)-1], "Incomplete earlier response") {
					t.Fatal("the partial reply is not the last segment", before[len(before)-1])
				}
				next := admitAfter(t, store, run, protocol, true)
				if next.Epoch != run.Epoch {
					t.Fatal("an interrupt started a new epoch")
				}
				after := projectionBytes(t, store, next)
				if len(after) <= len(before) || strings.Join(after[:len(before)], "\n") != strings.Join(before, "\n") || !strings.Contains(after[len(after)-1], "next") {
					t.Fatal("the next request does not append to the interrupted one", before, after)
				}
				if testCase.reasoning && !strings.Contains(strings.Join(after, ""), "opaque-reasoning") {
					t.Fatal("replayed reasoning was dropped")
				}
				if causes := resetCauses(t, store, conversation.ID); len(causes) != len(resets) {
					t.Fatal("unexpected projection_reset", causes)
				}
			})
		}
	}
}

// TestRejectedReasoningAfterChatInterrupt covers the fallback for an appended epoch: when the provider rejects the replayed reasoning in the request after an interrupt, the rejected_reasoning reset rebuilds the epoch once without it and keeps the partial notice and the new message.
func TestRejectedReasoningAfterChatInterrupt(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	if _, err := store.Assistant(ctx, run, protocolTurn(t, core.ProtocolChat, "earlier answer", true, "")); err != nil {
		t.Fatal(err)
	}
	if err := store.Partial(ctx, run, "partial answer"); err != nil {
		t.Fatal(err)
	}
	cancel(t, store, run)
	next := admitAfter(t, store, run, core.ProtocolChat, true)
	if next.Epoch != run.Epoch || !strings.Contains(strings.Join(projectionBytes(t, store, next), ""), "opaque-reasoning") {
		t.Fatal("the interrupt did not append with reasoning")
	}
	retried, err := store.ResetProjection(ctx, next, core.RebuildRejectedReasoning)
	if err != nil {
		t.Fatal(err)
	}
	parts := projectionBytes(t, store, retried)
	if retried.Epoch == next.Epoch || strings.Contains(strings.Join(parts, ""), "opaque-reasoning") {
		t.Fatal("the retry kept the rejected reasoning", parts)
	}
	if !strings.Contains(parts[len(parts)-2], "Incomplete earlier response") || !strings.Contains(parts[len(parts)-1], "next") {
		t.Fatal("the retry lost the partial notice or the new message", parts)
	}
	if causes := resetCauses(t, store, conversation.ID); len(causes) != 1 || causes[0] != core.RebuildRejectedReasoning {
		t.Fatal("reset causes", causes)
	}
}

// TestCompactionAfterInterrupt covers an explicit compaction as the first admission after an interrupted response. It follows the same rule as a prompt, so on every protocol the summary request appends to the interrupted epoch instead of rebuilding it.
func TestCompactionAfterInterrupt(t *testing.T) {
	for _, protocol := range protocols {
		t.Run(string(protocol), func(t *testing.T) {
			store, conversation, run := setup(t)
			ctx := context.Background()
			cancel(t, store, run)
			run = admitAfter(t, store, run, protocol, true)
			resets := resetCauses(t, store, conversation.ID)
			if err := store.Partial(ctx, run, "partial answer"); err != nil {
				t.Fatal(err)
			}
			cancel(t, store, run)
			owner, _ := procinfo.Self()
			acquired, _, err := store.Acquire(ctx, conversation.ID, owner)
			if err != nil {
				t.Fatal(err)
			}
			admission := chat(acquired)
			admission.Protocol = protocol
			compaction, err := store.AdmitCompaction(ctx, admission, owner)
			if err != nil {
				t.Fatal(err)
			}
			if compaction.Epoch != run.Epoch {
				t.Fatal("compaction rebuilt the interrupted epoch", compaction.Epoch, run.Epoch)
			}
			if causes := resetCauses(t, store, conversation.ID); len(causes) != len(resets) {
				t.Fatal("reset causes", causes)
			}
		})
	}
}
