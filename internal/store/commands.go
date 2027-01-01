package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash/bashcall"
)

// startedPayload is a tool_started event: the process identity of one command of a call.
type startedPayload struct {
	core.Process
	Index int `json:"command_index"`
}

// StartTool records a command's process before the supervisor may start it, so recovery can find and stop it even when this process dies before the command finishes.
func (store *Store) StartTool(ctx context.Context, run core.Run, command core.Command, process core.Process) error {
	if process.PID <= 1 || process.Group != process.PID || process.Start <= 0 || process.Boot == "" {
		return errors.New("invalid tool process identity")
	}
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		if run.RootRunID != "" {
			if _, err := store.rootPolicy(ctx, connection, run.RootRunID); err != nil {
				return &core.LimitError{Kind: core.LimitParent, Message: err.Error()}
			}
		}
		if _, err := event(ctx, connection, run, core.EventToolStarted, command.Call.ID, startedPayload{process, command.Index}); err != nil {
			return err
		}
		_, err := connection.ExecContext(ctx, `INSERT INTO tool_processes(conversation_id,run_id,call_id,command_index,boot_id,supervisor_pid,supervisor_start_us,pgid,state,updated_at_ms)
			VALUES (?,?,?,?,?,?,?,?,'authorized',?)`, run.Conversation, run.ID, command.Call.ID, command.Index, process.Boot, process.PID, process.Start, process.Group, now())
		return err
	})
}

// FinishCommands records the results of commands that exited. Each result waits in its process row until a delivery moves it into an event; a delivery given here is recorded in the same transaction.
func (store *Store) FinishCommands(ctx context.Context, run core.Run, finished []core.Finished, delivery *core.Delivery) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		// A result delivered in this transaction goes straight into the delivery's event, so its row never holds a copy of the output.
		delivered := map[int]bool{}
		if delivery != nil {
			for _, finishedCommand := range delivery.Finished {
				delivered[finishedCommand.Command.Index] = true
			}
		}
		for _, finishedCommand := range finished {
			if err := saveMedia(ctx, connection, run.Conversation, finishedCommand.Result.Media); err != nil {
				return err
			}
			var stored any
			if delivery == nil || finishedCommand.Command.Call.ID != delivery.Call.ID || !delivered[finishedCommand.Command.Index] {
				encoded, err := textutil.EncodeJSON(storedResult(finishedCommand.Result))
				if err != nil {
					return err
				}
				stored = textJSON(encoded)
			}
			if _, err := connection.ExecContext(ctx, `UPDATE tool_processes
				SET state='exited',result_json=?,result_seq=(SELECT coalesce(max(result_seq),0)+1
				FROM tool_processes
				WHERE conversation_id=? AND run_id=?),updated_at_ms=?
				WHERE conversation_id=? AND run_id=? AND call_id=? AND command_index=?`, stored, run.Conversation, run.ID, now(), run.Conversation, run.ID, finishedCommand.Command.Call.ID, finishedCommand.Command.Index); err != nil {
				return err
			}
		}
		if delivery == nil {
			return nil
		}
		return deliverResult(ctx, connection, run, *delivery)
	})
}

// ToolResult records the result of a call that ran no command, such as a list longer than the configured limit.
func (store *Store) ToolResult(ctx context.Context, run core.Run, call core.Call, result core.Result) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		declared, err := declaredCall(ctx, connection, run, call.ID)
		if err != nil {
			return err
		}
		return recordResult(ctx, connection, run, core.ToolResultEvent{CallID: call.ID, ProviderID: declared.ProviderID, Result: storedResult(result)})
	})
}

// LateResults records commands that finished after their call's result was delivered, as one note appended before the next request.
func (store *Store) LateResults(ctx context.Context, run core.Run, deliveries []core.Delivery) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		return deliverLate(ctx, connection, run, deliveries)
	})
}

// Correction records the message that asks the model to answer again after a final answer that did not match the run's schema, and renders it into the run's epoch so the next request carries it.
func (store *Store) Correction(ctx context.Context, run core.Run, text string) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		_, err := recordEvent(ctx, connection, run, core.EventNotice, "", core.SchemaCorrectionNotice(text))
		return err
	})
}

// FailedCheck records the message that sends a failed project check back to the model, and renders it into the run's epoch so the next request carries it.
func (store *Store) FailedCheck(ctx context.Context, run core.Run, failure core.CheckFailure) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		_, err := recordEvent(ctx, connection, run, core.EventNotice, "", failure.Notice())
		return err
	})
}

// ResponseLoop records the message that tells the model its response was discarded because it repeated itself, and renders it into the run's epoch so the next request carries it.
func (store *Store) ResponseLoop(ctx context.Context, run core.Run) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		_, err := recordEvent(ctx, connection, run, core.EventNotice, "", core.ResponseLoopNotice())
		return err
	})
}

// deliverResult records a call's first delivery as its tool_result event.
func deliverResult(ctx context.Context, connection *sql.Conn, run core.Run, delivery core.Delivery) error {
	declared, err := declaredCall(ctx, connection, run, delivery.Call.ID)
	if err != nil {
		return err
	}
	payload := cleanEvent(delivery.Event(declared.ProviderID))
	id, err := recordEvent(ctx, connection, run, core.EventToolResult, delivery.Call.ID, payload)
	if err != nil {
		return err
	}
	return markDelivered(ctx, connection, run, delivery, id)
}

