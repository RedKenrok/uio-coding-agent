package usecase

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/measure"
	"github.com/RedKenrok/uio-coding-agent/internal/mediafile"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/schema"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
)

// fitMedia prepares image and PDF attachments for the run's model before anything is recorded. It refuses them when the model does not read that kind of file, because the endpoint would reject the request or drop the file without saying so. Otherwise it shrinks each image to the size the model reads, when shrink is set, and refuses a file that is still over the providers' limits. This happens here rather than when the file is read, because only the resolved model knows its resize rule.
func fitMedia(attachments []store.Attachment, plan models.RunPlan, shrink bool) error {
	for _, attachment := range attachments {
		if attachment.Media == nil {
			continue
		}
		name := attachment.Name
		if attachment.Media.IsDocument() && plan.Capability.PDFInput != "supported" {
			return exitcode.With(core.ExitUsage, fmt.Errorf("%s is a PDF, and %s does not read PDFs (pdf_input is %s). "+
				"Pick a model that does, send the text alone with pdftotext %s - | uio ..., or set it with: uio settings set 'models.\"%s\".pdf_input' supported", name, plan.Model, valueOr(plan.Capability.PDFInput, "unknown"), name, plan.Model))
		}
		if !attachment.Media.IsDocument() && plan.Capability.ImageInput != "supported" {
			return exitcode.With(core.ExitUsage, fmt.Errorf("%s is an image, and %s does not read images (image_input is %s). Pick a model that does, or set it with: uio settings set 'models.\"%s\".image_input' supported", name, plan.Model, valueOr(plan.Capability.ImageInput, "unknown"), plan.Model))
		}
		fitted, err := mediafile.Fit(*attachment.Media, mediafile.RuleNamed(plan.Capability.ImageResize), shrink)
		if err != nil {
			return exitcode.With(core.ExitUsage, fmt.Errorf("%s cannot be read as an image: %w", name, err))
		}
		if err = mediafile.Check(fitted, name); err != nil {
			return exitcode.With(core.ExitUsage, err)
		}
		*attachment.Media = fitted
	}
	return nil
}

