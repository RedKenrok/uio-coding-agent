// Package doctor gathers the facts behind "uio doctor": shell routing, the data and settings locations, provider keys, the commands Bash needs and what the sandbox enforces on this system. It reads and probes but never changes anything, so it can diagnose a broken setup.
package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaiauth"
	"github.com/RedKenrok/uio-coding-agent/internal/retention"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// Check is one named finding of "uio doctor". Reason is a stable code that scripts can match, and Remedy is the message that tells a person what to do about a warning or failure, null when there is nothing to do.
type Check struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Reason string `json:"reason"`
	Remedy string `json:"-"`
}

// MarshalJSON writes the check with its message as null when it has none, so every member is always present.
func (check Check) MarshalJSON() ([]byte, error) {
	type plain Check
	return json.Marshal(struct {
		plain
		Message *string `json:"message"`
	}{plain(check), optional(check.Remedy)})
}

// doctorPath describes what doctor found at one configured location, including whether the current process can read and search it.
type doctorPath struct {
	Path       string `json:"configured_path"`
	Resolved   string `json:"-"`
	State      string `json:"state"`
	Exists     *bool  `json:"exists"`
	Type       string `json:"-"`
	Readable   *bool  `json:"readable"`
	Searchable *bool  `json:"searchable"`
	Supported  bool   `json:"supported"`
}

// MarshalJSON writes the location with resolved_path and type as null when doctor could not determine them.
func (location doctorPath) MarshalJSON() ([]byte, error) {
	type plain doctorPath
	return json.Marshal(struct {
		plain
		Resolved *string `json:"resolved_path"`
		Type     *string `json:"type"`
	}{plain(location), optional(location.Resolved), optional(location.Type)})
}

// optional is a text value for JSON, or nil when it is empty, so an unknown value reads as null.
func optional(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// doctorRouting is the evidence for how this shell is matched to a conversation, with the key reduced to a digest so the report never prints it.
type doctorRouting struct {
	AutomaticReason      string             `json:"automatic_reason"`
	Automatic            string             `json:"automatic"`
	Mode                 string             `json:"effective_mode"`
	Owner                *procinfo.Identity `json:"owner"`
	OwnerName            string             `json:"-"`
	Digest               *string            `json:"key_digest"`
	ShellOverride        bool               `json:"shell_override"`
	ConversationOverride bool               `json:"conversation_override"`
	ParentOverride       bool               `json:"parent_override"`
	Nested               bool               `json:"nested_suspected"`
	RootValidated        bool               `json:"root_validated"`
	Ancestors            int                `json:"ancestor_probes"`
}

// MarshalJSON writes the routing evidence with owner_name as null when the owner's name is not known.
func (routing doctorRouting) MarshalJSON() ([]byte, error) {
	type plain doctorRouting
	return json.Marshal(struct {
		plain
		OwnerName *string `json:"owner_name"`
	}{plain(routing), optional(routing.OwnerName)})
}

// doctorCommand is one executable hint as doctor found it on PATH.
type doctorCommand struct {
	Name   string  `json:"name"`
	Found  bool    `json:"found"`
	Path   *string `json:"path"`
	Source string  `json:"source"`
}

// doctorCredential says whether the environment variable or command that supplies a provider's key is configured, without exposing the key.
type doctorCredential struct {
	KeyEnv     string `json:"api_key_env"`
	KeyCommand bool   `json:"api_key_command,omitempty"`
	Available  bool   `json:"available"`
}

// doctorModel reports the model and effort a new prompt would use, and why that model was chosen.
type doctorModel struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
	Reason string `json:"reason"`
}

// doctorOIU reports whether oiu's endpoint.json discovery file was found and which endpoint uio would use.
type doctorOIU struct {
	Path     string  `json:"path"`
	Found    bool    `json:"found"`
	Version  *int    `json:"version"`
	Endpoint *string `json:"endpoint"`
	Error    *string `json:"error,omitempty"`
}