// deliverLate records later deliveries of several calls as one late_results notice.
func deliverLate(ctx context.Context, connection *sql.Conn, run core.Run, deliveries []core.Delivery) error {
	var calls []core.ToolResultEvent
	for _, delivery := range deliveries {
		declared, err := declaredCall(ctx, connection, run, delivery.Call.ID)
		if err != nil {
			return err
		}
		calls = append(calls, cleanEvent(delivery.Event(declared.ProviderID)))
	}
	id, err := recordEvent(ctx, connection, run, core.EventNotice, "", core.LateResultsNotice(calls))
	if err != nil {
		return err
	}
	for _, delivery := range deliveries {
		if err = markDelivered(ctx, connection, run, delivery, id); err != nil {
			return err
		}
	}
	return nil
}

// cleanEvent filters the labeled text, which includes command text chosen by the model, the same way stored output is filtered.
func cleanEvent(toolResult core.ToolResultEvent) core.ToolResultEvent {
	toolResult.Result = storedResult(toolResult.Result)
	return toolResult
}

// storedResult keeps only the text the model reads, filtered so that it is valid JSON text without terminal control sequences. The full capture can hold 256 KiB for each command, and nothing reads it after the run.
func storedResult(result core.Result) core.Result {
	result = result.Stored()
	result.ModelOutput = textutil.Clean(result.ModelOutput)
	return result
}

// recordResult stores the result of a call that ran no command as a tool_result event.
func recordResult(ctx context.Context, connection *sql.Conn, run core.Run, payload core.ToolResultEvent) error {
	_, err := recordEvent(ctx, connection, run, core.EventToolResult, payload.CallID, payload)
	return err
}

// recordEvent writes a delivery event and renders it into the run's epoch.
func recordEvent(ctx context.Context, connection *sql.Conn, run core.Run, kind core.EventKind, call string, payload any) (int64, error) {
	id, err := event(ctx, connection, run, kind, call, payload)
	if err != nil {
		return 0, err
	}
	return id, appendEvent(ctx, connection, run, id, kind, payload)
}

// markDelivered moves delivered results out of their process rows: the event now holds the output, and the row keeps only which event delivered it.
func markDelivered(ctx context.Context, connection *sql.Conn, run core.Run, delivery core.Delivery, id int64) error {
	for _, finishedCommand := range delivery.Finished {
		if _, err := connection.ExecContext(ctx, `UPDATE tool_processes SET result_json=NULL,delivered_event_id=?,updated_at_ms=? WHERE conversation_id=? AND run_id=? AND call_id=? AND command_index=?`, id, now(), run.Conversation, run.ID, delivery.Call.ID, finishedCommand.Command.Index); err != nil {
			return err
		}
	}
	return nil
}

// commandRow is what a process row says about one command when its run finishes.
type commandRow struct {
	result    sql.NullString
	sequence  sql.NullInt64
	delivered bool
}

// undelivered composes, for a run that ends, the delivery of every command of call that the model has not seen: all of them when the call has no result yet, otherwise those its result listed as running and no note delivered since. Commands that exited keep their recorded results, in exit order; the others get the interruption policy's result. ok is false when nothing is missing.
func undelivered(ctx context.Context, connection *sql.Conn, run core.Run, callID string, hasResult bool, listed sql.NullString, interrupted func(bool) core.Result) (delivery core.Delivery, ok bool, err error) {
	call, err := declaredCall(ctx, connection, run, callID)
	if err != nil {
		return delivery, false, err
	}
	commands := call.CommandList(bashcall.Commands(call))
	var wanted []int
	if !hasResult {
		for i := range commands {
			wanted = append(wanted, i)
		}
	} else if listed.Valid {
		var statuses []core.CommandStatus
		if err = json.Unmarshal([]byte(listed.String), &statuses); err != nil {
			return delivery, false, err
		}
		for _, status := range statuses {
			if status.Running && status.Index < len(commands) {
				wanted = append(wanted, status.Index)
			}
		}
	}
	commandRows := map[int]commandRow{}
	// indexed pairs a row with its command index, because the query result is keyed by position in the call.
	type indexed struct {
		index int
		row   commandRow
	}
	entries, err := queryAll(ctx, connection, `SELECT command_index,result_json,result_seq,delivered_event_id IS NOT NULL FROM tool_processes WHERE conversation_id=? AND run_id=? AND call_id=?`, func(rows *sql.Rows) (indexed, error) {
		var entry indexed
		err := rows.Scan(&entry.index, &entry.row.result, &entry.row.sequence, &entry.row.delivered)
		return entry, err
	}, run.Conversation, run.ID, callID)
	if err != nil {
		return delivery, false, err
	}
	for _, entry := range entries {
		commandRows[entry.index] = entry.row
	}
	delivery.Call = call
	var exited []core.Finished
	var exitSequences = map[int]int64{}
	for _, i := range wanted {
		row, started := commandRows[i]
		if row.delivered {
			continue
		}
		if row.result.Valid {
			var result core.Result
			if err = json.Unmarshal([]byte(row.result.String), &result); err != nil {
				return delivery, false, err
			}
			exited = append(exited, core.Finished{Command: commands[i], Result: result})
			exitSequences[i] = row.sequence.Int64
			continue
		}
		delivery.Finished = append(delivery.Finished, core.Finished{Command: commands[i], Result: interrupted(started)})
	}
	sort.SliceStable(exited, func(first, second int) bool {
		return exitSequences[exited[first].Command.Index] < exitSequences[exited[second].Command.Index]
	})
	delivery.Finished = append(exited, delivery.Finished...)
	return delivery, len(delivery.Finished) > 0, nil
}
