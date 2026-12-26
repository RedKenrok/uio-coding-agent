package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// configFile reports a settings file's location and whether it exists yet, because uio creates the files on the first write.
type configFile struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
}

// settingsView is what "uio settings" shows, in its JSON form. The text form prints the same entries.
type settingsView struct {
	GlobalFolder             string               `json:"global_folder"`
	GlobalSkills             string               `json:"global_skills"`
	Discovery                *discovery.Paths     `json:"discovery"`
	Selection                string               `json:"selection"`
	UserConfig               configFile           `json:"user_config"`
	ProjectConfig            configFile           `json:"project_config"`
	ConversationID           *string              `json:"conversation_id"`
	Settings                 []config.Entry       `json:"settings"`
	Derived                  map[string]any       `json:"derived"`
	Snapshot                 *store.LocalSettings `json:"snapshot"`
	PinnedSandboxDifferences []string             `json:"pinned_sandbox_differences,omitempty"`
}

// inspected is the conversation whose settings are shown, and the project file it uses.
type inspected struct {
	conversation *store.Conversation
	snapshot     *store.LocalSettings
	historical   *store.SubagentChoice
	// project is the selected project settings file; empty when there is none.
	project            string
	paths              *discovery.Paths
	selection          string
	workingDirectory   string
	pinnedSandboxDiffs []string
}

// handleSettings shows the settings a run would use, or writes one setting to the user or project file.
func handleSettings(invocation *invocation) error {
	options := &invocation.options
	target, err := inspectSettingsTarget(invocation)
	if err != nil {
		return err
	}
	catalog, err := withCatalog(config.LoadProject(target.project))
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	if wholeCatalog(*options) {
		if err := catalog.LoadAllModels(); err != nil {
			return exitcode.With(core.ExitUsage, err)
		}
	}
	invocation.presentation.Configure(catalog.Output.Theme, invocation.parent == nil && !options.JSON)
	for _, warning := range catalog.Warnings {
		_ = invocation.presentation.Line(output.Warning, "uio: "+warning)
	}
	if options.SettingsKey != "" {
		parts, err := config.ParseKey(options.SettingsKey)
		if err != nil {
			return exitcode.With(core.ExitUsage, err)
		}
		options.SettingsKey = config.Key(parts)
	}
	for index, pair := range options.SettingsPairs {
		parts, err := config.ParseKey(pair[0])
		if err != nil {
			return exitcode.With(core.ExitUsage, err)
		}
		options.SettingsPairs[index][0] = config.Key(parts)
	}
	if options.SettingsOperation == "set" || options.SettingsOperation == "unset" || options.SettingsOperation == "add" || options.SettingsOperation == "remove" {
		if catalog, err = writeSetting(invocation, catalog, &target); err != nil {
			return err
		}
	}
	// Apply the first message's pinned sandbox settings before CLI overrides so uio settings shows what runs in this conversation and reports when the file differs.
	if target.conversation != nil && target.snapshot != nil {
		firstSnapshot, err := invocation.store.FirstSettingsSnapshot(invocation.ctx, target.conversation.ID)
		if err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
		if firstSnapshot != nil {
			target.pinnedSandboxDiffs = catalog.ApplyPinnedSandbox(firstSnapshot.PinnedSandbox())
		}
	}
	if err = catalog.Override(options.Overrides); err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	if conversation := target.conversation; conversation != nil {
		model, effort, err := invocation.store.Choice(invocation.ctx, conversation.ID)
		if err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
		parent := invocation.parent
		if conversation.Origin != "subagent" {
			parent = nil
		}
		usecase.PrimaryChoice(&catalog.Loaded, options.Overrides, model, effort, conversation.ID, parent)
	}
	if invocation.parent != nil {
		usecase.RootRestrictions(&catalog.Loaded, options.Overrides.Verbosity != "", invocation.parent)
	}
	view, err := settingsReport(invocation, catalog, target)
	if err != nil {
		return err
	}
	return renderSettings(invocation, catalog, target, view)
}