// doctorStorage counts storage that automatic cleanup leaves to an explicit uio cleanup: large expired conversation groups and crowded file snapshot stores.
type doctorStorage struct {
	DeferredConversations int   `json:"deferred_conversations"`
	DeferredBytes         int64 `json:"deferred_bytes"`
	CrowdedSnapshotStores int   `json:"crowded_snapshot_stores"`
}

// Report is the whole result of "uio doctor", in its JSON form. The text form is derived from it.
type Report struct {
	Status      string              `json:"status"`
	Checks      []Check             `json:"checks"`
	Routing     doctorRouting       `json:"routing"`
	DataPath    string              `json:"data_path"`
	Storage     *doctorStorage      `json:"storage"`
	Commands    []doctorCommand     `json:"commands"`
	Project     *discovery.Paths    `json:"project"`
	Model       doctorModel         `json:"model"`
	OIU         doctorOIU           `json:"oiu"`
	Sandbox     sandbox.State       `json:"sandbox"`
	PathIssues  []sandbox.PathIssue `json:"path_issues,omitempty"`
	Credentials struct {
		SubscriptionSignIn bool                        `json:"subscription_sign_in"`
		Providers          map[string]doctorCredential `json:"providers"`
	} `json:"credentials"`
	Paths struct {
		Origin   string     `json:"origin"`
		Folder   doctorPath `json:"folder"`
		Settings doctorPath `json:"settings"`
		Skills   doctorPath `json:"skills"`
	} `json:"global_paths"`
}

// boolPointer returns a pointer to value, for the JSON fields that distinguish "false" from "not determined".
func boolPointer(value bool) *bool { return &value }

// probeDoctorPath describes the location at path. It uses real reads and child lookups because stat and mode bits cannot establish ACL access.
func probeDoctorPath(path string, directory bool) doctorPath {
	result := doctorPath{Path: path, State: "unresolved", Supported: true}
	if path == "" {
		return result
	}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			result.State = "missing"
			result.Exists = boolPointer(false)
		} else {
			result.State = "unreadable"
		}
		return result
	}
	result.Exists = boolPointer(true)
	if info.Mode()&os.ModeSymlink != 0 {
		result.Resolved, err = filepath.EvalSymlinks(path)
		if err != nil {
			result.State = "broken_link"
			return result
		}
	} else {
		result.Resolved = path
	}
	flags := unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC
	if directory {
		flags |= unix.O_DIRECTORY
	}
	descriptor, err := unix.Open(path, flags, 0)
	if err != nil {
		if errors.Is(err, unix.ENOTDIR) {
			result.State = "wrong_type"
		} else {
			result.State = "unreadable"
			result.Readable = boolPointer(false)
		}
		return result
	}
	handle := os.NewFile(uintptr(descriptor), path)
	defer func() { _ = handle.Close() }()
	info, err = handle.Stat()
	if err != nil {
		result.State = "unreadable"
		return result
	}
	if directory {
		result.Type = "directory"
		_, err = handle.ReadDir(1)
		result.Readable = boolPointer(err == nil || errors.Is(err, io.EOF))
		var stat unix.Stat_t
		err = unix.Fstatat(descriptor, ".", &stat, 0)
		result.Searchable = boolPointer(err == nil)
		if !*result.Readable || !*result.Searchable {
			result.State = "unreadable"
			return result
		}
	} else {
		if !info.Mode().IsRegular() {
			result.State = "wrong_type"
			return result
		}
		result.Type = "regular_file"
		result.Readable = boolPointer(true)
	}
	result.State = "accessible"
	return result
}

// Loader resolves loaded settings, or the error of loading them, into the model catalog a prompt would use. The app passes its own loader, which also shows each settings warning once per invocation.
type Loader func(config.Loaded, error) (models.Catalog, error)

