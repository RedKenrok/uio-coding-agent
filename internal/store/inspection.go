package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// LocalSettings is the configuration evidence stored with a first message: the effective settings with where each came from, the run that captured them and the delegation policy in force. In storage the heavy parts live in a shared snapshot and only SettingsDigest stays on the message.
type LocalSettings struct {
	SettingsDigest string                        `json:"settings_digest,omitempty"`
	ModelScope     string                        `json:"model_scope,omitempty"`
	RootRunID      string                        `json:"root_run_id,omitempty"`
	RunID          string                        `json:"run_id"`
	ProjectPath    string                        `json:"project_path,omitempty"`
	Effective      map[string]any                `json:"effective,omitempty"`
	Origins        map[string]core.SettingOrigin `json:"origins,omitempty"`
	// The store keeps the captured discovery context as opaque JSON: it never inspects it, and its type belongs to discovery.
	Captured json.RawMessage `json:"captured,omitempty"`
	// Start holds the settings that flags chose when the conversation started, and Subagents the subagent choices it keeps. Every message repeats both, so the latest one is enough to read them, and a fork inherits them as they were at its boundary. An older uio ignores both.
	Start     []core.StartValue `json:"conversation_start,omitempty"`
	Subagents *SubagentFlags    `json:"kept_subagents,omitempty"`
}

// SubagentFlags are the subagent model and effort that a flag chose, which the conversation keeps until another prompt changes them. A nil field was never chosen by a flag, so it follows the settings files. An empty model means the main model, and an empty effort the provider's default.
type SubagentFlags struct {
	Model  *string `json:"model"`
	Effort *string `json:"effort"`
}

// StartValues returns the settings that flags chose when the conversation started. A conversation without stored settings has none.
func (local *LocalSettings) StartValues() []core.StartValue {
	if local == nil {
		return nil
	}
	return local.Start
}

// Carried is what the next prompt of a conversation takes over from the earlier ones.
type Carried struct {
	// Started reports whether a prompt of this conversation is stored for its present folder. The first prompt decides the start values, so they are only read when it is true.
	Started   bool
	Start     []core.StartValue
	Subagents *SubagentFlags
}

// Carried reads what the next prompt of conversation id takes over. A fork inherits both parts as they were at its boundary. A fork that moved to another folder with --here starts there for the first time, so it takes only the subagent choices: a network grant must not move to another project.
func (store *Store) Carried(ctx context.Context, id string) (Carried, error) {
	message, err := findMessage(ctx, store.DB, id, nil, false, true, map[string]bool{})
	if err != nil {
		return Carried{}, err
	}
	carried := Carried{Started: message != nil}
	if message != nil {
		carried.Start = message.LocalSettings.StartValues()
	} else if message, err = lastMessage(ctx, store.DB, id, nil, false, map[string]bool{}); err != nil {
		return Carried{}, err
	}
	if message != nil && message.LocalSettings != nil {
		carried.Subagents = message.LocalSettings.Subagents
	}
	return carried, nil
}

// OpenRead opens an existing database read-only. It never initializes storage or recovers a run, so inspecting settings cannot change anything. Only the pages of a rewrite that a crash interrupted are restored first, because nothing can read the database before that.
func OpenRead(ctx context.Context, directory string, options Options) (*Store, error) {
	path := filepath.Join(directory, "uio.db")
	if err := securePath(path, 0600, false); err != nil {
		return nil, err
	}
	if err := restoreInterrupted(ctx, path); err != nil {
		return nil, err
	}
	databaseURL := url.URL{Scheme: "file", Path: path}
	database, err := sql.Open("sqlite3", databaseURL.String()+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(1)
	if err = database.PingContext(ctx); err != nil {
		_ = database.Close()
		return nil, err
	}
	return &Store{DB: database, prompt: options.Prompt, processes: options.Processes}, nil
}

// Inspect resolves a conversation without changing anything. A scope limits the result to the verified parent's own conversations and their descendants, so a subagent cannot read unrelated history.
func (store *Store) Inspect(ctx context.Context, route procinfo.Route, reference, scope string) (Conversation, error) {
	conversation, err := store.inspect(ctx, route, reference, scope)
	return conversation, public(err)
}

// inspect is Inspect before missing rows are translated to the public ErrNotFound.
func (store *Store) inspect(ctx context.Context, route procinfo.Route, reference, scope string) (Conversation, error) {
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return Conversation{}, err
	}
	defer func() { _ = connection.Close() }()
	if scope != "" {
		return scoped(ctx, connection, reference, scope)
	}
	if reference != "" {
		return resolve(ctx, connection, reference)
	}
	return current(ctx, connection, route.Key)
}

