package app

import (
	"fmt"
	"sort"
	"strings"
)

// helpTopic is a subject "uio help TOPIC" explains that is not a command. Topics are written for the terminal, next to the command help, rather than taken from the user guides: a terminal reader needs a short answer and an example to paste, while the guides are long and full of links.
type helpTopic struct {
	Name    string
	Summary string
	// Text is at most about 40 lines of plain text, with examples that work when pasted.
	Text string
	// Agent marks a topic a primary agent may read. Only topics that name no command refused to agents qualify, because advice naming a refused command costs the agent a step.
	Agent bool
}

// helpTopics lists the topics in the order "uio help" shows them. TestHelpCoverage checks that every environment variable, exit code and JSON command has a home here.
var helpTopics = []helpTopic{
	{Name: "environment", Summary: "environment variables and their precedence", Text: `Environment variables

Settings come from flags and settings files, not from the environment, with one
exception: UIO_TOOLS (tools.enabled: 1 or true, 0 or false), which Bash exports
for a uio that a run's command starts. Precedence, highest first: a
command-line flag, the project settings (.agents/uio.toml), the user settings,
the built-in default.

Locations (see uio help files):
  UIO_DATA_DIR                  the data directory
  XDG_CONFIG_HOME               base of the config folder, default ~/.config

Conversation routing:
  UIO_CONVERSATION              use this conversation, like -c REF
  UIO_SHELL_KEY                 a fixed key that names this shell session
  UIO_PARENT                    set by Bash for a nested uio; do not set it

Credentials (see uio help providers):
  OPENAI_API_KEY, OPENROUTER_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY
  A custom provider reads the variable its api_key_env names.

Terminal: a nonempty NO_COLOR turns colors off; TERM=dumb does too.
UIO_TRACE_TRANSPORT=1 includes raw HTTP transport traces with -v.
PAGER pipes uio history output when stdout is a terminal.
uio --edit runs VISUAL, or else EDITOR, or else the first available of nano,
pico, vim and vi.

uio does not read .env files. Choose a model for a new conversation with a flag:
  uio --new --model anthropic/claude-sonnet-5-6 "review this diff"
`},
	{Name: "exit-codes", Summary: "what each exit code means and what to do", Agent: true, Text: `Exit codes

  0    Success.
  1    Local failure, such as a database, file or editor error, or a request
       the provider refused as invalid. Read the message; uio history
       --events shows why a run failed.
  2    Usage or settings error, including an empty prompt. Nothing ran; fix
       the command or the setting.
  3    The conversation is busy with another prompt. Wait, or run parallel
       work in separate conversations with --name.
  4    A limit stopped the run early: steps, billed tokens, time, context or
       output. The work so far is kept. Raise the limit (--max-steps,
       --max-tokens, --timeout) or send another prompt to continue.
  5    Refused by agent policy: the command is not available inside an agent
       run, a subagent ran uio, or an agent run tried to change settings.
  6    Trust needed: the directory or the project settings file is not
       trusted, or the settings file changed, and there was no terminal to
       ask, or the answer was no. Use --trust.
  7    The run ended with an unaccepted result: either the final answer did
       not match --schema (cause schema.mismatch; stdout stays empty), or a
       project check (checks.commands, cause check.failed) or after_edit hook
       (hooks.after_edit, cause hook.failed) still failed after the model's
       last attempt. uio history --events shows details; send another prompt
       to continue.
  9    A provider failure that a later retry can fix: a rate limit, an
       unavailable service or a network failure. Wait and run it again.
  10   The provider refused access: missing or rejected credentials, or an
       exhausted quota or plan limit. Fix the credentials or wait for the
       quota to reset; a retry alone does not help.
  11   File conflict: changes conflict, a snapshot may include other work,
       or an interrupted restore needs an explicit retry.
  130  Interrupted by Ctrl+C. The run was saved first. uio --edit also
       exits 130 when it was interrupted, and nothing was sent.
  143  Interrupted by SIGTERM, handled as Ctrl+C is.
  129  Interrupted by SIGHUP (the terminal was closed), handled as Ctrl+C
       is.

With --json, the result has a status (completed, stopped, failed or
cancelled) and a cause, such as limit.steps or provider.rate_limit, which
says more than the code. A prompt with --json prints its result even when it
exits 4, so a script reads both:
  uio --json "summarize the changes" > result.json
  status=$?
  if [ "$status" -eq 4 ]; then uio "continue where you stopped"; fi
`},
	{Name: "files", Summary: "where settings, data, credentials and skills live", Text: `Files and folders

Config folder: $XDG_CONFIG_HOME/uio, normally ~/.config/uio (also on macOS)
  config.toml            user settings; uio settings set writes here
  AGENTS.md              global instructions loaded before project AGENTS.md
  skills/                global skills, merged with the project's skills
  provider-models-*.json saved model lists; uio models and prompts write them

Project, found from the working directory up to the Git root:
  AGENTS.md              project instructions (uio help project)
  .agents/uio.toml       project settings: uio settings set --scope project
  .agents/skills/        project skills

Data directory: UIO_DATA_DIR when set, otherwise
~/Library/Application Support/uio
  uio.db                 conversations, history and trusted directories
  credentials.json       ChatGPT sign-in from uio login, mode 600
  chatgpt-host.json      uio's identity toward ChatGPT, kept after logout

uio creates these folders with mode 700. A folder you create yourself must
be private too, or uio refuses to write into it:
  chmod 700 ~/.config/uio

uio doctor shows the paths in use and whether each exists. uio settings
shows which settings files apply. Back up uio.db with sqlite3 .backup.
`},
	{Name: "providers", Summary: "built-in providers, credentials and custom endpoints", Text: `Providers

A model is PROVIDER/MODEL, for example openai/gpt-6-sol.

Built-in providers and their credential:
  openai          export OPENAI_API_KEY=...
  chatgpt    uio login chatgpt (ChatGPT subscription)
  openrouter      export OPENROUTER_API_KEY=...
  anthropic       export ANTHROPIC_API_KEY=...
  gemini          export GEMINI_API_KEY=...
  oiu             automatic via ~/Library/Application Support/oiu/endpoint.json

Add a custom endpoint, such as a local server, with one command:
  uio settings set providers.local.protocol openai-chat \
    providers.local.base_url http://localhost:11434/v1 \
    providers.local.api_key_env ''

Each provider speaks one protocol: openai-chat, openai-responses, anthropic
or gemini. uio appends /chat/completions, /responses, /messages,
/models/{model}:streamGenerateContent and /models to base_url, so base_url
ends in /v1 for OpenAI-compatible and Anthropic-compatible servers and in
/v1beta for native Gemini endpoints. Add a server that offers both APIs
twice, under two names; several providers of one protocol can coexist:
  uio settings set providers.box.protocol openai-chat \
    providers.box.base_url http://localhost:8000/v1
  uio settings set providers.box-claude.protocol anthropic \
    providers.box-claude.base_url http://localhost:8000/v1

A server that listens on a Unix socket instead of a port takes a unix URL in
the user settings; the API root is /v1 unless ?path=/ROOT names another:
  uio settings set providers.fm.protocol openai-chat \
    providers.fm.base_url unix://~/run/fm.sock providers.fm.api_key_env ''

List the models and use one; api_key_env names the variable with the key:
  uio models local
  uio --model local/MODEL "hello"

When uio models shows the context as unknown, set what the server serves:
  uio settings set 'models."local/MODEL".context_window' 32768
uio settings get providers.NAME.FIELD explains each field.
`},
	{Name: "project", Summary: "AGENTS.md, skills and /skill:NAME", Text: `Project instructions and skills

AGENTS.md: the first message of a conversation loads ~/.config/uio/AGENTS.md
(when present), the Git-root AGENTS.md and the nearest AGENTS.md from the
working directory up to the Git root, in that order (identical files once).
All files share the 64 KiB bound. uio status shows whether any captured file
has changed on disk; uio status --refresh appends the current files on the
next prompt without rewriting the cached prefix.

A skill is a folder with a SKILL.md file, for example
.agents/skills/release-notes/SKILL.md:
  ---
  name: release-notes
  description: Draft release notes from completed changes.
  ---
  Read the changes and group them by user-visible effect.

uio uses the nearest .agents/skills folder up to the Git root and merges the
global skills in ~/.config/uio/skills. A project skill wins over a global
skill with the same name. The first message captures each skill's name and
description, up to 100 of them; the model reads a skill's body when it needs
it. New skills reach new conversations only.

Use a skill by name at the start of a prompt:
  uio "/skill:release-notes Draft this release's notes"
With disable-model-invocation: true in its metadata, the model does not pick
the skill by itself, but /skill:NAME still works.

Project settings are .agents/uio.toml in the working directory, or else next
to the folder that holds the selected AGENTS.md.
`},
	{Name: "permissions", Summary: "what Bash may do, trust and --tools=off", Text: `Permissions

Bash commands run in the shell sandbox. They
reach the project, system and toolchain folders and a private home, but not
the rest of your home folder, and cannot change Git hooks or settings files.
They have no network unless you allow it. Repository files, skills and
attached text can influence the commands the model runs. Where the sandbox
cannot run, tool calls are refused.
  uio --network "PROMPT"                   allow the network (see below)
  uio settings set sandbox.write_paths ~/other-repo
                                           allow another folder
  uio doctor                               show what this system enforces
  uio settings set sandbox.enabled false   run commands as you, without it

Trust: the first prompt with tools in a directory asks on the terminal
whether to trust that directory and everything below it. A project settings
file (.agents/uio.toml) is confirmed on its own, also without tools, and again
whenever its content changes. Without a terminal, or when the answer is no,
uio exits 6.
  uio --trust "PROMPT"         trust this directory without asking
  uio trust list             list trusted directories
  uio trust remove DIR       stop trusting DIR

Without tools the model answers in text and cannot run commands:
  uio --tools=off "explain this code"
  uio settings set tools.enabled false     for every run

--network and --tools stay for the whole conversation when they are on its first
prompt. On a later prompt they count for that prompt only.

Inside an agent run, uio only starts subagents and inspects; it cannot change
settings, trust or the shell's conversation. A subagent can only inspect its
own conversation. Use Git to review and undo what the model changed.
`},
	{Name: "json", Summary: "commands with --json and the fields they print", Agent: true, Text: jsonTopic()},
}