// Collect reports on the routing evidence and data directory every invocation gathers; dataDirectory is empty when it could not be determined. load resolves the settings a prompt in the working directory would use.
func Collect(evidence procinfo.RoutingEvidence, routingError error, dataDirectory string, load Loader) Report {
	result := Report{Status: "ok"}
	routing := doctorRouting{
		AutomaticReason:      evidence.Reason,
		Automatic:            "unavailable",
		Mode:                 "isolated",
		Owner:                evidence.Shell,
		OwnerName:            evidence.OwnerName,
		Ancestors:            evidence.Ancestors,
		ShellOverride:        os.Getenv("UIO_SHELL_KEY") != "",
		ConversationOverride: os.Getenv("UIO_CONVERSATION") != "",
		ParentOverride:       os.Getenv("UIO_PARENT") != "",
		Nested:               evidence.Route.Agent,
	}
	check := Check{ID: "shell_continuity", Status: "ok", Reason: evidence.Reason}
	key := evidence.Route.Key
	if routingError != nil {
		routing.Automatic = "unverifiable"
		routing.Owner = nil
		routing.OwnerName = ""
		key = ""
	} else if routing.Owner != nil {
		routing.Automatic = "available"
		routing.Mode = "automatic"
	}
	if routing.ShellOverride {
		routing.Mode = "manual"
		key = os.Getenv("UIO_SHELL_KEY")
		check.Status = "warning"
		check.Reason = "manual_key"
		check.Remedy = "Keep the integration key constant within a conversation and different across independent sessions. The key is the identity: cleanup keeps its current and previous conversation however long the shell that set it lives."
	} else if routingError != nil || routing.Owner == nil {
		check.Status = "failed"
		check.Remedy = "Run from a supported shell or supply an integration-owned UIO_SHELL_KEY."
	}
	if key != "" {
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
		routing.Digest = &digest
	}
	if routing.ConversationOverride {
		routing.Mode = "conversation_override"
	}
	if routing.Nested {
		routing.Mode = "nested_unverified"
		check.Status = "warning"
		check.Reason = "nested_unverified"
		check.Remedy = "Root state was not validated. Run doctor directly from the human shell to check ordinary continuity."
	}
	result.Routing = routing
	result.Checks = append(result.Checks, check)
	folder, origin, pathError := discovery.GlobalFolder()
	result.Paths.Origin = origin
	result.Paths.Folder = probeDoctorPath(folder, true)
	if pathError == nil {
		result.Paths.Settings = probeDoctorPath(filepath.Join(folder, "config.toml"), false)
		result.Paths.Skills = probeDoctorPath(filepath.Join(folder, "skills"), true)
	} else {
		result.Paths.Settings = probeDoctorPath("", false)
		result.Paths.Skills = probeDoctorPath("", true)
	}
	for _, item := range []struct {
		id       string
		location doctorPath
	}{{"global_folder", result.Paths.Folder}, {"global_settings", result.Paths.Settings}, {"global_skills", result.Paths.Skills}} {
		check := Check{ID: item.id, Status: "ok", Reason: item.location.State}
		// Every global location is optional and uio creates the settings file on first write, so a fresh install without them is healthy.
		if item.location.State != "accessible" && item.location.State != "missing" {
			check.Status = "failed"
			check.Remedy = "Use an absolute global configuration path and ensure the existing location has the required type and read/traversal access."
		}
		result.Checks = append(result.Checks, check)
	}
	collectEnvironment(&result, dataDirectory, load)
	for _, check := range result.Checks {
		if check.Status == "failed" {
			result.Status = "failed"
			break
		}
		if check.Status == "warning" {
			result.Status = "warning"
		}
	}
	return result
}

