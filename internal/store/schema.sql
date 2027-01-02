-- Columns that hold a value from a list that can grow (event kinds, states, roles, statuses)
-- have no CHECK of the list: SQLite can only change a CHECK by copying the whole table, so
-- the Go types that write them define the values. CHECKs that never grow, such as
-- non-negative counts and which columns belong together, stay here.
--
-- A commit writes a page of every table and index that it changes. So the tables that most runs
-- write often and that have no integer key are WITHOUT ROWID, which keeps the rows in the index of
-- the primary key, and their indexes leave out the rows whose column is NULL.

-- Frozen system prompt and neutral tool schemas. A conversation keeps its
-- row for life, so a uio upgrade never changes an existing prefix.
CREATE TABLE prompts (
    hash            TEXT PRIMARY KEY,
    schema_version  INTEGER NOT NULL CHECK (schema_version > 0),
    system_text     TEXT NOT NULL,
    tools_json      TEXT NOT NULL,
    created_at_ms   INTEGER NOT NULL
);
CREATE TRIGGER prompts_immutable BEFORE UPDATE ON prompts
BEGIN SELECT RAISE(ABORT, 'prompts are immutable'); END;

CREATE TABLE conversations (
    id                   TEXT PRIMARY KEY,
    name                 TEXT,
    origin               TEXT NOT NULL,
    parent_id            TEXT REFERENCES conversations(id),
    -- Subagent names are unique per parent conversation; '' for top level.
    name_scope           TEXT NOT NULL DEFAULT '',
    fork_event_id        INTEGER,
    parent_run_id        TEXT,
    parent_tool_call_id  TEXT,
    -- NULL until the first message is admitted, which freezes the prompt that the
    -- conversation keeps for life. A fork shares its parent's.
    prompt_hash          TEXT REFERENCES prompts(hash),
    -- Set by the first user message and never changed, so every run of the
    -- conversation starts its Bash commands in the same directory.
    work_dir             TEXT,
    -- SHA-256 of the project context that opens the first message, set with that
    -- message and copied to forks. Conversations that start with the same context share
    -- a provider prompt cache key derived from it.
    context_hash         TEXT,
    created_at_ms        INTEGER NOT NULL,
    last_active_at_ms    INTEGER NOT NULL,
    deleted_at_ms        INTEGER,
    CHECK (parent_id IS NULL OR parent_id <> id),
    CHECK (origin <> 'fork' OR parent_id IS NOT NULL),
    CHECK (origin IN ('fork','subagent') OR parent_id IS NULL),
    CHECK (origin = 'subagent' OR (parent_run_id IS NULL AND parent_tool_call_id IS NULL)),
    CHECK (origin = 'fork' OR fork_event_id IS NULL),
    -- SQLite skips this check when fork_event_id is NULL: a fork of a parent
    -- with no events of its own.
    FOREIGN KEY (parent_id, fork_event_id) REFERENCES events(conversation_id, id)
);
CREATE UNIQUE INDEX conversations_live_name ON conversations(name_scope, name)
    WHERE name IS NOT NULL AND deleted_at_ms IS NULL;
CREATE INDEX conversations_activity ON conversations(last_active_at_ms)
    WHERE deleted_at_ms IS NULL;
CREATE INDEX conversations_parent ON conversations(parent_id);
-- Structural links never change. The prompt, working directory and context hash are
-- set once, by the first admitted message.
CREATE TRIGGER conversations_structure_immutable BEFORE UPDATE ON conversations
WHEN NEW.origin IS NOT OLD.origin
  OR NEW.parent_id IS NOT OLD.parent_id
  OR NEW.name_scope IS NOT OLD.name_scope
  OR NEW.fork_event_id IS NOT OLD.fork_event_id
  OR (OLD.prompt_hash IS NOT NULL AND NEW.prompt_hash IS NOT OLD.prompt_hash)
  OR (OLD.work_dir IS NOT NULL AND NEW.work_dir IS NOT OLD.work_dir)
  OR (OLD.context_hash IS NOT NULL AND NEW.context_hash IS NOT OLD.context_hash)
