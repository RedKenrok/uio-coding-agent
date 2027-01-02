package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash/bashcall"
)

// SubagentRun is one run started under a primary run, directly or by one of its subagents.
type SubagentRun struct {
	Run, Conversation, Name string
	// Status is empty while the run is unfinished.
	Status, Cause string
}

// SubagentCommand is the latest running command of an unfinished child run under a primary run.
type SubagentCommand struct {
	ConversationID string
	Name           string
	ParentCallID   string
	CallName       string
	Command        string
}

// SubagentRuns lists the runs whose root is the given run, in the order they were admitted. It reads only identifiers and outcomes, never messages, so a stream can name subagent activity without mixing in what the subagents said.
func (store *Store) SubagentRuns(ctx context.Context, root string) ([]SubagentRun, error) {
	return queryAll(ctx, store.DB, `SELECT r.id, r.conversation_id, coalesce(c.name,''), coalesce(r.status,''), coalesce(r.cause,'')
		FROM runs r JOIN conversations c ON c.id=r.conversation_id
		WHERE r.root_run_id=? ORDER BY r.rowid`, func(rows *sql.Rows) (SubagentRun, error) {
		var run SubagentRun
		err := rows.Scan(&run.Run, &run.Conversation, &run.Name, &run.Status, &run.Cause)
		return run, err
	}, root)
}

// RunningSubagentCommands returns the latest running command of each unfinished subagent run under root, newest first.
func (store *Store) RunningSubagentCommands(ctx context.Context, root string) ([]SubagentCommand, error) {
	type rawRow struct {
		conversationID string
		name           string
		parentCallID   string
		commandIndex   int
		ordinal        int
		payload        string
	}
	rows, err := queryAll(ctx, store.DB, `SELECT r.conversation_id, coalesce(c.name,''), coalesce(c.parent_tool_call_id,''), tp.command_index, tc.ordinal, e.payload_json
		FROM tool_processes tp
		JOIN runs r ON r.conversation_id=tp.conversation_id AND r.id=tp.run_id
		JOIN conversations c ON c.id=r.conversation_id
		JOIN tool_calls tc ON tc.conversation_id=tp.conversation_id AND tc.run_id=tp.run_id AND tc.call_id=tp.call_id
		JOIN events e ON e.id=tc.assistant_event_id
		WHERE r.root_run_id=? AND r.finished_at_ms IS NULL AND tp.state='authorized'
		ORDER BY tp.updated_at_ms DESC, tc.assistant_event_id DESC, tc.ordinal DESC, tp.command_index DESC`, func(rows *sql.Rows) (rawRow, error) {
		var row rawRow
		err := rows.Scan(&row.conversationID, &row.name, &row.parentCallID, &row.commandIndex, &row.ordinal, &row.payload)
		return row, err
	}, root)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var result []SubagentCommand
	for _, row := range rows {
		if seen[row.conversationID] {
			continue
		}
		var turn core.Turn
		if err := json.Unmarshal([]byte(row.payload), &turn); err != nil {
			continue
		}
		if row.ordinal < 0 || row.ordinal >= len(turn.Calls) {
			continue
		}
		call := turn.Calls[row.ordinal]
		commands := bashcall.Commands(call)
		commandText := ""
		if row.commandIndex >= 0 && row.commandIndex < len(commands) {
			commandText = commands[row.commandIndex]
		} else if len(commands) > 0 {
			commandText = commands[0]
		}
		if commandText == "" {
			continue
		}
		seen[row.conversationID] = true
		result = append(result, SubagentCommand{
			ConversationID: row.conversationID,
			Name:           row.name,
			ParentCallID:   row.parentCallID,
			CallName:       call.Name,
			Command:        commandText,
		})
	}
	return result, nil
}

// OpenSubagentOwners returns the owner processes of the unfinished runs whose root is the given run. The Bash tool uses them to tell whether a command it supervises is a subagent still at work.
func (store *Store) OpenSubagentOwners(ctx context.Context, root string) ([]core.ProcessIdentity, error) {
	return queryAll(ctx, store.DB, `SELECT owner_boot_id, owner_pid, owner_start_us FROM runs
		WHERE root_run_id=? AND finished_at_ms IS NULL`, func(rows *sql.Rows) (core.ProcessIdentity, error) {
		var owner core.ProcessIdentity
		err := rows.Scan(&owner.Boot, &owner.PID, &owner.Start)
		return owner, err
	}, root)
}