// Text renders the report for a person: one short section per topic, with a problem line for each check that has a remedy.
func Text(report Report) string {
	var builder strings.Builder
	routing := report.Routing
	switch {
	case routing.Mode == "nested_unverified":
		builder.WriteString("Shell: running inside another uio run\n")
	case routing.Mode == "conversation_override":
		builder.WriteString("Shell: conversation fixed by UIO_CONVERSATION\n")
	case routing.Mode == "manual":
		builder.WriteString("Shell: identified by UIO_SHELL_KEY\n")
	case routing.Owner != nil:
		fmt.Fprintf(&builder, "Shell: %s (PID %d), conversations follow this shell\n", routing.OwnerName, routing.Owner.PID)
	default:
		builder.WriteString("Shell: not detected, each invocation starts a new conversation\n")
	}
	fmt.Fprintf(&builder, "Project: %s\n", projectLine(report.Project))
	fmt.Fprintf(&builder, "Configuration: %s\n", displayPath(report.Paths.Folder))
	fmt.Fprintf(&builder, "  config.toml: %s\n", pathState(report.Paths.Settings))
	fmt.Fprintf(&builder, "  skills: %s\n", pathState(report.Paths.Skills))
	fmt.Fprintf(&builder, "Data: %s\n", displayPath(doctorPath{Path: report.DataPath}))
	if report.Model.Model != "" {
		effort := report.Model.Effort
		if effort == "" {
			effort = "provider default"
		}
		fmt.Fprintf(&builder, "Model: %s (effort: %s; %s)\n", report.Model.Model, effort, report.Model.Reason)
	}
	if line := storageLine(report.Storage); line != "" {
		fmt.Fprintf(&builder, "Storage: %s\n", line)
	}
	builder.WriteString(credentialsSection(report))
	builder.WriteString(commandsSection(report))
	builder.WriteString(sandboxSection(report))
	for _, check := range report.Checks {
		if check.Remedy != "" && !commandCheckIDs[check.ID] {
			fmt.Fprintf(&builder, "Problem: %s\n", check.Remedy)
		}
	}
	return builder.String()
}

// displayPath quotes a path only when it holds characters that would otherwise corrupt the terminal, so ordinary paths stay easy to copy.
func displayPath(location doctorPath) string {
	text := location.Path
	if location.Resolved != "" && location.Resolved != location.Path {
		text += " -> " + location.Resolved
	}
	if quoted := strconv.Quote(text); quoted != `"`+text+`"` {
		return quoted
	}
	return text
}

// pathState words the state of a location for the text report.
func pathState(location doctorPath) string {
	switch location.State {
	case "accessible":
		if location.Resolved != "" && location.Resolved != location.Path {
			return "found at " + displayPath(doctorPath{Path: location.Resolved})
		}
		return "found"
	case "missing":
		return "not created"
	}
	return strings.ReplaceAll(location.State, "_", " ")
}

// collectEnvironment adds facts that explain where uio keeps data and which providers it can reach. They are informational: a missing key or project is normal and never fails doctor.
func collectEnvironment(result *Report, dataDirectory string, load Loader) {
	if dataDirectory != "" {
		result.DataPath = dataDirectory
		// Presence is checked without reading or refreshing secrets.
		result.Credentials.SubscriptionSignIn = openaiauth.HasCredentials(dataDirectory)
	}
	workingDirectory, err := os.Getwd()
	if err == nil {
		if paths, err := discovery.Locate(workingDirectory); err == nil {
			result.Project = &paths
		}
	} else {
		workingDirectory = ""
	}
	catalog := doctorSettings(workingDirectory, load)
	settings := catalog.Loaded
	result.Credentials.Providers = map[string]doctorCredential{}
	for name, endpoint := range settings.Providers {
		if endpoint.KeyCommand != "" {
			result.Credentials.Providers[name] = doctorCredential{KeyEnv: endpoint.KeyEnv, KeyCommand: true, Available: true}
		} else if endpoint.KeyEnv != "" {
			result.Credentials.Providers[name] = doctorCredential{KeyEnv: endpoint.KeyEnv, Available: os.Getenv(endpoint.KeyEnv) != ""}
		}
	}
	collectOIU(result, settings)
	chosenModel, modelReason, _ := config.ChooseDefaultModel(settings, result.Credentials.SubscriptionSignIn)
	if chosenModel == config.OIUProviderName+"/" {
		if listed := catalog.ListedModels(config.OIUProviderName); len(listed) > 0 {
			chosenModel = config.OIUProviderName + "/" + listed[0]
		} else {
			chosenModel = config.OIUProviderName + " (first listed model)"
		}
	}
	result.Model = doctorModel{Model: chosenModel, Effort: settings.Effort, Reason: modelReason}
	collectCommands(result, settings)
	collectSandbox(result, workingDirectory, dataDirectory, settings)
	collectStorage(result, dataDirectory, settings)
}