// prepareTurn resolves the run's settings, the working directory and trust, and the message text, all before anything is recorded.
func prepareTurn(ctx context.Context, dependencies Dependencies, request PromptRequest, run core.Run) (turn, error) {
	conversation, parent := request.Conversation, dependencies.Parent
	currentDirectory, err := os.Getwd()
	if err != nil {
		return turn{}, exitcode.With(core.ExitFailure, err)
	}
	// A shell names its folder by the links it went through. The conversation keeps the folder itself, so a link on the way to it later means that the folder was replaced.
	if currentDirectory, err = filepath.EvalSymlinks(currentDirectory); err != nil {
		return turn{}, exitcode.With(core.ExitFailure, err)
	}
	prepared, err := prepareRun(ctx, dependencies, request.Overrides, conversation, run)
	if err != nil {
		return turn{}, err
	}
	if err = checkFrozenTools(ctx, dependencies.Store, prepared.admission.Run, conversation.ID); err != nil {
		return turn{}, err
	}
	if err = fitMedia(request.Attachments, prepared.plan, prepared.catalog.Tools.ShrinkImages); err != nil {
		return turn{}, err
	}
	catalog := prepared.catalog
	catalog.Model, catalog.Effort = prepared.plan.Model, prepared.effort
	if parent != nil {
		if !parent.Tools {
			catalog.Mark("tools.enabled", "root_run", parent.Run)
		}
		if parent.MaxSteps > 0 && catalog.Limits.MaxSteps == parent.MaxSteps {
			catalog.Mark("limits.max_steps", "root_run", parent.Run)
		}
		if catalog.Limits.TokenBudget == parent.Budget {
			catalog.Mark("limits.max_tokens", "root_run", parent.Run)
		}
	}
	local := &store.LocalSettings{RunID: run.ID, ProjectPath: catalog.ProjectPath, ModelScope: "selected"}
	if request.Snapshot != nil {
		local.Captured = request.Snapshot.Captured
	}
	local.Effective, local.Origins = catalog.RuntimeSnapshot(catalog.Model)
	local.RootRunID = prepared.admission.RootRunID
	currentTurn := turn{prepared: prepared, catalog: catalog, message: store.Message{LocalSettings: local, Instruction: request.Text, Text: request.Text, Attachments: request.Attachments, Cwd: currentDirectory}}
	if err = currentTurn.keepChoices(request, parent != nil); err != nil {
		return turn{}, exitcode.With(core.ExitUsage, err)
	}
	if len(request.Attachments) > 0 {
		contents := make([]string, 0, len(request.Attachments))
		for _, attachment := range request.Attachments {
			contents = append(contents, attachment.Name, attachment.Text)
		}
		currentTurn.message.AttachmentBoundary = projection.NewBoundary(contents)
	}
	if request.Retry != nil {
		currentTurn.message.RetryOf = request.Retry.source.RunID
	}
	if err = checkReach(dependencies, valueOr(conversation.WorkDir, currentDirectory)); err != nil {
		return turn{}, err
	}
	if err = checkPinned(dependencies, conversation, catalog.Sandbox.WritePaths); err != nil {
		return turn{}, err
	}
	if conversation.WorkDir == "" {
		err = currentTurn.discover(ctx, dependencies, request.Trust)
	} else {
		var movedFork bool
		movedFork, err = dependencies.Store.MovedFork(ctx, conversation.ID)
		if err != nil {
			return turn{}, exitcode.With(core.ExitFailure, err)
		}
		// A fork with --here of a conversation without messages has a pinned folder but no frozen prompt, so its first prompt starts it like any new conversation.
		frozen, _, frozenErr := dependencies.Store.FrozenTools(ctx, conversation.ID)
		if frozenErr != nil {
			return turn{}, exitcode.With(core.ExitFailure, frozenErr)
		}
		if movedFork || frozen == 0 {
			currentTurn.movedFork = movedFork
			err = currentTurn.discoverPinned(ctx, dependencies, request, currentDirectory)
		} else {
			err = continueIn(ctx, dependencies, request, catalog.Loaded, currentDirectory)
			if err == nil && catalog.Tools.Enabled {
				err = currentTurn.discoverGrantedTools(ctx, dependencies, request)
			}
		}
	}
	if err != nil {
		return turn{}, err
	}
	if err = currentTurn.requestSkill(ctx, dependencies, request.Text, conversation); err != nil {
		return turn{}, err
	}
	if request.Schema != nil {
		if err = currentTurn.requireSchema(ctx, dependencies.Store, conversation.ID, request.Schema); err != nil {
			return turn{}, exitcode.With(core.ExitFailure, err)
		}
	}
	// The shell sandbox keeps commands inside the project, which is what a coding agent is expected to do, so only a run without it gets a warning. The warning is shown once, so a run that does not need it or cannot show it (no tools, the sandbox on, or quiet output) must not use up that single display.
	if !catalog.Tools.Enabled || catalog.Sandbox.Enabled || catalog.Quiet() {
		return currentTurn, nil
	}
	if notice, err := dependencies.Store.Notice(ctx); err != nil {
		return turn{}, exitcode.With(core.ExitFailure, err)
	} else if notice {
		_ = dependencies.Presentation.Line(output.Warning, "uio: The shell sandbox is off, so Bash runs with your permissions, including files and network. Use --tools=off to disable execution.")
	}
	return currentTurn, nil
}