// inspectSettingsTarget selects the conversation to describe: the one -c names or, inside an agent's Bash tool, the agent's own. Its pinned snapshot decides the project file; otherwise the working directory does.
func inspectSettingsTarget(invocation *invocation) (inspected, error) {
	ctx, options, parent := invocation.ctx, &invocation.options, invocation.parent
	target := inspected{selection: "preview"}
	var err error
	if target.workingDirectory, err = os.Getwd(); err != nil {
		return target, exitcode.With(core.ExitFailure, err)
	}
	if invocation.store != nil && (options.Conversation != "" || parent != nil) {
		scope := ""
		if parent != nil {
			scope = parent.Scope
			if options.Conversation == "" {
				options.Conversation = parent.Conversation
			}
		}
		conversation, err := invocation.store.Inspect(ctx, invocation.route, options.Conversation, scope)
		if err != nil {
			code := core.ExitUsage
			if parent != nil {
				code = core.ExitRefused
			}
			if errors.Is(err, store.ErrNotFound) {
				err = fmt.Errorf("conversation %q was not found", options.Conversation)
			}
			return target, exitcode.With(code, err)
		}
		target.conversation, target.workingDirectory = &conversation, conversation.WorkDir
		if target.snapshot, err = invocation.store.SettingsSnapshot(ctx, conversation.ID); err != nil {
			return target, exitcode.With(core.ExitFailure, err)
		}
		if pinned := target.snapshot; pinned != nil {
			// A child's choice for new subagents is its root's; a primary run recorded its own.
			run := pinned.RunID
			if pinned.RootRunID != "" {
				run = pinned.RootRunID
			}
			if target.historical, err = invocation.store.HistoricalChoice(ctx, run); err != nil {
				return target, exitcode.With(core.ExitFailure, err)
			}
		}
	}
	if target.snapshot != nil {
		target.project, target.selection = target.snapshot.ProjectPath, "pinned"
	} else if target.conversation == nil || target.conversation.WorkDir != "" {
		selected, err := discovery.Locate(target.workingDirectory)
		if err != nil {
			return target, exitcode.With(core.ExitUsage, err)
		}
		target.paths = &selected
		if target.project, err = config.ProjectPaths(selected); err != nil {
			return target, exitcode.With(core.ExitUsage, err)
		}
	}
	return target, nil
}

// settingsLocks is the folder for the lock files of settings writes: uio's folder in the user's cache. A lock beside a project's settings file would show up in the repository, and the data folder holds the database, which a settings write does not create. Without a cache folder the lock goes beside the file.
func settingsLocks() string {
	cache, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(cache, "uio")
}

// writeSetting edits the user or project file under its lock and returns the settings reloaded from the result.
func writeSetting(invocation *invocation, catalog models.Catalog, target *inspected) (models.Catalog, error) {
	options := invocation.options
	preview := catalog
	if err := preview.Override(options.Overrides); err != nil {
		return catalog, exitcode.With(core.ExitUsage, err)
	}
	// Command-line overrides apply to this invocation's own output too.
	invocation.presentation.Configure(preview.Output.Theme, invocation.parent == nil && !options.JSON)
	path := catalog.Path
	if options.SettingsScope == "project" {
		if target.conversation != nil && target.conversation.WorkDir == "" {
			return catalog, exitcode.With(core.ExitUsage, errors.New("conversation has no pinned working directory; send its first message before editing project settings"))
		}
		path = target.project
		if path == "" {
			path = filepath.Join(target.workingDirectory, ".agents", "uio.toml")
		}
	}
	_ = invocation.presentation.Line(output.Metadata, "uio: settings target "+path)
	var changed bool
	var err error
	if options.SettingsOperation == "add" || options.SettingsOperation == "remove" {
		fallback := currentListItems(catalog, options.SettingsKey)
		changed, err = config.EditListItem(path, settingsLocks(), options.SettingsKey, options.SettingsValue, options.SettingsOperation == "add", fallback, catalog.EditValidator(path, target.project, models.CheckChoices))
	} else {
		changes := []config.Change{{Key: options.SettingsKey}}
		if options.SettingsOperation == "set" {
			changes = changes[:0]
			// A key given more than once lists one item per value, in the order given.
			var keys []string
			values := map[string][]string{}
			for _, pair := range options.SettingsPairs {
				if _, seen := values[pair[0]]; !seen {
					keys = append(keys, pair[0])
				}
				values[pair[0]] = append(values[pair[0]], pair[1])
			}
			for _, key := range keys {
				encoded, encodeErr := config.EncodeValues(key, values[key])
				if encodeErr != nil {
					return catalog, exitcode.With(core.ExitUsage, encodeErr)
				}
				changes = append(changes, config.Change{Key: key, Literal: &encoded})
			}
		}
		changed, err = config.EditMany(path, settingsLocks(), changes, catalog.EditValidator(path, target.project, models.CheckChoices))
	}
	if err != nil {
		return catalog, exitcode.With(core.ExitUsage, err)
	}
	if changed && path != catalog.Path && target.project == "" {
		if target.snapshot == nil {
			target.project = path
		} else {
			_ = invocation.presentation.Line(output.Metadata, "uio: this conversation remains pinned to no project file. Its checks and hooks apply from the next prompt; create a new conversation for its other settings.")
		}
	}
	reloaded, err := withCatalog(config.LoadProject(target.project))
	if err != nil {
		return catalog, exitcode.With(core.ExitUsage, err)
	}
	if wholeCatalog(options) {
		if err := reloaded.LoadAllModels(); err != nil {
			return catalog, exitcode.With(core.ExitUsage, err)
		}
	}
	if changed {
		_ = invocation.presentation.Line(output.Metadata, "uio: saved "+path)
	} else {
		_ = invocation.presentation.Line(output.Metadata, "uio: unchanged "+path)
	}
	return reloaded, nil
}