// collectOIU inspects oiu's endpoint.json discovery file and records whether it was found and which endpoint uio would use. A missing file is normal and passes; an unreadable file or unknown version fails unless the user overrode providers.oiu.base_url.
func collectOIU(result *Report, settings config.Loaded) {
	discovered := config.DiscoverOIU()
	info := doctorOIU{
		Path:  discovered.Path,
		Found: discovered.Found,
	}
	if discovered.Version != 0 {
		version := discovered.Version
		info.Version = &version
	}
	if endpoint, ok := settings.Providers[config.OIUProviderName]; ok && endpoint.URL != "" {
		urlValue := endpoint.URL
		info.Endpoint = &urlValue
	} else if discovered.Endpoint.URL != "" {
		urlValue := discovered.Endpoint.URL
		info.Endpoint = &urlValue
	}
	check := Check{ID: "oiu_discovery", Status: "ok", Reason: "missing"}
	switch {
	case discovered.Err != nil:
		errText := discovered.Err.Error()
		info.Error = &errText
		if settings.Present("providers." + config.OIUProviderName + ".base_url") {
			check.Reason = "overridden"
		} else {
			check.Status = "failed"
			check.Reason = "invalid"
			check.Remedy = errText
		}
	case discovered.Found:
		check.Reason = "found"
	}
	result.OIU = info
	result.Checks = append(result.Checks, check)
}

// collectStorage inspects deferred cleanup storage read-only without creating a database or opening storage from a nested agent process. A readable database with nothing waiting passes with reason "clean"; deferred conversations or crowded snapshot stores warn so the user knows to run uio cleanup.
func collectStorage(result *Report, dataDirectory string, loaded config.Loaded) {
	if result.Routing.Nested {
		result.Checks = append(result.Checks, Check{ID: "storage", Status: "ok", Reason: "skipped_nested"})
		return
	}
	if dataDirectory == "" {
		result.Checks = append(result.Checks, Check{ID: "storage", Status: "ok", Reason: "unavailable"})
		return
	}
	storage := doctorStorage{}
	for _, snapshots := range snapshot.Stores(dataDirectory) {
		if snapshots.Crowded() {
			storage.CrowdedSnapshotStores++
		}
	}
	databasePath := filepath.Join(dataDirectory, "uio.db")
	if _, err := os.Lstat(databasePath); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		conversationStore, err := store.OpenRead(ctx, dataDirectory, store.Options{})
		if err != nil {
			result.Checks = append(result.Checks, Check{ID: "storage", Status: "ok", Reason: "unavailable"})
			return
		}
		defer func() { _ = conversationStore.Close() }()
		initialized, err := conversationStore.Initialized(ctx)
		if err != nil || !initialized {
			result.Checks = append(result.Checks, Check{ID: "storage", Status: "ok", Reason: "unavailable"})
			return
		}
		maintenance, err := conversationStore.ReadOnlyMaintenance(ctx)
		if err != nil {
			result.Checks = append(result.Checks, Check{ID: "storage", Status: "ok", Reason: "unavailable"})
			return
		}
		defer func() { _ = maintenance.Close() }()
		policy := retention.Policy{InactiveHours: loaded.Retention.InactiveDays * 24, DeletedHours: loaded.Retention.DeletedDays * 24, Automatic: true}
		planned, err := retention.Collect(ctx, maintenance, procinfo.Alive, policy, true)
		if err != nil {
			result.Checks = append(result.Checks, Check{ID: "storage", Status: "ok", Reason: "unavailable"})
			return
		}
		storage.DeferredConversations = planned.Deferred
		storage.DeferredBytes = planned.DeferredBytes
	} else if !os.IsNotExist(err) {
		result.Checks = append(result.Checks, Check{ID: "storage", Status: "ok", Reason: "unavailable"})
		return
	}
	result.Storage = &storage
	check := Check{ID: "storage", Status: "ok", Reason: "clean"}
	if line := storageLine(result.Storage); line != "" {
		check.Status, check.Reason, check.Remedy = "warning", "cleanup_needed", line
	}
	result.Checks = append(result.Checks, check)
}