BEGIN SELECT RAISE(ABORT, 'conversation structure is immutable'); END;

-- One row per invocation that ran the agent loop. Owner identity lets a later
-- process decide whether the run is still alive; the subagent columns are
-- only used for subagent trees.
CREATE TABLE runs (
    id                   TEXT PRIMARY KEY,
    conversation_id      TEXT NOT NULL REFERENCES conversations(id),
    root_run_id          TEXT REFERENCES runs(id),
    role                 TEXT NOT NULL,
    owner_boot_id        TEXT NOT NULL,
    owner_pid            INTEGER NOT NULL,
    owner_start_us       INTEGER NOT NULL,
    deadline_ms          INTEGER,
    token_limit          INTEGER CHECK (token_limit IS NULL OR token_limit > 0),
    subagent_token_limit INTEGER CHECK (subagent_token_limit IS NULL OR subagent_token_limit > 0),
    max_subagents        INTEGER NOT NULL DEFAULT 0 CHECK (max_subagents >= 0),
    -- The run's own provider, model and effort; the latest run's values are the
    -- conversation's current choice. model is the provider's model ID, without the provider.
    provider             TEXT NOT NULL,
    model                TEXT NOT NULL,
    effort               TEXT,
    -- Where the run's requests went: the host and port of the provider's base_url, or
    -- unix: and the socket path. uio retry compares it, so stored attachments never go to
    -- another host after the provider's base_url changed. NULL when unknown.
    endpoint_host        TEXT,
    -- The provider, model and effort a primary run gives new subagents; empty for a subagent
    -- run, which may not delegate. Children read them from their root's row, and the next
    -- message's context compares them with the previous run's.
    subagent_provider    TEXT,
    subagent_model       TEXT,
    subagent_effort      TEXT,
    -- Copied from the admission, so subagent admission and tool authorisation read them from
    -- the row they already hold instead of searching the run's events.
    max_steps            INTEGER NOT NULL DEFAULT 0 CHECK (max_steps >= 0),
    tools                INTEGER NOT NULL DEFAULT 0 CHECK (tools IN (0,1)),
    -- turn for a prompt, compaction for uio compact and the summary before a model switch.
    intent               TEXT NOT NULL DEFAULT 'turn',
    -- How the run ended (core.Ending), written together with finished_at_ms. status is a
    -- fixed list; cause is a dotted code that a newer uio can extend.
    status               TEXT,
    cause                TEXT,
    finished_at_ms       INTEGER,
    UNIQUE (conversation_id, id),
    -- A primary run has no root. A subagent run keeps its role when a purge removes its root
    -- and clears root_run_id, so the role alone does not imply the link.
    CHECK (role = 'subagent' OR root_run_id IS NULL),
    CHECK ((status IS NULL) = (finished_at_ms IS NULL))
);
CREATE INDEX runs_root ON runs(root_run_id) WHERE root_run_id IS NOT NULL;
-- Subagent admission trusts these limits of the root run, so a later write must not raise them.
CREATE TRIGGER runs_admission_immutable BEFORE UPDATE ON runs
WHEN NEW.max_steps IS NOT OLD.max_steps OR NEW.tools IS NOT OLD.tools
BEGIN SELECT RAISE(ABORT, 'run admission limits are immutable'); END;
-- Every invocation looks for an unfinished run owned by each of its ancestor processes to
-- detect a parent agent. Open runs are few, so this index avoids scanning every run.
CREATE INDEX runs_open ON runs(owner_boot_id, owner_pid) WHERE finished_at_ms IS NULL;

CREATE TABLE settings_snapshots (
    digest TEXT PRIMARY KEY,
    payload_json TEXT NOT NULL CHECK (json_valid(payload_json))
);
CREATE TRIGGER settings_snapshots_immutable BEFORE UPDATE ON settings_snapshots
BEGIN SELECT RAISE(ABORT, 'settings snapshots are immutable'); END;