// jsonResult describes the JSON one command prints with --json.
type jsonResult struct {
	// Shape is the one line "uio help json" lists for the command.
	Shape string
	// Fields explains the top-level fields, for "uio help json COMMAND".
	Fields string
}

// conversationReference is the JSON of the commands that change or attach one conversation.
var conversationReference = jsonResult{Shape: "object: conversation (id, name)", Fields: `  conversation   the conversation that was changed or attached: id, and
                 name, null when it has none
`}

// usageFields explains the usage object, which every result that reports tokens shares.
const usageFields = `usage holds input_tokens, output_tokens, cache_read_tokens,
cache_write_tokens, cache_write_5m_tokens, cache_write_1h_tokens,
uncached_input_tokens, reasoning_tokens, billed_tokens, estimated_cost_usd
(requests billed per token) and api_equivalent_cost_usd (subscription
requests at API prices); null means unknown.
`

// undoResult is the JSON of undo and redo.
var undoResult = jsonResult{Shape: "object: action, run_id, files, kept_count, ...", Fields: `  action, run_id       "undo" or "redo", and the run whose files changed
  state                applied, partial or undone after the command
  dry_run              true with --dry-run, when no file was changed
  files                path and action of each file: restored, removed,
                       recreated, or kept with a reason for the refusal
  kept_count           number kept; above 0 exits 11 except with --dry-run
  path_count           total number of selected paths
  remove_count         new files that will be removed by this restore
  uncovered            files larger than 10 MiB, and repositories inside the
                       project (ending in /), that the snapshots left out
  coverage_exclusions  paths and folders excluded from the run's snapshots
  recovered_final_snapshot  true when crash recovery supplied the final snapshot
  overlapping          conversation_id, run_id and shared files of runs in
                       other conversations in the same project at that time
  commits              undo: "abc1234 subject" of each commit the run made
  reset_command        undo: the git reset --soft command that moves the
                       branch back, or null when it would not apply
  left_branch          undo: the branch the run switched away from, or null
  fork_event_id        undo: the event uio fork --at takes to leave the run
                       out of the conversation; null for its first run
`}

