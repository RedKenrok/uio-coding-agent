package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
)

// ContextSettings is the configuration snapshot shown to the model. Only operational values belong here: credentials, endpoints and transport settings must never leak into it.
type ContextSettings struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
	// SubagentModel and SubagentEffort are the run's starting choice for new subagents. They are stored only in the run's row, and loading a message fills them from there.
	SubagentModel  string `json:"-"`
	SubagentEffort string `json:"-"`
	MaxSubagents   int    `json:"max_subagents"`
	MaxSteps       int    `json:"max_steps"`
	TokenBudget    int64  `json:"token_budget"`
	SubagentBudget int64  `json:"subagent_budget"`
	RunTimeout     int    `json:"run_timeout_seconds"`
	ToolTimeout    int    `json:"tool_timeout_seconds"`
	MaxParallel    int    `json:"max_parallel_commands"`
	ToolOutput     int    `json:"tool_output_model_tokens"`
	ToolTotal      int64  `json:"tool_output_total_bytes"`
	Window         int64  `json:"context_window,omitempty"`
	Tokenizer      string `json:"tokenizer,omitempty"`
	MaxOutput      int    `json:"max_output_tokens"`
	// EditFormat is the apply_patch format the model is shown first, or "none" when tools.apply_patch is false; a change is announced with guidance for the new format.
	EditFormat string `json:"edit_format,omitempty"`
	// Images is set when the model reads images, and PDFs when it reads PDF documents; a change to true is announced with how to look at one.
	Images bool `json:"images,omitempty"`
	PDFs   bool `json:"pdfs,omitempty"`
	// Sandbox describes what sandboxed commands can reach, or is empty when commands run without the sandbox; a change is announced with the new description.
	Sandbox string `json:"sandbox,omitempty"`
	// BashPath and BashVersion are the Bash that runs the commands; a change of the version is announced. The path tells a later run whether it must look for the version again. Both are empty in a conversation that was never told a version.
	BashPath    string `json:"bash_path,omitempty"`
	BashVersion string `json:"bash_version,omitempty"`
	// Checks are the project checks uio runs after a final answer of a primary run with tools; a change is announced with the new list.
	Checks []string `json:"checks,omitempty"`
}

// TurnContext is the per-turn context message the model sees: whether tools are available and the settings in force.
type TurnContext struct {
	Tools    bool            `json:"tools"`
	Settings ContextSettings `json:"settings"`
}

// freezePrompt stores the prompt and tools of a conversation on its first message and leaves later messages alone, so the prefix the provider caches never changes. It reports whether this message is the first.
func freezePrompt(ctx context.Context, connection *sql.Conn, prompt Prompt, conversation string) (bool, error) {
	var pending bool
	if err := connection.QueryRowContext(ctx, `SELECT prompt_hash IS NULL FROM conversations WHERE id=?`, conversation).Scan(&pending); err != nil {
		return false, err
	}
	if !pending {
		return false, nil
	}
	// Keep the supported schema even for a disabled first message, so a later enabled epoch can expose the same contract without changing the frozen prompt.
	hash, err := storePrompt(ctx, connection, prompt)
	if err != nil {
		return false, err
	}
	_, err = connection.ExecContext(ctx, `UPDATE conversations SET prompt_hash=? WHERE id=?`, hash, conversation)
	return true, err
}

// storePrompt saves a prompt and returns its hash. Prompts are content addressed, so conversations that froze the same contract share one row.
func storePrompt(ctx context.Context, connection *sql.Conn, prompt Prompt) (string, error) {
	digest := sha256.Sum256([]byte(prompt.System + "\x00" + prompt.Tools))
	hash := hex.EncodeToString(digest[:])
	_, err := connection.ExecContext(ctx, `INSERT OR IGNORE INTO prompts(hash,schema_version,system_text,tools_json,created_at_ms) VALUES (?,?,?,?,?)`, hash, buildinfo.ToolSchema, prompt.System, prompt.Tools, now())
	return hash, err
}