-- Images and PDF documents the model reads, stored once per SHA-256 of their bytes. Events and
-- request segments refer to a file by its hash. conversation_media keeps a file while a
-- conversation that refers to it exists, so deleting the last such conversation removes it too.
-- An image has a pixel size and a document a page count.
CREATE TABLE media (
    hash        TEXT PRIMARY KEY CHECK (length(hash) = 64),
    media_type  TEXT NOT NULL,
    width       INTEGER NOT NULL CHECK (width >= 0),
    height      INTEGER NOT NULL CHECK (height >= 0),
    pages       INTEGER NOT NULL CHECK (pages >= 0),
    data        BLOB NOT NULL,
    CHECK ((media_type = 'application/pdf') = (pages > 0 AND width = 0 AND height = 0)),
    CHECK (media_type = 'application/pdf' OR (width > 0 AND height > 0))
);
CREATE TRIGGER media_immutable BEFORE UPDATE ON media
BEGIN SELECT RAISE(ABORT, 'media are immutable'); END;

CREATE TABLE conversation_media (
    conversation_id  TEXT NOT NULL REFERENCES conversations(id),
    hash             TEXT NOT NULL REFERENCES media(hash),
    PRIMARY KEY (conversation_id, hash)
) WITHOUT ROWID;
CREATE INDEX conversation_media_hash ON conversation_media(hash);

-- id is the event's number in this database: it orders events and joins tables, but a copy of
-- the conversation in another database gets other numbers. key is random and travels with the
-- event, so payloads that point at another event and every event ID uio shows use the key.
CREATE TABLE events (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    key              TEXT NOT NULL UNIQUE,
    conversation_id  TEXT NOT NULL,
    run_id           TEXT NOT NULL,
    kind             TEXT NOT NULL,
    call_id          TEXT,
    created_at_ms    INTEGER NOT NULL,
    payload_json     TEXT NOT NULL,
    settings_digest TEXT REFERENCES settings_snapshots(digest),
    CHECK ((kind IN ('tool_started','tool_result')) = (call_id IS NOT NULL)),
    UNIQUE (conversation_id, id),
    FOREIGN KEY (conversation_id, run_id) REFERENCES runs(conversation_id, id),
    FOREIGN KEY (conversation_id, run_id, call_id)
        REFERENCES tool_calls(conversation_id, run_id, call_id)
);

-- Deleting a tool call looks up the events that refer to it, which are its starts and its result.
CREATE INDEX events_call ON events(conversation_id, run_id, call_id) WHERE call_id IS NOT NULL;
CREATE UNIQUE INDEX events_one_result ON events(conversation_id, run_id, call_id)
    WHERE kind = 'tool_result';
-- SQLite uses this index only for a query that repeats its whole condition. So a lookup of one
-- kind by conversation and run names that kind and adds the list as well. Without the list it
-- reads every event of the conversation.
CREATE UNIQUE INDEX events_one_marker ON events(conversation_id, run_id, kind)
    WHERE kind IN ('run_started','user_message','run_finished');
-- Every rebuild starts at the latest compaction marker, so finding it reads no event rows.
CREATE INDEX events_compacted ON events(conversation_id, id) WHERE kind = 'context_compacted';
CREATE TRIGGER events_append_only BEFORE UPDATE ON events
BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;

-- Calls declared by a completed assistant turn, inserted in the same
-- transaction. call_id is local; the provider's own ID stays in the payload.
CREATE TABLE tool_calls (
    conversation_id     TEXT NOT NULL,
    run_id              TEXT NOT NULL,
    call_id             TEXT NOT NULL,
    assistant_event_id  INTEGER NOT NULL,
    ordinal             INTEGER NOT NULL CHECK (ordinal >= 0),
    PRIMARY KEY (conversation_id, run_id, call_id),
    UNIQUE (assistant_event_id, ordinal),
    FOREIGN KEY (assistant_event_id) REFERENCES events(id)
) WITHOUT ROWID;
CREATE TRIGGER tool_calls_immutable BEFORE UPDATE ON tool_calls
BEGIN SELECT RAISE(ABORT, 'tool declarations are immutable'); END;
CREATE TRIGGER tool_calls_assistant BEFORE INSERT ON tool_calls
WHEN NOT EXISTS (SELECT 1 FROM events WHERE id = NEW.assistant_event_id
                 AND conversation_id = NEW.conversation_id
                 AND run_id = NEW.run_id AND kind = 'assistant_turn')
