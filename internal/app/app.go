package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/applypatch"
	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/delegate"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/gocache"
	"github.com/RedKenrok/uio-coding-agent/internal/measure"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/packagecache"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/fake"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// invocation carries what one invocation has resolved so far. runPresented fills the process facts every command shares; a command's prepare step adds settings and storage.
type invocation struct {
	// presentation writes all command output. Main creates it before the arguments are parsed, so even a usage error is reported the way every other diagnostic is.
	presentation *output.Presentation
	ctx          context.Context
	catalog      models.Catalog
	store        *store.Store
	routing      procinfo.RoutingEvidence
	route        procinfo.Route
	parent       *store.Parent
	options      cli.Options
	commands     []command
	// dataDirectory holds the database and the downloaded model catalog.
	dataDirectory string
	// startedAt is when the invocation began, which verbose output measures local preparation from.
	startedAt time.Time
	snapshot  *store.LocalSettings
	// routeError and dataDirectoryError are kept rather than returned, because doctor reports them and help works without a data directory.
	routeError         error
	dataDirectoryError error
	// conversationFromEnvironment marks a reference that came from UIO_CONVERSATION rather than -c, which a child prompt ignores.
	conversationFromEnvironment bool
	// pause is resolved once per process; see testPause.
	pause core.PauseFunc
}

// dependencies hands a use case what this invocation has opened.
func (invocation *invocation) dependencies() usecase.Dependencies {
	dependencies := usecase.Dependencies{Store: invocation.store, Catalog: invocation.catalog, Presentation: invocation.presentation, Parent: invocation.parent, Reach: delegatedInputs.reach, DataDirectory: invocation.dataDirectory, Pause: invocation.pause, JSON: invocation.options.JSON, Stream: invocation.presentation.Stream(), FakeProvider: fakeProvider}
	withTestHooks(&dependencies)
	return dependencies
}

// fakeProvider answers the fake/echo model without a network. It ships in release builds, because the release smoke test, the Homebrew formula test and the benchmarks run a release binary through it without an API key.
func fakeProvider(options transport.Options, instruction string) core.Provider {
	return &fake.Provider{Options: options, Instruction: instruction}
}

// reporter writes a command's result as JSON with --json and as text otherwise.
func (invocation *invocation) reporter() report.Reporter {
	reporter := report.Reporter{Store: invocation.store, Presentation: invocation.presentation, JSON: invocation.options.JSON, Subscription: invocation.catalog.Subscription}
	// Only conversation reports share the inspection scope and page budget. Settings and catalog output have separate contracts.
	switch invocation.options.Command {
	case "status", "list", "history", "last", "usage", "search", "agent":
		reporter.Parent = invocation.parent
	}
	return reporter
}

// Main translates command errors at the process boundary so handlers can be tested without exiting.
func Main(arguments []string) (code int) {
	if helper := internalHelper(arguments); helper != nil {
		return helper()
	}
	// Inside the shell sandbox uio cannot open its database or reach the provider, so the command runs outside, started by the supervisor of the Bash call.
	if descriptor, err := strconv.Atoi(os.Getenv(delegate.Variable)); err == nil {
		return delegate.Forward(descriptor, arguments, os.Stdin, os.Stdout, os.Stderr)
	}
	releaseDelegated := consumeDelegatedInputs()
	defer releaseDelegated()
	// The profile starts first so its setup stays out of the spans that the recorder times.
	stopProfile := measure.StartProfile()
	recorder := measure.FromEnvironment()
	defer func() {
		stopProfile()
		recorder.Close(code)
	}()
	hold := testPause()
	// Until a command has loaded its settings the user's theme is unknown, so output stays undecorated. A broken theme setting therefore cannot style its own error.
	presentation := output.NewPresentation("plain", os.Stdout, os.Stderr, true)
	err := runPresented(arguments, presentation, recorder, hold)
	if err == nil && presentation.OutputErr() != nil {
		err = exitcode.With(core.ExitFailure, presentation.OutputErr())
	}
	if err == nil {
		return core.ExitSuccess
	}
	code = core.ExitFailure
	failure := err
	var exitError *exitcode.Error
	if errors.As(err, &exitError) {
		code = exitError.Code
		failure = exitError.Err
	}
	if failure != nil {
		_ = presentation.Line(output.Error, "uio: "+diagnostic(failure))
	}
	message := ""
	if failure != nil {
		message = diagnostic(failure)
	}
	cause, conversationID, runID := classifyError(code, failure)
	// A failure before the run finished, such as a refusal before admission, ends the stream with an error record, so a consumer always finds one terminal record. It has a run ID only when the run was admitted or when a busy error names the active run.
	if stream := presentation.Stream(); stream != nil && !stream.Finished() {
		fields := map[string]any{
			"run_started": stream.HasRun(),
			"exit_code":   code,
			"cause":       cause,
			"message":     message,
		}
		if conversationID != nil {
			fields["conversation_id"] = *conversationID
		}
		if runID != nil && !stream.HasRun() {
			fields["run_id"] = *runID
		}
		_ = stream.Finish("error", fields)
		return code
	}
	// In --json mode, emit one structured error object on stdout when a command fails before writing any JSON result.
	if jsonMode, _ := wantsJSONMode(arguments); jsonMode && !presentation.StdoutWritten() {
		payload := struct {
			RunStarted     bool    `json:"run_started"`
			ExitCode       int     `json:"exit_code"`
			Cause          string  `json:"cause"`
			Message        string  `json:"message"`
			ConversationID *string `json:"conversation_id"`
			RunID          *string `json:"run_id"`
		}{
			RunStarted:     false,
			ExitCode:       code,
			Cause:          cause,
			Message:        message,
			ConversationID: conversationID,
			RunID:          runID,
		}
		if encoded, encodeErr := report.Versioned(payload); encodeErr == nil {
			_ = presentation.Print(string(encoded) + "\n")
		}
	}
	return code
}