// storageLine describes deferred conversations and crowded snapshot stores that wait for uio cleanup, or returns "" when nothing waits.
func storageLine(storage *doctorStorage) string {
	if storage == nil {
		return ""
	}
	var waiting []string
	if count := storage.DeferredConversations; count > 0 {
		word := "conversations"
		if count == 1 {
			word = "conversation"
		}
		waiting = append(waiting, fmt.Sprintf("%d large %s (%s)", count, word, textutil.Size(storage.DeferredBytes)))
	}
	if count := storage.CrowdedSnapshotStores; count > 0 {
		word := "stores"
		if count == 1 {
			word = "store"
		}
		waiting = append(waiting, fmt.Sprintf("%d crowded file snapshot %s", count, word))
	}
	if len(waiting) == 0 {
		return ""
	}
	return strings.Join(waiting, " and ") + " wait for uio cleanup"
}

// collectSandbox checks the shell sandbox that a prompt from here would get, plus any PATH folders or shadowed commands that cannot run inside the sandbox. A sandbox that cannot run fails, because every tool call is then refused; rules the system cannot enforce are a warning, because the rest of the sandbox still runs.
func collectSandbox(result *Report, workingDirectory, dataDirectory string, loaded config.Loaded) {
	options := loaded.Sandbox.Options(workingDirectory, dataDirectory)
	if !result.Routing.Nested && dataDirectory != "" {
		options.OtherProjects = func() []string { return otherProjects(dataDirectory) }
	}
	result.Sandbox = sandbox.Describe(loaded.Sandbox.Enabled && loaded.Tools.Enabled, options)
	check := Check{ID: "shell_sandbox", Status: "ok", Reason: "off"}
	switch {
	case result.Sandbox.Problem != "":
		check.Status, check.Reason = "failed", "unavailable"
		check.Remedy = "The shell sandbox is on, but " + result.Sandbox.Problem + ", so tool calls are refused. To run commands without the sandbox at your own risk: uio settings set sandbox.enabled false"
	case len(result.Sandbox.Gaps) > 0:
		check.Status, check.Reason = "warning", "gaps"
	case result.Sandbox.Enabled:
		check.Reason = "enforced"
	}
	result.Checks = append(result.Checks, check)
	if !result.Sandbox.Enabled || result.Sandbox.Problem != "" {
		result.Checks = append(result.Checks, Check{ID: "sandbox_path", Status: "ok", Reason: "sandbox_off"})
		return
	}
	var hintedNames []string
	for _, hint := range loaded.Hints() {
		if hint.Source != config.HintProvided {
			hintedNames = append(hintedNames, hint.Name)
		}
	}
	result.PathIssues = sandbox.InspectPath(options, os.Getenv("PATH"), hintedNames)
	pathCheck := Check{ID: "sandbox_path", Status: "ok", Reason: "clean"}
	var lost []string
	for _, issue := range result.PathIssues {
		if issue.Kind == "command" && issue.Shadows == "" {
			lost = append(lost, formatPathIssue(issue))
		}
	}
	// Apps often add folders to PATH that the model never needs, so a dropped folder is only worth a warning when a command that uio checks is lost with it.
	if len(lost) > 0 {
		pathCheck.Status = "warning"
		pathCheck.Reason = "unreadable_path_entries"
		pathCheck.Remedy = "Commands that do not work inside the sandbox: " + strings.Join(lost, "; ") + ". Add their folders to sandbox.read_paths if the model needs them."
	} else if slices.ContainsFunc(result.PathIssues, func(issue sandbox.PathIssue) bool { return issue.Kind != "read_folder" }) {
		pathCheck.Reason = "entries_dropped"
	}
	result.Checks = append(result.Checks, pathCheck)
}

// otherProjects reads the folders that commands of other runs could change, read-only. Without a readable database there is nothing to compare with, which the storage check reports.
func otherProjects(dataDirectory string) []string {
	if _, err := os.Lstat(filepath.Join(dataDirectory, "uio.db")); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conversationStore, err := store.OpenRead(ctx, dataDirectory, store.Options{})
	if err != nil {
		return nil
	}
	defer func() { _ = conversationStore.Close() }()
	if initialized, err := conversationStore.Upgradable(ctx); err != nil || !initialized {
		return nil
	}
	return usecase.OtherProjects(conversationStore)()
}