BEGIN SELECT RAISE(ABORT, 'call must belong to a completed assistant turn'); END;

CREATE TRIGGER run_finished_requires_results BEFORE INSERT ON events
WHEN NEW.kind = 'run_finished' AND EXISTS (
    SELECT 1 FROM tool_calls AS t
    WHERE t.conversation_id = NEW.conversation_id AND t.run_id = NEW.run_id
      AND NOT EXISTS (SELECT 1 FROM events AS e
                      WHERE e.conversation_id = t.conversation_id
                        AND e.run_id = t.run_id AND e.call_id = t.call_id
                        AND e.kind = 'tool_result'))
BEGIN SELECT RAISE(ABORT, 'pending tool calls'); END;
CREATE TRIGGER events_run_already_finished BEFORE INSERT ON events
WHEN EXISTS (SELECT 1 FROM events WHERE conversation_id = NEW.conversation_id
             AND run_id = NEW.run_id AND kind = 'run_finished'
             AND kind IN ('run_started','user_message','run_finished'))
BEGIN SELECT RAISE(ABORT, 'run already finished'); END;
CREATE TRIGGER tool_calls_run_already_finished BEFORE INSERT ON tool_calls
WHEN EXISTS (SELECT 1 FROM events WHERE conversation_id = NEW.conversation_id
             AND run_id = NEW.run_id AND kind = 'run_finished'
             AND kind IN ('run_started','user_message','run_finished'))
BEGIN SELECT RAISE(ABORT, 'run already finished'); END;
CREATE TRIGGER forks_at_run_boundary BEFORE INSERT ON conversations
WHEN NEW.origin = 'fork' AND NEW.fork_event_id IS NOT NULL
 AND NOT EXISTS (SELECT 1 FROM events WHERE conversation_id = NEW.parent_id
                 AND id = NEW.fork_event_id AND kind = 'run_finished')
BEGIN SELECT RAISE(ABORT, 'fork must select a parent run boundary'); END;

-- Supervisor and process-group identity for each launched command of a
-- call's list. Written before the supervisor is allowed to start bash, so
-- recovery can always find and stop what a dead run left behind. A command's
-- result waits in result_json from its exit until a request delivers it;
-- result_seq orders results by exit, and delivered_event_id names the
-- tool_result or late_results notice that delivered it, which then holds the
-- output.
CREATE TABLE tool_processes (
    conversation_id      TEXT NOT NULL,
    run_id               TEXT NOT NULL,
    call_id              TEXT NOT NULL,
    command_index        INTEGER NOT NULL CHECK (command_index >= 0),
    boot_id              TEXT NOT NULL,
    supervisor_pid       INTEGER NOT NULL,
    supervisor_start_us  INTEGER NOT NULL,
    pgid                 INTEGER NOT NULL,
    state                TEXT NOT NULL,
    result_json          TEXT CHECK (result_json IS NULL OR json_valid(result_json)),
    result_seq           INTEGER,
    delivered_event_id   INTEGER REFERENCES events(id),
    updated_at_ms        INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, run_id, call_id, command_index),
    FOREIGN KEY (conversation_id, run_id, call_id)
        REFERENCES tool_calls(conversation_id, run_id, call_id)
) WITHOUT ROWID;
-- Every invocation looks for supervisors that still run on this boot. Few commands are
-- authorized at a time, so the partial index stays small.
CREATE INDEX tool_processes_authorized ON tool_processes(boot_id) WHERE state = 'authorized';

-- A summary that an agent wrote with uio agent compact while its run was active. The run
-- takes the row before its next model request, and finishing the run removes it.
-- turn_event_id is the assistant turn whose command asked: the summary covers what came
-- before that turn. The process that writes the row holds no lease, so this is not an event.
CREATE TABLE compaction_requests (
    run_id           TEXT PRIMARY KEY REFERENCES runs(id) ON DELETE CASCADE,
    turn_event_id    INTEGER NOT NULL,
    summary          TEXT NOT NULL,
    requested_at_ms  INTEGER NOT NULL
);