// currentListItems returns the effective items of a list setting as TOML-compatible values ([]any of string or int64), used as the starting list when "settings add" or "settings remove" touches a key not yet present in the target file.
func currentListItems(catalog models.Catalog, key string) []any {
	for _, entry := range models.Registry(catalog) {
		if entry.Key != key {
			continue
		}
		switch typed := entry.Effective.(type) {
		case []string:
			items := make([]any, 0, len(typed))
			for _, value := range typed {
				items = append(items, value)
			}
			return items
		case []int:
			items := make([]any, 0, len(typed))
			for _, value := range typed {
				items = append(items, int64(value))
			}
			return items
		}
		break
	}
	return nil
}

// settingsReport builds the view that both the JSON and the text form show.
func settingsReport(invocation *invocation, catalog models.Catalog, target inspected) (settingsView, error) {
	options, parent := invocation.options, invocation.parent
	entries := models.Registry(catalog)
	if parent != nil && parent.Model != "" {
		for index := range entries {
			entry := &entries[index]
			switch entry.Key {
			case "subagents.model":
				entry.Effective = parent.Model
			case "subagents.effort":
				entry.Effective = parent.Effort
			default:
				continue
			}
			entry.Source = core.SettingOrigin{Kind: "root_run", Key: entry.Key, Detail: parent.Run}
		}
	}
	derived, err := derivedSettings(catalog, parent, target.historical)
	if err != nil {
		return settingsView{}, err
	}
	snapshot := target.snapshot
	folder := filepath.Dir(catalog.Path)
	view := settingsView{
		GlobalFolder:             folder,
		GlobalSkills:             filepath.Join(folder, "skills"),
		Discovery:                target.paths,
		Selection:                target.selection,
		UserConfig:               configFile{catalog.Path, exists(catalog.Path)},
		ProjectConfig:            configFile{target.project, exists(target.project)},
		Settings:                 nil,
		Derived:                  derived,
		Snapshot:                 snapshot,
		PinnedSandboxDifferences: target.pinnedSandboxDiffs,
	}
	if target.conversation != nil {
		view.ConversationID = &target.conversation.ID
	}
	selected := selectedKeys(options)
	for _, entry := range entries {
		if len(selected) > 0 && slices.Contains(selected, entry.Key) || len(selected) == 0 && (options.All || !catalogKey(entry.Key)) {
			view.Settings = append(view.Settings, entry)
		}
	}
	for _, key := range selected {
		if slices.ContainsFunc(view.Settings, func(entry config.Entry) bool { return entry.Key == key }) {
			continue
		}
		// Every field of an existing record is listed, so a field without an entry belongs to a record that does not exist yet. It is still described, so a user can learn a field before creating the record with it.
		parts, err := config.ParseKey(key)
		if err != nil {
			return view, exitcode.With(core.ExitUsage, err)
		}
		entry, ok := config.RecordField(parts)
		if !ok {
			return view, exitcode.With(core.ExitUsage, fmt.Errorf("unknown setting %s; run \"uio settings describe --all\" to list every key", key))
		}
		entry.RecordMissing = true
		entry.Source = core.SettingOrigin{Kind: "builtin", Key: key}
		view.Settings = append(view.Settings, entry)
	}
	return view, nil
}