// discover pins a new conversation to the working directory: it reads the project's instructions and skills, asks for trust before tools run there, and captures what it found so later turns use the same context.
func (currentTurn *turn) discover(ctx context.Context, dependencies Dependencies, trust bool) error {
	catalog, currentDirectory := currentTurn.catalog, currentTurn.message.Cwd
	if catalog.Discovery == nil {
		return exitcode.With(core.ExitFailure, errors.New("instruction path selection is missing"))
	}
	if err := checkLocated(dependencies, *catalog.Discovery); err != nil {
		return err
	}
	discoveryDone := measure.Begin(ctx, "discovery")
	discovered, err := session.DiscoverSelected(currentDirectory, *catalog.Discovery, filepath.Dir(catalog.Path), catalog.Tools.Enabled, catalog.Limits.Instructions, catalog.Limits.Skills, catalog.Hints(), catalog.Sandbox.Hidden())
	discoveryDone()
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	if err := trustDirectory(ctx, dependencies, trust, catalog.Loaded, currentDirectory, &discovered); err != nil {
		return err
	}
	if catalog.Tools.Enabled && dependencies.Parent == nil && !snapshot.Available() {
		_ = dependencies.Presentation.Line(output.Warning, "uio: git is not installed, so uio undo cannot restore the files a run changes.")
	}
	for _, warning := range discovered.Warnings {
		// A refused instruction or skill file is shown always, because the user would otherwise not know why the agent ignores it.
		if strings.Contains(warning, "truncated") || strings.Contains(warning, "refused") || catalog.Verbose() {
			_ = dependencies.Presentation.Line(output.Warning, "uio: "+warning)
		}
	}
	currentTurn.initial = &discovered
	if currentTurn.message.LocalSettings.Captured, err = EncodeCaptured(discovered); err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	currentTurn.message.Skills = append(discovered.Skills, discovered.ManualSkills...)
	return nil
}

// keepChoices records what the later prompts of the conversation take over. The flags of the first stored prompt become its start values. Every later prompt repeats those, whatever its own flags are, and a retry never sets any. A subagent starts no subagents, so it keeps no choice for them.
func (currentTurn *turn) keepChoices(request PromptRequest, subagent bool) error {
	carried, local := currentTurn.prepared.carried, currentTurn.message.LocalSettings
	local.Start = carried.Start
	if !carried.Started && request.Retry == nil {
		var err error
		if local.Start, currentTurn.secretFlags, err = request.Overrides.StartValues(); err != nil {
			return err
		}
	}
	if !subagent {
		local.Subagents = keptSubagents(carried.Subagents, request.Overrides)
	}
	return nil
}

// discoverPinned checks that a fork moved with --here still points to an existing folder matching any implicit invocation, then discovers instructions, skills and trust in that folder for the first prompt of the fork.
func (currentTurn *turn) discoverPinned(ctx context.Context, dependencies Dependencies, request PromptRequest, currentDirectory string) error {
	workingDirectory := request.Conversation.WorkDir
	info, err := os.Stat(workingDirectory)
	if err != nil || !info.IsDir() {
		return exitcode.With(core.ExitFailure, fmt.Errorf("working directory %s is missing; use uio clear", workingDirectory))
	}
	if dependencies.Parent == nil && request.Implicit && workingDirectory != currentDirectory {
		pinned, current := projectLocation(workingDirectory), projectLocation(currentDirectory)
		if !current.InProject(pinned.Boundary) {
			return exitcode.With(core.ExitUsage, &exitcode.Caused{Cause: ProjectMismatch, Err: fmt.Errorf("this conversation works in %s, and you are in %s; start one here with uio --new, move it here with uio fork --here, pick one with -c REF, or detach with uio clear", pinned.Boundary, current.Boundary)})
		}
	}
	currentTurn.message.Cwd = workingDirectory
	return currentTurn.discover(ctx, dependencies, request.Trust)
}

// discoverGrantedTools discovers skills and executable hints when a conversation that started with --tools=off enables tools for the first time, keeping the original captured instruction files intact so the cached prompt prefix stays unchanged.
func (currentTurn *turn) discoverGrantedTools(ctx context.Context, dependencies Dependencies, request PromptRequest) error {
	hadTools, err := dependencies.Store.HadTools(ctx, request.Conversation.ID)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	if hadTools {
		return nil
	}
	workingDirectory := request.Conversation.WorkDir
	paths, err := discovery.Locate(workingDirectory)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	if err = checkLocated(dependencies, paths); err != nil {
		return err
	}
	catalog := currentTurn.catalog
	discovered, err := session.DiscoverSelected(workingDirectory, paths, filepath.Dir(catalog.Path), true, catalog.Limits.Instructions, catalog.Limits.Skills, catalog.Hints(), catalog.Sandbox.Hidden())
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	currentTurn.grantedDiscovery = &discovered
	currentTurn.message.Skills = append(discovered.Skills, discovered.ManualSkills...)
	if request.Snapshot != nil && len(request.Snapshot.Captured) > 0 {
		var captured session.Context
		if unmarshalErr := json.Unmarshal(request.Snapshot.Captured, &captured); unmarshalErr == nil {
			captured.Commands = discovered.Commands
			captured.SkillsPath = discovered.SkillsPath
			captured.GlobalSkillsPath = discovered.GlobalSkillsPath
			if encoded, encodeErr := EncodeCaptured(captured); encodeErr == nil {
				currentTurn.message.LocalSettings.Captured = encoded
			}
		}
	}
	return nil
}