// SettingsSnapshot returns the configuration evidence of the conversation's latest user message in its current project, or nil when it has none (including a fork moved to another folder with --here before its first local message).
func (store *Store) SettingsSnapshot(ctx context.Context, id string) (*LocalSettings, error) {
	message, err := findMessage(ctx, store.DB, id, nil, false, true, map[string]bool{})
	if err != nil || message == nil {
		return nil, err
	}
	return message.LocalSettings, nil
}

// MovedFork reports whether id is a fork pinned to a different folder than its parent (--here) that has not admitted its first local user message yet.
func (store *Store) MovedFork(ctx context.Context, id string) (bool, error) {
	var origin string
	var workDirectory, parentWorkDirectory sql.NullString
	var localMessages int
	err := store.DB.QueryRowContext(ctx, `SELECT c.origin,c.work_dir,p.work_dir,(SELECT count(*) FROM events e WHERE e.conversation_id=c.id AND e.kind='user_message')
		FROM conversations c
		LEFT JOIN conversations p ON p.id=c.parent_id
		WHERE c.id=?`, id).Scan(&origin, &workDirectory, &parentWorkDirectory, &localMessages)
	if err != nil {
		return false, err
	}
	return origin == "fork" && localMessages == 0 && movedDirectory(workDirectory.String, parentWorkDirectory.String), nil
}

// SubagentChoice is the model and effort a primary run gave new subagents.
type SubagentChoice struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

// HistoricalChoice returns the subagent choice a run was started with, or nil when it recorded none. It reads the stored choice without treating a finished run as authority.
func (store *Store) HistoricalChoice(ctx context.Context, run string) (*SubagentChoice, error) {
	var choice SubagentChoice
	if err := store.DB.QueryRowContext(ctx, `SELECT `+runSubagentModel+`,coalesce(r.subagent_effort,'') FROM runs r WHERE r.id=?`, run).Scan(&choice.Model, &choice.Effort); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if choice.Model == "" {
		return nil, nil
	}
	return &choice, nil
}

// InspectionParent gives a subagent the identity it inspects with: its own run, with the limits that run was admitted under, and its own conversation as the scope. So it reaches neither its primary agent nor its siblings, and it gains no permission to delegate. A parent that is not a subagent is returned unchanged.
func (store *Store) InspectionParent(ctx context.Context, parent *Parent) (*Parent, error) {
	if parent == nil || parent.Role != core.RoleSubagent {
		return parent, nil
	}
	own := Parent{Run: parent.Run, Call: parent.Call, Role: parent.Role, Conversation: parent.Conversation, Scope: parent.Conversation}
	err := store.DB.QueryRowContext(ctx, `SELECT coalesce(deadline_ms,0),max_steps,tools FROM runs WHERE id=? AND finished_at_ms IS NULL`, parent.Run).Scan(&own.Deadline, &own.MaxSteps, &own.Tools)
	return &own, err
}

// Initialized reports whether the database carries the supported schema version, or a newer one that this uio may read. An interrupted or concurrent first open may expose the empty database before initialization commits.
func (store *Store) Initialized(ctx context.Context) (bool, error) {
	var version int
	err := store.DB.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version)
	return version >= supportedSchema, err
}

// Upgradable reports whether the database has a schema that this uio reads or upgrades, so that its conversations can be listed before the first prompt upgrades it.
func (store *Store) Upgradable(ctx context.Context) (bool, error) {
	var version int
	err := store.DB.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version)
	return version >= FloorSchema, err
}