// wantsJSONMode inspects arguments before "--" to tell whether the caller asked for --json or --json-stream, even if parsing failed on an unknown flag.
func wantsJSONMode(arguments []string) (jsonMode, streamMode bool) {
	before, _, _ := cutArguments(arguments)
	streamMode = slices.Contains(before, "--json-stream")
	jsonMode = slices.Contains(before, "--json") && !streamMode
	return jsonMode, streamMode
}

// classifyError maps a pre-run failure to a stable cause code and optional conflicting conversation and run IDs.
func classifyError(code int, failure error) (string, *string, *string) {
	var busy *store.BusyError
	if errors.As(failure, &busy) {
		var conversationID, runID *string
		if busy.Conversation != "" {
			conversationID = &busy.Conversation
		}
		if busy.Run != "" {
			runID = &busy.Run
		}
		return "conversation.busy", conversationID, runID
	}
	var caused *exitcode.Caused
	if errors.As(failure, &caused) && caused.Cause != "" {
		return caused.Cause, nil, nil
	}
	if store.IsDatabaseBusy(failure) {
		return "conversation.busy", nil, nil
	}
	switch code {
	case core.ExitUsage:
		return "usage", nil, nil
	case core.ExitBusy:
		return "conversation.busy", nil, nil
	case core.ExitLimit:
		return "limit.reached", nil, nil
	case core.ExitRefused:
		return "agent.refused", nil, nil
	case core.ExitUntrusted:
		return "trust.required", nil, nil
	case core.ExitConflict:
		return "conflict", nil, nil
	default:
		if code >= 128 {
			return "interrupted", nil, nil
		}
		return "local.failure", nil, nil
	}
}

// atomicOutput buffers command output into a temporary file beside target so existing target contents remain untouched on any non-zero exit.
type atomicOutput struct {
	target   string
	tempPath string
	file     *os.File
	mode     os.FileMode
}

// openAtomicOutput creates a temporary file in the same directory as target so renaming over target is atomic on the same filesystem.
func openAtomicOutput(target string) (*atomicOutput, error) {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(target); err == nil {
		if info.IsDir() {
			return nil, exitcode.With(core.ExitUsage, fmt.Errorf("--output path %s is a directory", target))
		}
		mode = info.Mode().Perm()
	}
	directory := filepath.Dir(target)
	tempFile, err := os.CreateTemp(directory, ".uio-output-*")
	if err != nil {
		return nil, exitcode.With(core.ExitFailure, fmt.Errorf("cannot prepare --output file %s: %w", target, err))
	}
	return &atomicOutput{target: target, tempPath: tempFile.Name(), file: tempFile, mode: mode}, nil
}

// commit flushes permissions, closes the temporary file (if not already closed by answer delivery) and atomically replaces target.
func (outputFile *atomicOutput) commit() error {
	if err := outputFile.file.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		_ = os.Remove(outputFile.tempPath)
		return err
	}
	if err := os.Chmod(outputFile.tempPath, outputFile.mode); err != nil {
		_ = os.Remove(outputFile.tempPath)
		return err
	}
	if err := os.Rename(outputFile.tempPath, outputFile.target); err != nil {
		_ = os.Remove(outputFile.tempPath)
		return err
	}
	return nil
}

