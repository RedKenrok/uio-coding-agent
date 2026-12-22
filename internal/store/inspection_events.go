package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// InspectionFilter starts with authorized conversation IDs. A fork may inherit events, but never direct access to their source conversation.
type InspectionFilter struct {
	Conversations            []string
	Run, After               string
	Search, Commands, Checks bool
	Parent                   *Parent
}

// InspectionEvent deliberately excludes replay, settings, tool output and raw call arguments.
type InspectionEvent struct {
	Conversation string             `json:"conversation_id"`
	Run          string             `json:"run_id"`
	Key          string             `json:"event_id"`
	Kind         core.EventKind     `json:"kind"`
	Text         string             `json:"text,omitempty"`
	Status       string             `json:"status,omitempty"`
	Checks       []core.CheckResult `json:"checks,omitempty"`
}

// Each seed owns its own lineage. Following only fork edges prevents a child's history from inheriting its parent's prompts.
const visibleEvents = `WITH RECURSIVE lineage(holder,id,boundary) AS (
 SELECT id,id,(SELECT max(id) FROM events) FROM conversations WHERE id IN (SELECT value FROM json_each(?1)) AND deleted_at_ms IS NULL
 UNION SELECT holder,c.parent_id,coalesce(c.fork_event_id,0) FROM lineage l JOIN conversations c ON l.id=c.id
 WHERE c.origin='fork' AND c.parent_id IS NOT NULL
) `
const visibleFrom = ` FROM lineage l JOIN events e ON e.conversation_id=l.id AND e.id<=l.boundary `

// inspectionReference resolves prefixes only among visible events. A private collision cannot make a public reference ambiguous.
func inspectionReference(ctx context.Context, connection *sql.Conn, seeds, field, reference string) (string, error) {
	if reference == "" {
		return "", nil
	}
	ids, err := queryAll(ctx, connection, visibleEvents+`SELECT DISTINCT `+field+visibleFrom+`WHERE `+field+`=?2 OR (length(?2)>=?3 AND substr(`+field+`,1,length(?2))=?2) LIMIT 2`, scanString, seeds, reference, ShortIDLength)
	if err != nil {
		return "", err
	}
	if len(ids) != 1 {
		return "", fmt.Errorf("no unique visible match for %q", reference)
	}
	return ids[0], nil
}

// WalkInspection streams a single committed view until the caller has enough matches for a page. The caller must not perform another database lookup inside visit.
func (store *Store) WalkInspection(ctx context.Context, filter InspectionFilter, visit func(InspectionEvent) bool) error {
	encoded, err := json.Marshal(filter.Conversations)
	if err != nil {
		return err
	}
	seeds := string(encoded)
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = connection.Close() }()
	return readConnection(ctx, connection, func(connection *sql.Conn) error {
		run, err := inspectionReference(ctx, connection, seeds, "e.run_id", filter.Run)
		if err != nil {
			return err
		}
		after, err := inspectionReference(ctx, connection, seeds, "e.key", filter.After)
		if err != nil {
			return err
		}
		comparison, order := ">", "ASC"
		if filter.Search {
			comparison, order = "<", "DESC"
		}
		condition := `WHERE (?2='' OR e.run_id=?2) AND (?3='' OR e.id ` + comparison + ` (SELECT id FROM events WHERE key=?3))`
		content := `CASE e.kind WHEN 'user_message' THEN json_extract(e.payload_json,'$.instruction') WHEN 'assistant_turn' THEN json_extract(e.payload_json,'$.text') END`
		arguments := []any{seeds, run, after}
		switch {
		case filter.Checks:
			condition += ` AND e.kind IN ('user_message','run_finished')`
			content = `CASE e.kind WHEN 'user_message' THEN json_extract(e.payload_json,'$.turn_context.settings.checks') ELSE json_extract(e.payload_json,'$.check_results') END`
		case filter.Commands:
			if filter.Parent == nil {
				return errors.New("command inspection requires a parent")
			}
			condition += ` AND e.kind='assistant_turn' AND NOT EXISTS (SELECT 1 FROM tool_calls t WHERE t.conversation_id=?4 AND t.run_id=?5 AND t.call_id=?6 AND t.assistant_event_id=e.id)`
			arguments = append(arguments, filter.Parent.Conversation, filter.Parent.Run, filter.Parent.Call)
			content = `json_extract(e.payload_json,'$.calls')`
		case filter.Search:
			condition += ` AND e.kind IN ('user_message','assistant_turn')`
		}
		rows, err := connection.QueryContext(ctx, visibleEvents+`SELECT l.holder,e.run_id,e.key,e.kind,coalesce(`+content+`,''),coalesce(json_extract(e.payload_json,'$.status'),json_extract(e.payload_json,'$.result.status'),'')`+visibleFrom+condition+` ORDER BY e.id `+order, arguments...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var event InspectionEvent
			if err = rows.Scan(&event.Conversation, &event.Run, &event.Key, &event.Kind, &event.Text, &event.Status); err != nil {
				return err
			}
			if filter.Commands {
				event.Text = safeCommandLabels(event.Text)
			}
			if filter.Checks && event.Text != "" {
				if event.Kind == core.EventUserMessage {
					var commands []string
					if err = json.Unmarshal([]byte(event.Text), &commands); err != nil {
						return err
					}
					for _, command := range commands {
						event.Checks = append(event.Checks, core.CheckResult{Command: textutil.Redact(command), Status: "not_yet_run"})
					}
				} else if err = json.Unmarshal([]byte(event.Text), &event.Checks); err != nil {
					return err
				}
				event.Text = ""
			}
			if !visit(event) {
				break
			}
		}
		return rows.Err()
	})
}

// safeCommandLabels uses a closed vocabulary. A historical secret may no longer be present in the environment, so even a redacted argument is not safe to search.
func safeCommandLabels(calls string) string {
	commands, err := callCommands(calls)
	if err != nil {
		return ""
	}
	var labels []string
	for _, command := range commands {
		fields := strings.Fields(textutil.Redact(command))
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "go", "git", "make", "npm", "pnpm", "cargo", "docker", "yarn", "bun", "uv", "golangci-lint", "uio":
			label := fields[0]
			if len(fields) > 1 {
				switch fields[1] {
				case "test", "build", "vet", "run", "check", "lint", "fmt", "status", "diff", "log", "show", "install", "history", "usage", "ps", "search", "last":
					label += " " + fields[1]
				}
			}
			labels = append(labels, label)
		case "rg", "grep", "cat", "ls", "pwd", "find", "sed", "awk", "gofmt", "pytest", "echo", "printf", "mkdir", "touch", "cp", "mv", "rm", "cd", "head", "tail", "wc":
			labels = append(labels, fields[0])
		}
	}
	return strings.Join(labels, "\n")
}