// checkReach refuses a folder whose project lies outside what the sandboxed command that started this process can change. The folder of a subagent was allowed when it started, but a command can put a link in its place since then, and uio runs outside the sandbox and would follow it.
func checkReach(dependencies Dependencies, directory string) error {
	if dependencies.Reach == nil {
		return nil
	}
	// A missing folder is reported later, with advice on what to do.
	if root, err := sandbox.ProjectRoot(directory); err == nil && !sandbox.Inside(root, dependencies.Reach) {
		return outsideReach(directory, root)
	}
	return nil
}

// checkLocated is checkReach for the project that discovery found. Instructions and project skills are read only when they lie in that resolved folder, so a link that appears later cannot add a file of another project.
func checkLocated(dependencies Dependencies, paths discovery.Paths) error {
	if dependencies.Reach == nil || sandbox.Inside(paths.Boundary, dependencies.Reach) {
		return nil
	}
	return outsideReach(paths.Start, paths.Boundary)
}

// outsideReach is the refusal of a project that the commands of the run cannot change.
func outsideReach(directory, root string) error {
	return exitcode.With(core.ExitRefused, fmt.Errorf("working directory %s belongs to %s, which this run's commands cannot change; %s", directory, root, AgentRestart))
}

// OtherProjects lists the folders where commands of any run could have placed links: the recorded ones and the projects of all stored conversations, which also cover the runs from before folders were recorded. Without the list nothing can be said about a link, so a failure counts every folder as one of them.
func OtherProjects(conversationStore *store.Store) func() []string {
	return func() []string {
		directories, err := conversationStore.WorkDirectories(context.Background())
		folders, folderErr := conversationStore.SandboxFolders(context.Background())
		if err != nil || folderErr != nil {
			return []string{string(filepath.Separator)}
		}
		return append(sandbox.ProjectRoots(directories), folders...)
	}
}

// checkPinned refuses the stored folder of a conversation when it passes through a link that commands can change, in a project or in one of the writePaths of the settings. A command could have moved the folder aside and put the link there, so the prompt would work in another project.
func checkPinned(dependencies Dependencies, conversation store.Conversation, writePaths []string) error {
	if conversation.WorkDir == "" {
		return nil
	}
	link := sandbox.ChangeableLink(conversation.WorkDir, func() []string { return append(OtherProjects(dependencies.Store)(), expandAll(writePaths)...) })
	if link == "" {
		return nil
	}
	advice := "go to the folder it should work in and move it there with uio fork --here, or start a new one with uio --new"
	if dependencies.Parent != nil {
		advice = AgentRestart
	}
	return exitcode.With(core.ExitRefused, fmt.Errorf("working directory %s passes through the link %s, which commands can change; %s", conversation.WorkDir, link, advice))
}