// promptResult is the JSON of a prompt, which compact shares.
var promptResult = jsonResult{Shape: "object: conversation_id, run_id, status, response, usage, ...", Fields: `  conversation_id, run_id   where the run is stored
  status              completed, stopped, failed or cancelled
  cause, message      why the run ended and the error text; null when it
                      completed
  model, effort       what answered; effort is null for the provider default
  response            the final answer text
  output              with --schema: the answer as a JSON value; null when it
                      did not match or without --schema
  steps, duration_ms  completed model requests and the run's time
  usage               the run's tokens and cost
  compactions         event_id, cause, estimate_before, estimate_after,
                      checkpoint_bytes and checkpoint_reason of each
                      compaction of the run, or []
  limit_check         passed, and command and outcome of a failed check, for
                      the checks after a step, token or context limit or a
                      repeating response, or null
  retry_of            the run that uio retry sent again, or null
Read the exit code too: a run that stopped at a limit still prints this.
` + usageFields}

// jsonResults lists every command that accepts --json. TestHelpCoverage fails when a command's flags include --json and it has no entry here.
var jsonResults = map[string]jsonResult{
	"prompt":  promptResult,
	"retry":   {Shape: promptResult.Shape, Fields: promptResult.Fields + "retry prints the prompt object of the new run, with retry_of naming the run it repeats.\n"},
	"compact": {Shape: promptResult.Shape, Fields: promptResult.Fields + "compact prints an empty response, steps 0 and one compaction with cause manual.\n"},
	"diff": {Shape: "object: run_id, state, undone, files, uncovered, patch", Fields: `  run_id      the run whose changes are shown
  state       applied, partial or undone across the original run
  undone      true only when all changes are undone
  files       path, status (added, modified or deleted) and state (applied or undone)
  uncovered   files larger than 10 MiB, and repositories inside the project
              (ending in /), that the snapshots left out
  patch       the unified diff, "" when the run changed no files
  --all and --since return instead:
  runs        run_id and state of each selected run, oldest first
  files       the net changes: path and status
  totals      files, added_lines and removed_lines
  omitted     path, run_id and reason (undone or no_net_change)
  conflicts   path, run_id and previous_run_id; any conflict exits 11
  warnings    the notes text output writes to stderr
`},
	"undo": undoResult,
	"redo": undoResult,
	"rewind": {Shape: "object: action, run_id, files, fork_event_id, conversation", Fields: `  action, run_id       "rewind", and the run whose files changed
  state, dry_run       applied/partial/undone, and true for --dry-run
  files, kept_count    restored/removed/recreated/kept files and conflict count
  fork_event_id        boundary event before the run, or null for the first run
  conversation         the created fork (id, name), or null on --dry-run/conflict
`},
	"status": {Shape: "object: conversation (id, model, usage, context, ...), or requests", Fields: `  conversation   null when no conversation is attached, otherwise:
    id, origin, name, work_dir, parent_id   the conversation; null when unset
    last_active_at_ms            last activity, in Unix milliseconds
    model, effort                the conversation's model and effort
    usage                        totals of the whole conversation
    last_run_id, last_run_usage  the latest run and its usage, null before
                                 the first run
    instructions                 path, scope and state (unchanged, changed,
                                 missing or unreadable) of captured AGENTS.md
                                 files, without their text
    context                      estimated context window use, breakdown, and
                                 retained files or instructions when requested
    conversation_start           key, value and flag of each setting that a flag
                                 chose when the conversation started
    subagents                    model and effort that a flag chose for new
                                 subagents, or null
    sandbox                      the shell sandbox a prompt from here gets
    undo                         run_id and file_count of the run uio undo
                                 restores next, or null
  --requests returns instead:
    requests                     one per model request of the conversation and
                                 its subagents: usage, cache_read_share,
                                 cache_miss_reason, rebuild_cause and timing
  --refresh returns instead:
    conversation_id, refreshed, instructions (path, scope, state)
` + usageFields},
	"list": {Shape: "object: conversations, or runs with --active", Fields: `  conversations   id, origin, name, work_dir, parent_id, last_active_at_ms
                  origin is shell, new, fork or subagent; parent_id links forks and subagents.
  --active returns instead:
  runs            conversation_id, name, run_id, root_run_id, model, elapsed_ms,
                  owner (live or unknown), phase (provider, tool or unknown),
                  settled_requests. name and root_run_id can be null.
`},
	"continue": conversationReference,
	"name":     conversationReference,
	"clear":    conversationReference,
	"fork":     conversationReference,
	"restore":  conversationReference,
	"delete": {Shape: "object: conversation, purged, wal_pending, ...", Fields: conversationReference.Fields + `  purged          true after --purge
  wal_pending     true when another uio was reading and removed text is still
                  in the write-ahead log until a later prompt or cleanup
  snapshot_cache  after --purge: kept, dropped and taken_at_ms (or null)
  usage_requests  after --purge: accounting rows remaining for this project
  next_command    after --purge: shortest command to remove the rest, or null
`},
	"last": {Shape: "object: conversation_id, run_id, response, output", Fields: `  conversation_id  the selected conversation, including for inherited answers
  run_id           the successful run that supplied the answer
  response         the model's final answer as text
  output           the validated JSON value, or null without --schema
`},
	"history": {Shape: "object: events, requests or conversations", Fields: `  history              events: event_id, conversation_id, run_id, kind,
                       call_id, payload
  paged history        events (event_id, run_id, conversation_id, kind, text,
                       status), has_more and last_event_id
  history --reasoning  requests: turn, step, reasoning, usage
  history --runs       conversations: id, name, runs (model, status, cause,
                       steps, usage, duration_ms, checks, answer_preview, ...)
Event payloads differ by kind; run_finished holds a failed run's error.
` + usageFields},
	"usage": {Shape: "object: by, since, rows, total", Fields: `  rows        one per period, model or project: label, start, end, requests
              and usage
  total       with --by, the same over every row; otherwise null
  usage cache object: reasons, total; one group per cache_miss_reason and
              rebuild_cause with requests and usage
` + usageFields},
	"search": {Shape: "object: matches, total, next_cursor", Fields: `  matches     one page (default 20): conversation (id, name, work_dir, origin,
              parent_id, last_active_at_ms), role (user, assistant, command or
              name), event_id, excerpt (before, match, after) and forks
  total       total matching conversations (or matching events with -c REF)
  next_cursor cursor for --after on the next page, or null after the final page
  agent search: matches (conversation_id, run_id, event_id, role, excerpt)
                and next_cursor, null after the final page. No global total.
`},
	"cleanup": {
		Shape: "object: conversations, kept, bytes_before, bytes_after, ...",
		Fields: "  conversations  IDs purged, or that would be with --dry-run\n  attachments    shell attachments removed\n" +
			"  deferred       large groups left for an explicit cleanup\n  kept           counts of old conversations kept, by reason\n" +
			"  bytes_before, bytes_after  database size\n  wal_pending    true when the file shrinks only after other readers finish\n" +
			"  usage_requests  request records of purged conversations removed\n" +
			"  schedule        with --dry-run, each surviving conversation's eligible_at_ms\n                  and kept_by; null without --dry-run\n",
	},
	"models": {Shape: "object: models (model, default, efforts, ...)", Fields: `  models   one per model:
    model              PROVIDER/MODEL
    default            true for the configured model
    efforts            accepted effort levels; null when unknown
    context_window     tokens; null when unknown
    capability_record  true when uio knows the model's limits
    evidence           source, field_sources and observed_at of the record
    preview            true for the gemini and chatgpt providers, whose
                       behavior may still change between releases
models refresh prints status (installed, partial or failed) and providers,
each with provider, status, and reason and message when it failed.
`},
	"settings": {Shape: "object: settings, derived, user_config, project_config, ...", Fields: `  selection                   preview, or pinned for a conversation
  user_config, project_config path and whether it exists
  global_folder, global_skills
  conversation_id             the conversation -c names, or null
  settings                    one entry per key: key, type, applies_to,
                              effective_value, source, configured, summary,
                              allowed_values, ...
  derived                     what a run would derive: model record, prices,
                              output ceiling, subagent choice
  snapshot                    a conversation's stored settings, or null
`},
	"doctor": {Shape: "object: status, checks, routing, credentials, global_paths, ...", Fields: `  status          ok, warning or failed
  checks          id, status, reason and message of each check
  routing         how this shell is recognized
  data_path, global_paths   the folders in use and their state
  storage         deferred conversations and crowded snapshot stores, or null
  project         the located project and its AGENTS.md
  oiu             whether oiu's discovery file was found and its endpoint
  credentials     which providers' key variables are set, and the sign-in
  commands        the commands the model is told about and where they are
`},
	"trust":   {Shape: "object: directories; trust remove: directory, trusted", Fields: "  directories   the trusted directories\n  directory     with remove: the directory that is no longer trusted\n"},
	"login":   authResult,
	"logout":  authResult,
	"version": {Shape: "object: version, revision, target, go, sqlite, ...", Fields: "  version, revision, target, go, sqlite, database_schema, renderer and\n  tool_schema, always all of them\n"},
}