// selectedKeys names the keys a settings command shows on their own: every key a write changed, or the key of get. No key selects the whole listing.
func selectedKeys(options cli.Options) []string {
	if len(options.SettingsPairs) > 0 {
		keys := make([]string, 0, len(options.SettingsPairs))
		for _, pair := range options.SettingsPairs {
			if !slices.Contains(keys, pair[0]) {
				keys = append(keys, pair[0])
			}
		}
		return keys
	}
	if options.SettingsKey != "" {
		return []string{options.SettingsKey}
	}
	return nil
}

// derivedSettings adds what a run would derive from the settings: the plan's values, the starting choice for new subagents and, for a child, the deadline it shares with its root run.
func derivedSettings(catalog models.Catalog, parent *store.Parent, historical *store.SubagentChoice) (map[string]any, error) {
	plan, err := catalog.Plan(catalog.Model, catalog.Effort)
	if err != nil {
		return nil, exitcode.With(core.ExitUsage, err)
	}
	derived := catalog.Derived(plan)
	childModel, childEffort, err := catalog.SubagentChoice(plan.Model, catalog.Effort)
	if parent != nil {
		derived["root_deadline_ms"] = parent.Deadline
		// Rounded up, so a root with any time left never reads as zero seconds.
		derived["remaining_root_seconds"] = max(int64(0), (time.Until(time.UnixMilli(parent.Deadline)).Milliseconds()+999)/1000)
		derived["root_run_id"] = parent.Run
		if parent.Model != "" {
			childModel, childEffort, err = parent.Model, parent.Effort, nil
		}
	}
	if err != nil {
		return nil, exitcode.With(core.ExitUsage, err)
	}
	if historical != nil {
		derived["historical_subagent_model"], derived["historical_subagent_effort"] = historical.Model, historical.Effort
	}
	derived["subagent_model"], derived["subagent_effort"] = childModel, childEffort
	return derived, nil
}

// renderSettings prints the view as JSON or text, and after a write names the settings that a higher-priority source still overrides.
func renderSettings(invocation *invocation, catalog models.Catalog, target inspected, view settingsView) error {
	options := invocation.options
	if options.SettingsOperation == "set" || options.SettingsOperation == "unset" {
		scope := "user_config"
		if options.SettingsScope == "project" {
			scope = "project_config"
		}
		for _, entry := range view.Settings {
			if entry.Source.Kind != scope && entry.Source.Kind != "builtin" && entry.Source.Kind != "derived" {
				_ = invocation.presentation.Line(output.Metadata, "uio: "+entry.Key+" is still overridden by "+sourceLabel(entry.Source))
			}
		}
	}
	return invocation.reporter().Write(view, func() error {
		if options.Describe {
			describeSettings(invocation.presentation, view.Settings, options.All)
			return nil
		}
		if options.SettingsKey == "" {
			invocation.presentation.Println("User settings: " + fileLabel(catalog.Path))
			invocation.presentation.Println("Project settings: " + fileLabel(target.project))
			if len(view.PinnedSandboxDifferences) > 0 {
				invocation.presentation.Println("Sandbox pinned: " + strings.Join(view.PinnedSandboxDifferences, ", ") + " (differs from the settings file; pinned by the first message)")
			}
			invocation.presentation.Println("")
		}
		for _, entry := range view.Settings {
			printSetting(invocation.presentation, entry, options.SettingsOperation == "get")
		}
		if options.SettingsKey == "" && !options.All {
			invocation.presentation.Println("")
			invocation.presentation.Println("\"uio settings describe\" says what each setting does and \"uio settings get KEY\"")
			invocation.presentation.Println("explains one. Provider and model records are hidden; \"uio settings --all\"")
			invocation.presentation.Println("shows them.")
		}
		return nil
	})
}