// formatPathIssue names an unreadable PATH folder or command. Being outside the readable folders is the usual reason, so only a hidden file gets one.
func formatPathIssue(issue sandbox.PathIssue) string {
	text := displayPath(doctorPath{Path: issue.Path})
	if issue.Kind == "command" {
		text = issue.Name + " (" + text + ")"
	}
	if issue.Reason == "hidden" {
		text += ", hidden by sandbox.hidden_files"
	}
	return text
}

// sandboxSection is the sandbox line of the text report, with one line for each rule this system cannot enforce, each PATH folder that commands do not get, and each command that another one replaces because of that. A command without a replacement is a problem, which its check reports.
func sandboxSection(report Report) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "Sandbox: %s\n", report.Sandbox.Summary())
	for _, gap := range report.Sandbox.Gaps {
		fmt.Fprintf(&builder, "  not enforced here: %s\n", gap)
	}
	for _, issue := range report.PathIssues {
		if issue.Kind == "read_folder" {
			fmt.Fprintf(&builder, "  not readable: %s, because commands of a run could change the link %s in %s; when the link is yours, run uio cleanup --forget-folder with that folder\n", displayPath(doctorPath{Path: issue.Path}), displayPath(doctorPath{Path: issue.Link}), displayPath(doctorPath{Path: issue.Folder}))
		} else if issue.Kind != "command" {
			fmt.Fprintf(&builder, "  not on PATH: %s\n", formatPathIssue(issue))
		} else if issue.Shadows != "" {
			fmt.Fprintf(&builder, "  %s runs as %s instead of %s\n", issue.Name, displayPath(doctorPath{Path: issue.Shadows}), displayPath(doctorPath{Path: issue.Path}))
		}
	}
	return builder.String()
}

// doctorSettings loads the settings and catalog a prompt in directory would use. A broken settings file must not stop doctor, which is the tool for diagnosing it, so a broken project file falls back to the user settings and a broken user file to the built-in settings.
func doctorSettings(directory string, load Loader) models.Catalog {
	// Settings count as broken when their model tables are, as they do for a prompt, so the catalog is resolved too even though doctor reads only settings.
	catalog, err := models.Catalog{Loaded: config.Loaded{Settings: config.Defaults()}}, errors.New("no directory")
	if directory != "" {
		catalog, err = load(config.LoadDirectory(directory))
	}
	if err != nil {
		catalog, err = load(config.Load())
	}
	if err != nil {
		return models.Catalog{Loaded: config.Loaded{Settings: config.Defaults()}}
	}
	// UIO_TOOLS decides whether a prompt gets Bash at all. An invalid override variable stops a prompt but is not doctor's subject, so its error is ignored here.
	_ = catalog.Override(config.Overrides{})
	return catalog
}

// collectCommands checks the executable hints on doctor's own PATH. Bash inherits the invoking environment, so this is the PATH the model's commands get from this shell. Commands are only looked up, never run.
func collectCommands(result *Report, loaded config.Loaded) {
	result.Commands = []doctorCommand{}
	if !loaded.Tools.Enabled {
		result.Checks = append(result.Checks, Check{ID: "bash_commands", Status: "ok", Reason: "tools_disabled"})
		return
	}
	check := Check{ID: "bash_commands", Status: "ok", Reason: "found"}
	for _, hint := range loaded.Hints() {
		// A run links the provided commands, uio and apply_patch, to this binary itself, so they are available wherever uio runs and there is nothing to check.
		if hint.Source == config.HintProvided {
			continue
		}
		hinted := doctorCommand{Name: hint.Name, Source: hint.Source}
		if path, err := exec.LookPath(hint.Name); err == nil {
			hinted.Found, hinted.Path = true, &path
		} else if hint.Source == config.HintRequired {
			check.Status, check.Reason = "failed", "required_missing"
		} else if hint.Source != config.HintOptional {
			if check.Status == "ok" {
				check.Status, check.Reason = "warning", "missing"
			}
		}
		result.Commands = append(result.Commands, hinted)
	}
	switch check.Status {
	case "failed":
		check.Remedy = "Without bash the model cannot run any command."
	case "warning":
		check.Remedy = "The model will try to work around a missing command."
	}
	result.Checks = append(result.Checks, check)
}