-- A projection epoch fixes everything that shapes request bytes, so requests
-- within it only append and keep reading the provider's prompt cache.
-- A fork's first epoch reuses its parent's segments up to inherit_through.
CREATE TABLE projection_epochs (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id   TEXT NOT NULL REFERENCES conversations(id),
    protocol          TEXT NOT NULL,
    provider          TEXT NOT NULL,
    model             TEXT NOT NULL,
    renderer_version  INTEGER NOT NULL,
    replay_fingerprint TEXT NOT NULL,
    reset_event_id    INTEGER REFERENCES events(id),
    inherit_epoch_id  INTEGER REFERENCES projection_epochs(id),
    inherit_through   INTEGER,
    CHECK ((inherit_epoch_id IS NULL) = (inherit_through IS NULL))
);
-- AUTOINCREMENT ids only grow, so a conversation's epochs in id order are its
-- epochs in the order they were started, and the highest id is the latest.
CREATE INDEX projection_epochs_conversation ON projection_epochs(conversation_id, id);
CREATE TRIGGER projection_epochs_immutable BEFORE UPDATE ON projection_epochs
BEGIN SELECT RAISE(ABORT, 'epochs are immutable'); END;

-- The exact JSON sent for each part of the request, rendered once when its
-- event is appended and replayed unchanged for the rest of the epoch. An empty
-- replay_json means the bytes of $.replay in the payload of the source event.
CREATE TABLE request_segments (
    epoch_id         INTEGER NOT NULL REFERENCES projection_epochs(id),
    ordinal          INTEGER NOT NULL CHECK (ordinal >= 0),
    source_event_id  INTEGER REFERENCES events(id),
    role             TEXT NOT NULL,
    replay_json      TEXT NOT NULL,
    PRIMARY KEY (epoch_id, ordinal)
) WITHOUT ROWID;
CREATE TRIGGER request_segments_immutable BEFORE UPDATE ON request_segments
BEGIN SELECT RAISE(ABORT, 'request segments are immutable'); END;

-- The request journal: one row per model request, the only record of usage and cost.
-- Coordinator intents are distinct from physical HTTP retries and semantic turns.
-- The epoch and projection length a request was sent with let a later request find the
-- earlier one whose whole input it repeats, which explains a prompt cache miss.
-- Purging a conversation keeps its rows for usage reports: it clears the links to the
-- conversation, run, epoch and event, and keeps the time, provider, model, project folder
-- and every counter.
CREATE TABLE provider_requests (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id TEXT REFERENCES conversations(id),
    run_id TEXT REFERENCES runs(id),
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    -- The working directory of the conversation, which uio usage --by project groups by.
    project TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL,
    started_at_ms INTEGER NOT NULL,
    finished_at_ms INTEGER,
    epoch_id INTEGER REFERENCES projection_epochs(id),
    segments INTEGER CHECK (segments IS NULL OR segments >= 0),
    -- Segment byte size of a text-only request, used to learn the prompt-token-to-byte ratio for
    -- models without a known tokenizer; NULL when not recorded or when the request carried media.
    request_bytes INTEGER CHECK (request_bytes IS NULL OR request_bytes >= 0),
    -- The assistant_turn event a completed request produced, or for a summary request the
    -- context_compacted event, which joins its timing to the row that history shows.
    event_id INTEGER,
    -- A turn continues the run; a compaction only summarizes its history.
    intent TEXT NOT NULL DEFAULT 'turn',
    -- The hash of the schema a request sent in the protocol's structured output field, or NULL.
    -- Providers cache the field with the prefix, so cache misses compare requests with the same value.
    output_schema TEXT,
    -- Why a completed request read less from the prompt cache than it could have (core.Miss*),
    -- NULL for a hit, and the replay contract change behind a 'rebuilt' miss. They are estimates
    -- whose rules are still tuned, so they live here, where a later version can compute them
    -- again, rather than in an immutable event.
    cache_miss_reason TEXT,
    rebuild_cause TEXT
);
CREATE INDEX provider_requests_run ON provider_requests(run_id);
CREATE INDEX provider_requests_epoch ON provider_requests(epoch_id, id);
CREATE INDEX provider_requests_conversation ON provider_requests(conversation_id);
CREATE INDEX provider_requests_event ON provider_requests(event_id) WHERE event_id IS NOT NULL;