// describeSettings prints every everyday setting grouped by the first part of its key, each with its value and what it does on one line, so a user can find a key by its purpose without knowing its name. withRecords adds the fields of provider and model records, which apply to any record name.
func describeSettings(presentation *output.Presentation, entries []config.Entry, withRecords bool) {
	groups := map[string][][]string{}
	var names []string
	for _, entry := range entries {
		if catalogKey(entry.Key) {
			continue
		}
		group, _, nested := strings.Cut(entry.Key, ".")
		if !nested {
			group = ""
		}
		if _, seen := groups[group]; !seen {
			names = append(names, group)
		}
		groups[group] = append(groups[group], []string{"  " + entry.Key + " = " + valueLabel(entry.Effective), entry.Summary})
	}
	sort.Strings(names)
	presentation.Println("Settings by area, with their current values. \"uio settings get KEY\" explains one;")
	presentation.Println("\"uio settings\" shows where each value comes from.")
	for _, group := range names {
		title := group + ":"
		if group == "" {
			title = "Top level:"
		}
		presentation.Println("")
		presentation.Println(title)
		for _, line := range report.Table(groups[group]) {
			presentation.Println(line)
		}
	}
	if !withRecords {
		presentation.Println("")
		presentation.Println("\"uio settings describe --all\" adds the fields of provider and model records.")
		return
	}
	for _, kind := range []struct{ prefix, title string }{{"providers.", "Provider fields (NAME is the provider, such as local):"}, {"models.", "Model fields (NAME is PROVIDER/MODEL, quoted: 'models.\"local/qwen3\".context_window'):"}} {
		var rows [][]string
		for _, entry := range config.RecordFields() {
			if strings.HasPrefix(entry.Key, kind.prefix) {
				rows = append(rows, []string{"  " + entry.Key, entry.Summary})
			}
		}
		presentation.Println("")
		presentation.Println(kind.title)
		for _, line := range report.Table(rows) {
			presentation.Println(line)
		}
	}
}

// printSetting writes one "key = value" line. A single requested key also gets what the setting does, its default, choices, bounds and unit, so the CLI answers what a value may be without the reference at hand.
func printSetting(presentation *output.Presentation, entry config.Entry, detailed bool) {
	line := entry.Key + " = " + valueLabel(entry.Effective)
	if entry.Source.Kind != "builtin" && entry.Source.Kind != "derived" {
		line += "  (" + sourceLabel(entry.Source) + ")"
	}
	presentation.Println(line)
	if !detailed {
		return
	}
	if entry.Summary != "" {
		presentation.Println("  " + entry.Summary)
	}
	// Derived settings have no built-in value of their own; their source names what they inherit instead.
	if entry.Source.Kind == "derived" {
		presentation.Println("  default: " + entry.Source.Detail)
	} else if builtin, ok := entry.Configured["builtin"]; ok && builtin != nil {
		presentation.Println("  default: " + valueLabel(builtin))
	}
	if bounds := boundsLabel(entry); bounds != "" {
		presentation.Println("  " + bounds)
	}
	if len(entry.Allowed) > 0 {
		choices := make([]string, len(entry.Allowed))
		for index, choice := range entry.Allowed {
			choices[index] = valueLabel(choice)
		}
		presentation.Println("  choices: " + strings.Join(choices, ", "))
	}
	if entry.Unit != "" {
		presentation.Println("  unit: " + entry.Unit)
	}
	if entry.Details != "" {
		presentation.Println("  " + entry.Details)
	}
	if entry.RecordMissing {
		parts, _ := config.ParseKey(entry.Key)
		presentation.Println("  " + config.Key(parts[:2]) + " does not exist yet; setting its fields creates it.")
	}
	presentation.Println("  example: " + settingExample(entry))
}

// settingExamples are values of keys whose type alone does not suggest a valid value, keyed by the full key of a setting or the field name of a record.
var settingExamples = map[string]string{
	"model":                         "openai/gpt-6-sol",
	"subagents.model":               "openai/gpt-6-sol",
	"tools.executable_hints":        "git,gh",
	"sandbox.allow_localhost_ports": "5432,6379",
	"sandbox.pass_env":              "VIRTUAL_ENV,NODE_OPTIONS",
	"base_url":                      "http://localhost:8000/v1",
	"api_key_env":                   "LOCAL_SERVER_KEY",
	"api_key_command":               "security find-generic-password -s openai -w",
	"extends":                       "openai/gpt-6-sol",
	"replay_fields":                 "reasoning_details",
	"context_window":                "32768",
	"max_output_tokens":             "8192",
	"efforts":                       "low,medium,high",
	"effort_map":                    "low=low,high=high",
}

// settingExample is a "uio settings set" line for the entry with a valid value of its type, so the value syntax of lists and maps is visible where it is used.
func settingExample(entry config.Entry) string {
	parts, _ := config.ParseKey(entry.Key)
	value, known := settingExamples[entry.Key]
	if !known && len(parts) > 2 && catalogKey(entry.Key) {
		value, known = settingExamples[parts[len(parts)-1]]
	}
	if !known {
		value = exampleOfType(entry)
	}
	return "uio settings set " + shellWord(entry.Key) + " " + shellWord(value)
}