// commandsSection counts the hinted commands found and lists the found and missing names alphabetically, so a name is easy to look up. The notes of the command checks follow the list instead of a separate Problem line, because they explain it.
func commandsSection(report Report) string {
	var builder strings.Builder
	var found, missing, notes []string
	for _, check := range report.Checks {
		if check.ID == "bash_commands" && check.Reason == "tools_disabled" {
			return "Bash commands: not checked, tools are disabled\n"
		}
		if commandCheckIDs[check.ID] && check.Remedy != "" {
			notes = append(notes, check.Remedy)
		}
	}
	for _, hinted := range report.Commands {
		if hinted.Found {
			found = append(found, hinted.Name)
		} else {
			missing = append(missing, hinted.Name)
		}
	}
	slices.Sort(found)
	slices.Sort(missing)
	fmt.Fprintf(&builder, "Bash commands: %d of %d recommended found\n", len(found), len(report.Commands))
	if len(found) > 0 {
		fmt.Fprintf(&builder, "  Found: %s\n", strings.Join(found, ", "))
	}
	if len(missing) > 0 {
		fmt.Fprintf(&builder, "  Missing: %s\n", strings.Join(missing, ", "))
	}
	for _, note := range notes {
		fmt.Fprintf(&builder, "  %s\n", note)
	}
	return builder.String()
}

// commandCheckIDs are the checks whose notes their own section prints instead of the trailing Problem lines.
var commandCheckIDs = map[string]bool{"bash_commands": true, "storage": true}

// providerLabels name the built-in providers the way their vendors write them; a configured provider is labeled with its own name.
var providerLabels = map[string]string{"anthropic": "Anthropic", "gemini": "Gemini", "openai": "OpenAI", "openrouter": "OpenRouter"}

// credentialsSection lists one line per provider key, alphabetically, with the variable to export, the ChatGPT sign-in that chatgpt uses, and the oiu discovery status.
func credentialsSection(report Report) string {
	signIn := "not signed in"
	if report.Credentials.SubscriptionSignIn {
		signIn = "signed in"
	}
	lines := []string{"ChatGPT: " + signIn, oiuCredentialLine(report.OIU)}
	for name, credential := range report.Credentials.Providers {
		label := providerLabels[name]
		if label == "" {
			label = name
		}
		state := "not set"
		if credential.Available {
			state = "set"
		}
		if credential.KeyCommand {
			lines = append(lines, fmt.Sprintf("%s key: configured (api_key_command)", label))
		} else {
			lines = append(lines, fmt.Sprintf("%s key: %s (%s)", label, state, credential.KeyEnv))
		}
	}
	slices.SortFunc(lines, func(first, second string) int {
		return strings.Compare(strings.ToLower(first), strings.ToLower(second))
	})
	return "Credentials:\n  " + strings.Join(lines, "\n  ") + "\n"
}

// oiuCredentialLine says whether uio found oiu. The JSON form holds the endpoint and the path of the discovery file, and a Problem line gives the reason for an invalid file.
func oiuCredentialLine(info doctorOIU) string {
	switch {
	case info.Error != nil && info.Endpoint == nil:
		return "oiu: invalid"
	case info.Found && info.Error == nil:
		return "oiu: found"
	case info.Endpoint != nil:
		return "oiu: configured"
	}
	return "oiu: not found"
}

// projectLine describes the project directory doctor found, and whether it has an instructions file.
func projectLine(paths *discovery.Paths) string {
	if paths == nil {
		return "unknown"
	}
	text := displayPath(doctorPath{Path: paths.Boundary})
	if paths.Kind != "" {
		text += " (" + paths.Kind + ")"
	}
	if paths.Agents == "" {
		return text + ", no AGENTS.md"
	}
	return text + ", instructions " + filepath.Base(paths.Agents)
}