// content returns what was written so far, or nothing when it cannot be read. It reads by path, because the delivery of the answer can have closed the file.
func (outputFile *atomicOutput) content() string {
	written, err := os.ReadFile(outputFile.tempPath)
	if err != nil {
		return ""
	}
	return string(written)
}

// abort closes and removes the temporary file, leaving target untouched.
func (outputFile *atomicOutput) abort() {
	_ = outputFile.file.Close()
	_ = os.Remove(outputFile.tempPath)
}

// internalHelper returns the entry point the arguments select when they name one that skips settings, storage and the agent policy, and nil for a user command. Tools re-execute this binary so the supervised child is the same build as its parent, and these arguments select the child role instead of a user command. apply_patch is here too: it touches only the files its patch names, so people, primary agents and subagents may all run it, and it starts as fast as a shell command. The delegation check refuses every argument list this selects, because a helper started by the supervisor would run outside the shell sandbox.
func internalHelper(arguments []string) func() int {
	switch {
	case len(arguments) > 0 && applypatch.IsName(arguments[0]):
		return func() int { return applypatch.Main(arguments[1:], os.Stdin, os.Stdout, os.Stderr) }
	case len(arguments) >= 2 && arguments[0] == "__supervise":
		return func() int { return bash.Internal(arguments[1:], delegationCheck) }
	case len(arguments) >= 1 && arguments[0] == gocache.Command:
		return func() int { return gocache.Main(arguments[1:], os.Stdin, os.Stdout, os.Stderr) }
	case len(arguments) >= 1 && arguments[0] == packagecache.Command:
		return func() int { return packagecache.Main(arguments[1:], os.Stderr) }
	case len(arguments) >= 1 && arguments[0] == "__prompt":
		return runFastPrompt
	case len(arguments) >= 1 && arguments[0] == "__complete":
		return func() int { return runComplete(arguments[1:]) }
	}
	return testHelper(arguments)
}

// runPresented gathers the facts every command shares: the parsed arguments, the shell route, the data directory and signal handling. Commands add the rest in dispatch.
func runPresented(arguments []string, presentation *output.Presentation, recorder *measure.Recorder, hold core.PauseFunc) error {
	invocation := &invocation{startedAt: time.Now(), presentation: presentation, commands: commandTable, pause: hold}
	settingsWarnings.Lock()
	settingsWarnings.presentation = presentation
	settingsWarnings.Unlock()
	measurement := measure.WithRecorder(context.Background(), recorder)
	defer measure.Mark(measurement, "invocation_complete")
	argumentsDone := measure.Begin(measurement, "arguments")
	options, err := cli.Parse(arguments, grammar(invocation.commands))
	argumentsDone()
	if err != nil {
		// A consumer of the stream reads stdout only, so a misuse of a command that asked for the stream still ends with an error record there.
		if before, _, _ := cutArguments(arguments); slices.Contains(before, "--json-stream") {
			startStream(presentation)
		}
		return exitcode.With(core.ExitUsage, err)
	}
	if options.JSONStream {
		// Everything that is not an event behaves as with --json: no answer text and no decoration on stdout.
		options.JSON = true
		startStream(presentation)
	}
	var outputFile *atomicOutput
	if options.Output != "" {
		outputFile, err = openAtomicOutput(options.Output)
		if err != nil {
			return err
		}
		presentation.SetStdout(outputFile.file, false)
	}
	invocation.options = options
	// JSON is read by programs, so its diagnostics are never laid out for a terminal.
	presentation.Configure("plain", !options.JSON && outputFile == nil)
	ctx, stop := interruptible(measurement)
	defer stop()
	invocation.ctx = ctx
	identityDone := measure.Begin(ctx, "process_identity")
	invocation.routing, invocation.routeError = procinfo.ProbeRouting()
	identityDone()
	invocation.route = invocation.routing.Route
	invocation.dataDirectory, invocation.dataDirectoryError = dataDirectory()
	defer func() {
		if invocation.store != nil {
			syncPromptCache(invocation)
			// Leaving the store can still copy the WAL into the database, a cost that comes after the answer, so it has its own span.
			closeDone := measure.Begin(ctx, "store_close")
			// The operation's result is already determined; leaving the store is cleanup only.
			_ = invocation.store.Leave()
			closeDone()
		}
	}()
	err = dispatch(invocation)
	if outputFile != nil {
		if err == nil && presentation.OutputErr() == nil {
			if commitErr := outputFile.commit(); commitErr != nil {
				presentation.SetStdout(os.Stdout, false)
				return exitcode.With(core.ExitFailure, commitErr)
			}
		} else {
			// The JSON result of a failed run names its run, cause and usage, so it goes to the real stdout instead of being lost with the file.
			result := ""
			if options.JSON {
				result = outputFile.content()
			}
			outputFile.abort()
			presentation.SetStdout(os.Stdout, false)
			if result != "" {
				_ = presentation.Print(result)
			}
		}
	}
	return err
}