// authResult is the JSON of login and logout.
var authResult = jsonResult{Shape: "object: provider, signed_in, account", Fields: "  provider    chatgpt\n  signed_in   true after login, false after logout\n  account     the signed-in email address, or null\n"}

// jsonTopic is the text of "uio help json", listing the commands that accept --json in alphabetical order.
func jsonTopic() string {
	names := make([]string, 0, len(jsonResults))
	for name := range jsonResults {
		names = append(names, name)
	}
	sort.Strings(names)
	var builder strings.Builder
	builder.WriteString(`JSON output

--json prints one JSON object on stdout; progress and errors stay on stderr.
Every object starts with schema_version. Every field is always present: null
when unknown or unset, [] for an empty list. New fields can appear, so ignore
fields you do not know. Read the exit code as well (uio help exit-codes).

Commands that accept --json (prompt is uio "PROMPT" --json):
`)
	for _, name := range names {
		fmt.Fprintf(&builder, "  %-9s %s\n", name, jsonResults[name].Shape)
	}
	builder.WriteString("\nRun \"uio help json COMMAND\" for one command's fields, for example:\n  uio help json prompt\n")
	return builder.String()
}

// findTopic looks up a help topic by name.
func findTopic(name string) *helpTopic {
	for index := range helpTopics {
		if helpTopics[index].Name == name {
			return &helpTopics[index]
		}
	}
	return nil
}

// topicSection is the "Topics" part of the overview, generated so a new topic is listed without editing the overview.
func topicSection() string {
	names := make([]string, 0, len(helpTopics))
	for _, topic := range helpTopics {
		names = append(names, topic.Name)
	}
	return "Topics (uio help TOPIC): " + strings.Join(names, ", ") + "\n"
}