CREATE TABLE provider_attempts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id INTEGER NOT NULL REFERENCES provider_requests(id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 1),
    status TEXT NOT NULL,
    http_status INTEGER,
    -- The identifier the provider returned in its response headers (x-request-id, request-id or
    -- x-oai-request-id), for provider support and server logs; NULL when the response sent none.
    provider_request_id TEXT,
    -- Redacted provider error message for a failed attempt, or NULL when none was returned.
    error_message TEXT,
    started_at_ms INTEGER NOT NULL,
    finished_at_ms INTEGER,
    -- The usage the provider reported for this attempt. NULL means unreported, which is
    -- different from zero. A completed request's usage is that of its completed attempt.
    input_tokens INTEGER,
    output_tokens INTEGER,
    cache_read_tokens INTEGER,
    cache_write_tokens INTEGER,
    cache_write_5m_tokens INTEGER,
    cache_write_1h_tokens INTEGER,
    uncached_input_tokens INTEGER,
    reasoning_tokens INTEGER,
    -- Prices in whole millionths of a dollar, so sums never drift as floating point sums do.
    -- equivalent is what a subscription request would cost at the public API prices.
    cost_micro_usd INTEGER,
    equivalent_micro_usd INTEGER,
    -- When the adapter delivered the first output delta of any kind (text, reasoning or
    -- tool call arguments); NULL for attempts that produced no turn.
    first_output_at_ms INTEGER,
    UNIQUE (request_id,ordinal)
);


-- Append-only routing log: the newest row of a shell key names the conversation
-- that shell is attached to. Owner columns are NULL for
-- UIO_SHELL_KEY attachments, because that key is the identity.
CREATE TABLE shell_attachments (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    shell_key        TEXT NOT NULL,
    conversation_id  TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    owner_boot_id    TEXT,
    shell_pid        INTEGER,
    shell_start_us   INTEGER,
    attached_at_ms   INTEGER NOT NULL,
    CHECK ((owner_boot_id IS NULL AND shell_pid IS NULL AND shell_start_us IS NULL)
        OR (owner_boot_id IS NOT NULL AND shell_pid IS NOT NULL AND shell_start_us IS NOT NULL))
);
CREATE INDEX shell_attachments_current ON shell_attachments(shell_key, id);
CREATE TRIGGER shell_attachments_append_only BEFORE UPDATE ON shell_attachments
BEGIN SELECT RAISE(ABORT, 'attachments are append-only'); END;

-- run_id is NULL for maintenance leases (fork, delete, restore, cleanup).
CREATE TABLE leases (
    conversation_id  TEXT PRIMARY KEY REFERENCES conversations(id),
    token            TEXT NOT NULL,
    run_id           TEXT,
    owner_boot_id    TEXT NOT NULL,
    owner_pid        INTEGER NOT NULL,
    owner_start_us   INTEGER NOT NULL,
    acquired_at_ms   INTEGER NOT NULL,
    FOREIGN KEY (conversation_id, run_id) REFERENCES runs(conversation_id, id)
) WITHOUT ROWID;

-- Directories the user confirmed. A directory is trusted when it
-- or any ancestor is listed; paths are stored resolved (symlinks followed).
CREATE TABLE trusted_dirs (
    path           TEXT PRIMARY KEY,
    trusted_at_ms  INTEGER NOT NULL
);

-- Folders that sandboxed commands could change in some run: the project and sandbox.write_paths.
-- A command can leave a link there that leads uio elsewhere in a later run, so uio does not
-- follow links in them. The rows outlive the conversations of a purge, and cleanup removes one
-- when its folder is gone. Paths are stored resolved.
CREATE TABLE sandbox_folders (
    path            TEXT PRIMARY KEY,
    recorded_at_ms  INTEGER NOT NULL
);