// movedDirectory reports whether a fork has its own working directory different from its parent's (--here).
func movedDirectory(child, parent string) bool {
	return child != "" && parent != "" && child != parent
}

// lastMessage finds the newest user message a conversation can see, following fork boundaries instead of consulting the parent's current state. This also avoids loading the entire conversation just to compare two turns. It returns nil when no user message exists.
func lastMessage(ctx context.Context, querier reader, id string, boundary *int64, inheritedOnly bool, seen map[string]bool) (*Message, error) {
	return findMessage(ctx, querier, id, boundary, inheritedOnly, false, false, seen)
}

// findMessage finds either the latest (earliest == false) or earliest (earliest == true) user message in id or its fork ancestry. When sameProject is true, it does not cross a fork edge whose work_dir differs from its parent's.
func findMessage(ctx context.Context, querier reader, id string, boundary *int64, inheritedOnly, earliest, sameProject bool, seen map[string]bool) (*Message, error) {
	if seen[id] {
		return nil, errors.New("conversation ancestry cycle")
	}
	seen[id] = true
	var origin string
	var parent, workDirectory sql.NullString
	var forkEvent sql.NullInt64
	if err := querier.QueryRowContext(ctx, `SELECT origin,parent_id,fork_event_id,work_dir FROM conversations WHERE id=?`, id).Scan(&origin, &parent, &forkEvent, &workDirectory); err != nil {
		return nil, err
	}
	canWalkParent := func() (bool, error) {
		if origin != "fork" || !parent.Valid {
			return false, nil
		}
		if !sameProject {
			return true, nil
		}
		var parentWorkDirectory sql.NullString
		if err := querier.QueryRowContext(ctx, `SELECT work_dir FROM conversations WHERE id=?`, parent.String).Scan(&parentWorkDirectory); err != nil {
			return false, err
		}
		return !movedDirectory(workDirectory.String, parentWorkDirectory.String), nil
	}
	loadLocal := func() (*Message, error) {
		if inheritedOnly {
			return nil, sql.ErrNoRows
		}
		order := "DESC"
		if earliest {
			order = "ASC"
		}
		var payload []byte
		var subagentModel, subagentEffort string
		err := querier.QueryRowContext(ctx, `SELECT e.payload_json,coalesce(`+runSubagentModel+`,''),coalesce(r.subagent_effort,'')
			FROM events e
			LEFT JOIN runs r ON r.id=e.run_id
			WHERE e.conversation_id=? AND e.kind='user_message' AND (? IS NULL OR e.id<=?)
			ORDER BY e.id `+order+` LIMIT 1`, id, boundary, boundary).Scan(&payload, &subagentModel, &subagentEffort)
		if err != nil {
			return nil, err
		}
		var message Message
		if err := json.Unmarshal(payload, &message); err != nil {
			return nil, err
		}
		message.Context.Settings.SubagentModel, message.Context.Settings.SubagentEffort = subagentModel, subagentEffort
		if err := hydrateMessage(ctx, querier, &message, 0); err != nil {
			return nil, err
		}
		return &message, nil
	}
	if earliest {
		walk, err := canWalkParent()
		if err != nil {
			return nil, err
		}
		if walk {
			var parentBoundary *int64
			if forkEvent.Valid {
				parentBoundary = &forkEvent.Int64
			}
			inherited, err := findMessage(ctx, querier, parent.String, parentBoundary, !forkEvent.Valid, true, sameProject, seen)
			if err != nil || inherited != nil {
				return inherited, err
			}
		}
		message, err := loadLocal()
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return message, err
	}
	message, err := loadLocal()
	if err == nil {
		return message, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	walk, err := canWalkParent()
	if err != nil || !walk {
		return nil, err
	}
	var parentBoundary *int64
	if forkEvent.Valid {
		parentBoundary = &forkEvent.Int64
	}
	return findMessage(ctx, querier, parent.String, parentBoundary, !forkEvent.Valid, false, sameProject, seen)
}