// exampleOfType picks a value from the entry's choices, bounds or type: a choice other than the current one, the opposite of a boolean, or the current number.
func exampleOfType(entry config.Entry) string {
	for _, choice := range entry.Allowed {
		if choice != "" && choice != entry.Effective {
			return choice
		}
	}
	switch entry.Type {
	case "boolean":
		if current, ok := entry.Effective.(bool); ok && current {
			return "false"
		}
		return "true"
	case "integer":
		switch current := entry.Effective.(type) {
		case int, int64:
			return fmt.Sprint(current)
		}
		if entry.Minimum != nil && *entry.Minimum > 0 {
			return fmt.Sprint(*entry.Minimum)
		}
		return "1"
	case "number":
		return "0.5"
	case "array":
		return "first,second"
	case "map":
		return "name=value"
	}
	if current, ok := entry.Effective.(string); ok && current != "" {
		return current
	}
	return "VALUE"
}

// shellWord quotes text for a POSIX shell when it holds anything other than characters that are safe unquoted, so a printed example can be pasted as it is.
func shellWord(text string) string {
	if text != "" && strings.Trim(text, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._/:=,+-@%") == "" {
		return text
	}
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// catalogKey reports whether a key belongs to the provider and model records. They describe endpoints and pricing that uio ships with or downloads, are rarely edited by hand, and "uio models" summarizes them, so they would bury the everyday settings if listed by default.
func catalogKey(key string) bool {
	return strings.HasPrefix(key, "models.") || strings.HasPrefix(key, "providers.")
}

// wholeCatalog reports whether the command shows model records, which are the only settings that need every downloaded record read; other output resolves the few models it names.
func wholeCatalog(options cli.Options) bool {
	if options.All {
		return true
	}
	for _, key := range append(selectedKeys(options), options.SettingsKey) {
		if parts, err := config.ParseKey(key); err == nil && parts[0] == "models" {
			return true
		}
	}
	return false
}

// fileLabel words the location of a settings file, and whether it has been created.
func fileLabel(path string) string {
	if path == "" {
		return "none"
	}
	if !exists(path) {
		return path + " (not created)"
	}
	return path
}

// sourceLabel words where a setting's value came from, for the text listing.
func sourceLabel(origin core.SettingOrigin) string {
	switch origin.Kind {
	case "user_config":
		return "user"
	case "project_config":
		return "project"
	case "environment":
		return "environment " + origin.Detail
	case "flag":
		return "flag " + origin.Detail
	case "conversation":
		return "this conversation"
	case "pinned":
		return "pinned"
	case "root_run":
		return "parent run"
	case "provider":
		return "provider list"
	case "oiu_discovery":
		return "oiu discovery"
	case "extends":
		if origin.Detail != "" {
			return "extends " + origin.Detail
		}
		return "extends"
	}
	return origin.Kind
}

// valueLabel words a setting's value for the text listing, so empty and unset values stay visible.
func valueLabel(value any) string {
	switch typed := value.(type) {
	case nil:
		return "unset"
	case string:
		if typed == "" {
			return `""`
		}
		return typed
	case []string:
		if len(typed) == 0 {
			return "none"
		}
		return strings.Join(typed, ",")
	case []int:
		if len(typed) == 0 {
			return "none"
		}
		parts := make([]string, len(typed))
		for index, item := range typed {
			parts[index] = fmt.Sprint(item)
		}
		return strings.Join(parts, ",")
	case []any:
		if len(typed) == 0 {
			return "none"
		}
		parts := make([]string, len(typed))
		for index, item := range typed {
			parts[index] = fmt.Sprint(item)
		}
		return strings.Join(parts, ",")
	}
	return fmt.Sprint(value)
}

// boundsLabel describes the integers a setting accepts. config.MaxLimit is a storage ceiling rather than a meaningful choice, so a range ending there reads as a minimum.
func boundsLabel(entry config.Entry) string {
	switch {
	case entry.Minimum == nil:
		return ""
	case entry.Maximum == nil || *entry.Maximum == config.MaxLimit:
		return fmt.Sprintf("minimum: %d", *entry.Minimum)
	}
	return fmt.Sprintf("range: %d to %d", *entry.Minimum, *entry.Maximum)
}