-- Project settings files the user confirmed, by resolved path, with the SHA-256 of the
-- content they confirmed. A file is trusted only while its content has that hash, so a
-- changed file, or a new one in a subfolder of a trusted directory, asks again.
CREATE TABLE trusted_settings (
    path           TEXT PRIMARY KEY,
    sha256         TEXT NOT NULL,
    trusted_at_ms  INTEGER NOT NULL
);

-- The project's files before and after a primary run with tools, which uio undo restores. The
-- trees live in a private Git object store per project in the data folder; a row only names
-- them. Rows change as a run ends, unlike events: after_tree stays NULL until the second
-- snapshot, which a crashed run gets from recovery. root is the project folder the snapshots
-- cover, which finds other runs in the same folder. A HEAD is NULL outside Git. The row is
-- written before the first snapshot, with an empty before_tree, so a purge of another
-- conversation during a slow snapshot still sees the run. overlapped is 1 once a run of
-- another conversation in the same folder overlapped this run in time. It stays set after
-- that other run's row is deleted, so a restore stays as careful as before the deletion.
CREATE TABLE file_changes (
    run_id           TEXT PRIMARY KEY REFERENCES runs(id),
    conversation_id  TEXT NOT NULL REFERENCES conversations(id),
    root             TEXT NOT NULL,
    started_at_ms    INTEGER NOT NULL,
    finished_at_ms   INTEGER,
    before_tree      TEXT NOT NULL,
    after_tree       TEXT,
    before_head      TEXT,
    after_head       TEXT,
    -- [{"path":..., "status":"added"|"modified"|"deleted"}], set with after_tree.
    changes_json     TEXT CHECK (changes_json IS NULL OR json_valid(changes_json)),
    -- Files left out of the snapshots for their size, which undo cannot restore.
    uncovered_json   TEXT CHECK (uncovered_json IS NULL OR json_valid(uncovered_json)),
    overlapped       INTEGER NOT NULL DEFAULT 0 CHECK (overlapped IN (0,1)),
    CHECK ((after_tree IS NULL) = (changes_json IS NULL))
);
CREATE INDEX file_changes_conversation ON file_changes(conversation_id, started_at_ms);
CREATE INDEX file_changes_root ON file_changes(root, started_at_ms);

-- Completed rows change only the paths in selection_json. NULL means a whole run, regardless of the notification in files_json.
CREATE TABLE file_restores (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id    TEXT NOT NULL REFERENCES conversations(id),
    run_id             TEXT NOT NULL REFERENCES file_changes(run_id),
    action             TEXT NOT NULL,
    -- [{"path":..., "action":"restored"|"removed"|"recreated"|"kept"}]
    files_json         TEXT NOT NULL CHECK (json_valid(files_json)),
    created_at_ms      INTEGER NOT NULL,
    notified_event_id  INTEGER REFERENCES events(id),
    -- 1 from before an undo or redo changes a file until it is complete. A pending row does
    -- not count for the run's state or reach the model; the next lease holder finishes it.
    pending            INTEGER NOT NULL DEFAULT 0 CHECK (pending IN (0, 1)),
    selection_json     TEXT CHECK (json_valid(selection_json) OR selection_json IS NULL)
);
CREATE INDEX file_restores_run ON file_restores(run_id, id);
CREATE INDEX file_restores_conversation ON file_restores(conversation_id, notified_event_id);

CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);

CREATE INDEX events_settings ON events(settings_digest) WHERE settings_digest IS NOT NULL;

-- SQLite checks a foreign key on delete by looking up the rows that point at the deleted row.
-- Without an index on the referencing column, every deleted event scans the whole table, so a
-- purge takes time that grows with the square of the history.
CREATE INDEX conversations_prompt ON conversations(prompt_hash);
CREATE INDEX tool_processes_delivered ON tool_processes(delivered_event_id) WHERE delivered_event_id IS NOT NULL;
CREATE INDEX request_segments_source ON request_segments(source_event_id);
CREATE INDEX projection_epochs_reset ON projection_epochs(reset_event_id);
CREATE INDEX projection_epochs_inherit ON projection_epochs(inherit_epoch_id);
CREATE INDEX shell_attachments_conversation ON shell_attachments(conversation_id);
CREATE INDEX file_restores_notified ON file_restores(notified_event_id);