// continueIn checks that a continued conversation's pinned directory still exists and is trusted. An agent continues a subagent, which it cannot clear, so it only gets a note when it is elsewhere and its advice is to start another one.
func continueIn(ctx context.Context, dependencies Dependencies, request PromptRequest, loaded config.Loaded, currentDirectory string) error {
	workingDirectory := request.Conversation.WorkDir
	agent := dependencies.Parent != nil
	info, err := os.Stat(workingDirectory)
	if err != nil || !info.IsDir() {
		if agent {
			return exitcode.With(core.ExitFailure, fmt.Errorf("working directory %s is missing; %s", workingDirectory, AgentRestart))
		}
		return exitcode.With(core.ExitFailure, fmt.Errorf("working directory %s is missing; use uio clear", workingDirectory))
	}
	if !agent && request.Implicit && workingDirectory != currentDirectory {
		pinned, current := projectLocation(workingDirectory), projectLocation(currentDirectory)
		// A warning alone would go unseen in quiet output or a script, and the run would then read and change the wrong project, so the prompt is refused before trust is asked or anything is sent.
		if !current.InProject(pinned.Boundary) {
			return exitcode.With(core.ExitUsage, &exitcode.Caused{Cause: ProjectMismatch, Err: fmt.Errorf("this conversation works in %s, and you are in %s; start one here with uio --new, move it here with uio fork --here, pick one with -c REF, or detach with uio clear", pinned.Boundary, current.Boundary)})
		}
	}
	if err := trustDirectory(ctx, dependencies, request.Trust, loaded, workingDirectory, nil); err != nil {
		return err
	}
	if agent && !session.Within(workingDirectory, currentDirectory) {
		_ = dependencies.Presentation.Line(output.Metadata, fmt.Sprintf("uio: this subagent works in %s; %s.", workingDirectory, AgentElsewhere))
	}
	return nil
}

// ProjectMismatch is the stable cause of a prompt refused because the shell is in another project than the attached conversation.
const ProjectMismatch = "conversation.project_mismatch"

// projectLocation falls back to the known directory so an unreadable Git marker cannot block a continued prompt just to display a warning.
func projectLocation(directory string) discovery.Paths {
	paths, err := discovery.Project(directory)
	if err != nil {
		return discovery.Paths{Boundary: directory}
	}
	return paths
}

// trustDirectory confirms Bash access to the directory when tools will run, and the project settings file whenever the run loaded one, because that file also chooses models and limits for runs without tools.
func trustDirectory(ctx context.Context, dependencies Dependencies, trust bool, loaded config.Loaded, directory string, discovered *session.Context) error {
	settingsPath, settingsHash := loaded.ProjectPath, loaded.ProjectHash
	if settingsPath == "" {
		settingsPath, settingsHash = loaded.CommandsPath, loaded.CommandsHash
	}
	request := trustRequest{
		Directory:    directory,
		Tools:        loaded.Tools.Enabled,
		SettingsPath: settingsPath,
		SettingsHash: settingsHash,
		Discovery:    discovered,
		Loosened:     append(loaded.LoosenedSandbox(), loaded.ProjectChecks()...),
		Sandboxed:    loaded.Sandbox.Enabled,
		Delegated:    dependencies.Reach != nil,
	}
	if err := confirm(ctx, dependencies.Store, dependencies.Presentation, request, trust); err != nil {
		if ctx.Err() != nil {
			return exitcode.With(core.InterruptExit(), err)
		}
		return exitcode.With(core.ExitUntrusted, &exitcode.Caused{Cause: "trust.required", Err: err})
	}
	return nil
}

// requestSkill adds the instructions of a skill the prompt text invokes with /skill:NAME.
func (currentTurn *turn) requestSkill(ctx context.Context, dependencies Dependencies, text string, conversation store.Conversation) error {
	name, requested := session.SkillRequest(text)
	if !requested {
		return nil
	}
	if !currentTurn.catalog.Tools.Enabled {
		return exitcode.With(core.ExitUsage, errors.New("explicit skills require tools; add --tools, or enable tools in the settings"))
	}
	skillCatalog := currentTurn.message.Skills
	if currentTurn.discovered() == nil {
		var err error
		if skillCatalog, err = dependencies.Store.SkillCatalog(ctx, conversation.ID); err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
	}
	note, err := prompt.SkillInvocation(name, skillCatalog, dependencies.Parent != nil)
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	currentTurn.message.Text += "\n\n" + note
	return nil
}