// cutArguments splits the arguments at the first "--", after which every word belongs to the prompt.
func cutArguments(arguments []string) ([]string, []string, bool) {
	index := slices.Index(arguments, "--")
	if index < 0 {
		return arguments, nil, false
	}
	return arguments[:index], arguments[index+1:], true
}

// startStream gives stdout to the event stream. A reader that closes its end must not kill uio with SIGPIPE in the middle of a run, so the signal is caught: a write then fails, and the stream cancels the run, which finalizes normally. Catching rather than ignoring the signal matters, because an ignored signal stays ignored in the commands the run starts, and they rely on SIGPIPE to stop writing into a closed pipe.
func startStream(presentation *output.Presentation) {
	presentation.StartStream()
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
}

// repeatedSignalWindow is how long after the first signal a repeated SIGTERM or SIGHUP counts as part of the same stop. It is shorter than procinfo.StopGrace, after which the stop turns into SIGKILL.
const repeatedSignalWindow = time.Second

// interruptible cancels the returned context on the first SIGINT, SIGTERM or SIGHUP so runs finalize, and exits at once on a later signal when finalization is stuck. A repeated SIGTERM or SIGHUP right after the first is ignored: one stop of a subagent reaches it from its process group, its supervisor and the server of its caller, and none of those asks for a harder stop. A second Ctrl+C always ends uio.
func interruptible(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	finished := make(chan struct{})
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		select {
		case <-finished:
			return
		case received := <-signals:
			// The exit code is recorded before the cancellation, so the run that the cancellation ends already reports it.
			if number, ok := received.(syscall.Signal); ok {
				core.Interrupted(128 + int(number))
			}
			cancel()
		}
		first := time.Now()
		for {
			select {
			case received := <-signals:
				if received != os.Interrupt && time.Since(first) < repeatedSignalWindow {
					continue
				}
				os.Exit(core.InterruptExit())
			case <-finished:
				return
			}
		}
	}()
	return ctx, func() {
		signal.Stop(signals)
		close(finished)
		cancel()
	}
}

// dispatch runs the command the arguments selected and adds the remedy that fits its reader to a failure that has one. The reader is known only here: an agent when the command verified a parent run, a person otherwise.
func dispatch(invocation *invocation) error {
	err := runCommand(invocation)
	return advise(err, invocation.parent != nil)
}

// runCommand checks the agent policy before the command opens anything, using the routing hint, and again once its storage has verified the parent run.
func runCommand(invocation *invocation) error {
	selected := findCommand(invocation.commands, invocation.options.Command)
	if selected == nil {
		return exitcode.With(core.ExitUsage, fmt.Errorf("unknown command %q", invocation.options.Command))
	}
	if invocation.routeError != nil && !selected.diagnostic {
		return exitcode.With(core.ExitFailure, invocation.routeError)
	}
	// Help, version and doctor have no prepare step to verify the parent, yet their answer depends on whether a primary agent or a subagent asks. Allowed commands with storage verify it there instead, so a delegated prompt does not open the database twice.
	if invocation.route.Agent && invocation.parent == nil && selected.prepare == nil {
		if err := identifyAgent(invocation, selected.diagnostic); err != nil {
			return err
		}
	}
	if err := authorize(invocation, selected); err != nil {
		// A refusal judged by the routing hint alone could be the wrong one, because a subagent gets other refusals than a primary agent. Verifying first costs a read-only open only for commands that are refused anyway.
		if !invocation.route.Agent || invocation.parent != nil {
			return err
		}
		if err := identifyAgent(invocation, false); err != nil {
			return err
		}
		return authorize(invocation, selected)
	}
	if selected.prepare != nil {
		if err := selected.prepare(invocation); err != nil {
			return err
		}
		if err := authorize(invocation, selected); err != nil {
			return err
		}
	}
	return selected.run(invocation)
}

// dataDirectory is where uio keeps its database: UIO_DATA_DIR, or the location that macOS gives application data.
func dataDirectory() (string, error) {
	if override := os.Getenv("UIO_DATA_DIR"); override != "" {
		return override, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Application Support", "uio"), nil
}