// requireSchema makes the run's final answer match parsed. A model whose record says it accepts the protocol's structured output field gets the schema in every request, unless that field would cost the conversation its warm prompt cache (see schemaCacheLoss). Any other model reads it at the end of the user message, which keeps it in the durable history like the rest of the request.
func (currentTurn *turn) requireSchema(ctx context.Context, conversationStore *store.Store, conversation string, parsed *schema.Schema) error {
	currentTurn.schema = parsed
	prepared := &currentTurn.prepared
	prepared.admission.Schema = parsed.Canonical()
	inMessage := "\n\n" + SchemaInstruction + "\n" + string(parsed.Canonical())
	if prepared.plan.Capability.StructuredOutput == "native" {
		hash := sha256.Sum256(parsed.Canonical())
		outputSchema := hex.EncodeToString(hash[:])
		warm, err := conversationStore.WarmHistory(ctx, conversation, prepared.admission)
		if err != nil {
			return err
		}
		schemaTokens := int64(tokens.Count(tokens.Family(prepared.plan.Capability.Tokenizer), inMessage))
		currentTurn.keptCache = schemaCacheLoss(warm, prepared.plan.Capability, prepared.admission.Cache, outputSchema, schemaTokens, time.Now().UnixMilli())
		if currentTurn.keptCache == 0 {
			prepared.schema = parsed.Canonical()
			prepared.admission.OutputSchema = outputSchema
			return nil
		}
	}
	currentTurn.message.Text += inMessage
	return nil
}

// schemaFallbackMargin is how many times the schema text the warm history must cost, after its cache discount, before a native model reads its schema from the message. The native field makes the provider read the whole history at full price once. The message form costs the schema text once, and one more request when an answer does not match, which the field rules out. The margin keeps the field unless the cache it gives up is clearly worth more.
const schemaFallbackMargin = 10

// defaultCacheDiscount is the share of the input price that a cache read saves, for a record without prices. Every provider uio ships records for charges at most a tenth of the input price for a read.
const defaultCacheDiscount = 0.9

// unknownCacheLifetimeMS is the cache lifetime assumed for a record without one, such as the ChatGPT subscription's. It is the shortest lifetime a provider documents, so a run gives up the enforced schema field only while the cache is most likely still there.
const unknownCacheLifetimeMS = 5 * 60 * 1000

// schemaCacheLoss returns the tokens of warm history that the native schema field would make the provider read again uncached, or 0 when the field costs the conversation nothing worth keeping. That is the case when there is no earlier request on the same model and endpoint, when it sent the same schema field, when its cache has expired, when it is shorter than the provider caches, or when the history is small next to the schema text.
func schemaCacheLoss(warm *store.WarmHistory, capability config.Capability, policy core.CachePolicy, outputSchema string, schemaTokens, nowMS int64) int64 {
	if warm == nil || warm.OutputSchema == outputSchema || warm.Input < policy.MinTokens {
		return 0
	}
	lifetime := policy.LifetimeMS
	if lifetime <= 0 {
		lifetime = unknownCacheLifetimeMS
	}
	if nowMS-warm.StartedAtMS > lifetime {
		return 0
	}
	discount := defaultCacheDiscount
	if capability.InputPrice != nil && capability.CachePrice != nil && *capability.InputPrice > 0 {
		discount = 1 - *capability.CachePrice / *capability.InputPrice
	}
	if float64(warm.Input)*discount <= schemaFallbackMargin*float64(schemaTokens) {
		return 0
	}
	return warm.Input
}

// SchemaInstruction precedes the schema in the user message of a model without native structured output. It limits the rule to the final answer, because the run may still run commands and comment on them before it answers.
const SchemaInstruction = "When you give your final answer, write only one JSON value that matches this JSON Schema, without Markdown fences or any other text. Messages before the final answer, such as notes alongside commands, are not constrained."

// structuredMode names how the run's schema reaches the model, for verbose output.
func structuredMode(currentTurn turn) string {
	if len(currentTurn.prepared.schema) > 0 {
		return "native (the protocol's structured output field)"
	}
	if currentTurn.keptCache > 0 {
		return fmt.Sprintf("prompt (the schema is added to the message, so the provider can still read %d tokens of history from its prompt cache)", currentTurn.keptCache)
	}
	return "prompt (the schema is added to the message)"
}
