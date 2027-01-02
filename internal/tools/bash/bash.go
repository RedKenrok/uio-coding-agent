package bash

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/applypatch"
	"github.com/RedKenrok/uio-coding-agent/internal/bashsession"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/delegate"
	"github.com/RedKenrok/uio-coding-agent/internal/mediafile"
	"github.com/RedKenrok/uio-coding-agent/internal/netproxy"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash/bashcall"
)

// DefaultModelTokens is the default of tools.output_tokens, used when a tool is built without a limit.
const DefaultModelTokens = 8192

// Tool runs Bash commands for a run. Each command executes in a supervisor process that the run can authorize, track and stop by its process group.
type Tool struct {
	Enabled bool
	Timeout time.Duration
	// Delegating reports whether a subagent run of the given run still works inside the given process group. A command that runs a subagent outlives the command timeout while it does.
	Delegating func(ctx context.Context, run string, group int) bool
	StoreBytes int
	// ModelTokens bounds each command's excerpt, counted in the tokens of Tokenizer, the model's tokenizer family.
	ModelTokens int
	Tokenizer   tokens.Family
	TotalBytes  int64
	// WaitForEdits makes the later commands of a list wait until a command that edits files has ended; see tools.check_order.
	WaitForEdits bool
	// Minify controls output rewriting ("auto", "lossless", "off"); see minify.go.
	Minify string
	// Images is set when the model reads images, and PDFs when it reads PDF documents: whole files of that kind in an output only then reach the model as files.
	Images bool
	PDFs   bool
	// ImageResize is the model's image_resize rule, and ShrinkImages is tools.shrink_images: together they decide the size an image in the output is sent at.
	ImageResize  string
	ShrinkImages bool
	// LinkDirectory holds the apply_patch links to this binary and goes first on the commands' PATH; empty when the links could not be made.
	LinkDirectory string
	// EditFormat is the model's edit_format, passed to apply_patch --help so it explains that format first. With applypatch.FormatNone the model has no apply_patch, and a call to a tool of that name is refused.
	EditFormat string
	// Sandbox runs every command inside a sandbox policy; nil runs commands with all of the user's permissions.
	Sandbox *Sandbox
	// KeyVariables name the variables that hold provider keys (every provider's api_key_env). They are removed from the environment of commands, so a command cannot read or send a key. A delegated command never gets them anyway, because it starts from the policy's short environment.
	KeyVariables []string
	// Secrets returns the values removed from command output before it is recorded, so neither the model nor the stored conversation holds them; nil removes none.
	Secrets func() []textutil.Secret
	// Session is the folder of the run's bash_session, or empty when the commands of this tool have none.
	Session string
	// Declared returns the names of the tools that the conversation declares, for the answer to a call of an unknown one; nil declares bash alone.
	Declared func() []string
	// Files keeps the whole output of commands whose excerpt leaves something out; nil keeps none.
	Files *OutputFiles
}

// Sandbox is the shell sandbox of a run: the policy, and why it cannot run, when it cannot.
type Sandbox struct {
	Policy sandbox.Policy
	// Problem refuses every call while it is set, because a command must never run without the sandbox the user asked for.
	Problem string
	// Proxy is the run's network proxy in the proxy network mode, or nil.
	Proxy *netproxy.Proxy
}

// problem is why commands cannot run in the sandbox, or empty when they can or when the sandbox is off.
func (shell *Sandbox) problem() string {
	if shell == nil {
		return ""
	}
	return shell.Problem
}

// prepare makes the sandbox ready for the first command of the run.
func (shell *Sandbox) prepare(ctx context.Context) {
	if shell != nil {
		shell.Policy.Prepare(ctx)
	}
}

// refusedPosition marks where the proxy's list of refused hosts ends, so the hosts refused while one command runs can be named in its result.
func (shell *Sandbox) refusedPosition() int {
	if shell == nil || shell.Proxy == nil {
		return 0
	}
	_, position := shell.Proxy.Refused(0)
	return position
}

// environment is the environment of a command: inherited, which is uio's own environment or the sandbox policy's, with settings that keep output plain and non-interactive, the identity of the calling run so a nested uio invocation can find its parent, the folders with whole outputs and the bash_session, and the apply_patch links first on PATH. Replaced variables are dropped from the copy first, so a variable never appears twice.
func (tool Tool) environment(run core.Run, call core.Call, inherited []string) []string {
	changes := map[string]string{"NO_COLOR": "1", "CLICOLOR": "0", "TERM": "dumb", "GIT_TERMINAL_PROMPT": "0", "GIT_PAGER": "cat", "PAGER": "cat", "UIO_PARENT": run.Conversation + ":" + run.ID + ":" + call.ID, "UIO_TOOLS": "1"}
	if !run.Tools {
		changes["UIO_TOOLS"] = "0"
	}
	if tool.EditFormat != "" {
		changes[applypatch.EditFormatVariable] = tool.EditFormat
	}
	if folder := tool.Files.Folder(); folder != "" {
		changes[OutputVariable] = folder
	} else {
		// A subagent inherits the variable of its parent, whose files it cannot read.
		inherited = withoutVariables(inherited, []string{OutputVariable})
	}
	if tool.Session != "" {
		changes[bashsession.FolderVariable] = tool.Session
	} else {
		// Neither a subagent nor a hook may run the scripts that the commands of another run saved.
		inherited = withoutVariables(inherited, []string{bashsession.FolderVariable})
	}
	// The PATH of the given environment is extended, not uio's own, because the sandbox policy leaves out the folders that a command cannot read.
	inheritedPath := ""
	for _, entry := range inherited {
		if value, found := strings.CutPrefix(entry, "PATH="); found {
			inheritedPath = value
		}
	}
	if path := withDirectory(inheritedPath, tool.LinkDirectory); path != inheritedPath {
		changes["PATH"] = path
	}
	variables := []string{}
	for _, entry := range inherited {
		name, _, _ := strings.Cut(entry, "=")
		if _, ok := changes[name]; !ok {
			variables = append(variables, entry)
		}
	}
	for name, value := range changes {
		variables = append(variables, name+"="+value)
	}
	return variables
}

// withoutVariables is a copy of an environment without the named variables.
func withoutVariables(environment, names []string) []string {
	kept := make([]string, 0, len(environment))
	for _, entry := range environment {
		if name, _, _ := strings.Cut(entry, "="); !slices.Contains(names, name) {
			kept = append(kept, entry)
		}
	}
	return kept
}

// withDirectory puts directory first on a PATH value. A subagent inherits its parent's PATH, so a directory already on it is not added again.
func withDirectory(path, directory string) string {
	if directory == "" || slices.Contains(filepath.SplitList(path), directory) {
		return path
	}
	if path == "" {
		return directory
	}
	return directory + string(filepath.ListSeparator) + path
}

// arguments is the strict form of a Bash call. Unknown fields are refused, so a call meant for another schema never runs with fields silently ignored.
type arguments struct {
	Commands bashcall.List `json:"commands"`
	Timeout  *int          `json:"timeout_seconds"`
	Verbatim *bool         `json:"verbatim"`
}

// schemaTypes describes, in the model's terms, what each argument of the schema accepts, so a refusal can name the expected shape of the field that was wrong.
var schemaTypes = map[string]string{
	"commands":        "an array of non-empty strings",
	"timeout_seconds": "a positive integer or null",
	"verbatim":        "true, false or null",
}

// invalidArguments builds the refusal of a call to the named tool whose arguments do not match the schema. The text names the problem and repeats the expected shape, because a model that sent the wrong shape once tends to repeat it unless it sees the right one.
func invalidArguments(name, problem string) *core.ArgumentError {
	tool, example := "bash", `{"commands":["first command","second command"],"timeout_seconds":null,"verbatim":null}`
	if bashcall.IsSessionTool(name) {
		tool, example = name, `{"script":"cd sub\nls","timeout_seconds":null,"verbatim":null}`
	}
	return &core.ArgumentError{Message: "Invalid " + tool + " arguments: " + problem + ". Nothing ran. Send a JSON object such as " + example + "."}
}

// decode parses the arguments of a call and refuses unknown fields. A call to apply_patch as a tool with a patch (see bashcall.Patch) becomes the one command that runs the patch, with the timeout and verbatim setting of the call when it has them. The scripts of a call to bash_session become its commands. A string in commands is accepted (see bashcall.List); any other field of the wrong JSON type is reported with the type the schema expects, so the model learns the right shape.
func decode(call core.Call) (arguments, error) {
	var parsed arguments
	decoder := json.NewDecoder(bytes.NewReader(bashcall.Arguments(call)))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&parsed)
	if err == nil {
		return parsed, nil
	}
	refuse := func(problem string) (arguments, error) { return parsed, invalidArguments(call.Name, problem) }
	var typeError *json.UnmarshalTypeError
	if errors.As(err, &typeError) {
		// A wrong element type reports a path such as "commands.0"; the schema describes the top-level field.
		field, _, _ := strings.Cut(typeError.Field, ".")
		if field == "" {
			return refuse("the arguments must be a JSON object")
		}
		if expected, ok := schemaTypes[field]; ok {
			// Go names the JSON type bool; the model knows it as boolean.
			received := strings.Replace(typeError.Value, "bool", "boolean", 1)
			if field == "commands" && bashcall.IsSessionTool(call.Name) {
				return refuse("script must be a non-empty string")
			}
			return refuse(fmt.Sprintf("%s holds a JSON %s, but it must be %s", field, received, expected))
		}
	}
	return refuse(strings.TrimPrefix(err.Error(), "json: "))
}

// Commands validates a call before any of its commands starts, so an invalid entry never leaves the others running. Every problem with the call itself is an *core.ArgumentError, which the loop answers as a refused call; an undeclared tool name counts too, because it is the model's mistake and the model can correct it in the same run. A call to apply_patch as a tool runs as Bash: its patch through apply_patch, or its commands when it has Bash arguments. A call to bash_session yields its scripts, and Launch gives each one to the session.
func (tool Tool) Commands(call core.Call) ([]string, error) {
	if !tool.Enabled {
		return nil, errors.New("tools are disabled")
	}
	patchCall := bashcall.IsPatchTool(call.Name) && tool.EditFormat != string(applypatch.FormatNone)
	sessionCall := bashcall.IsSessionTool(call.Name)
	if call.Name != "bash" && !patchCall && !sessionCall {
		return nil, &core.ArgumentError{Message: fmt.Sprintf("Unknown tool %q. Nothing ran. %s", call.Name, tool.toolList())}
	}
	if problem := tool.Sandbox.problem(); problem != "" {
		return nil, &core.ArgumentError{Message: "Commands cannot run: the shell sandbox is on, but " + problem + ". Nothing ran. Answer without running commands; the user can turn the sandbox off with: uio settings set sandbox.enabled false"}
	}
	if sessionCall {
		if problem := tool.sessionProblem(); problem != "" {
			return nil, &core.ArgumentError{Message: problem + " Nothing ran. The tool bash still works; each of its commands starts fresh, so put steps that share state in one command."}
		}
	}
	parsed, err := decode(call)
	if err != nil {
		return nil, err
	}
	if sessionCall && (len(parsed.Commands) == 0 || slices.ContainsFunc(parsed.Commands, func(script string) bool { return strings.TrimSpace(script) == "" })) {
		return nil, invalidArguments(call.Name, "script must hold the text of a script")
	}
	if len(parsed.Commands) == 0 || slices.Contains(parsed.Commands, "") {
		return nil, invalidArguments(call.Name, "commands must list at least one command and no command may be empty")
	}
	// A program argument cannot hold a NUL character, so the supervisor could not start and the run would end.
	if slices.ContainsFunc(parsed.Commands, func(text string) bool { return strings.ContainsRune(text, 0) }) {
		subject := "a command"
		if sessionCall {
			subject = "script"
		}
		return nil, invalidArguments(call.Name, subject+" must not contain a NUL character, the one with code zero; let the program that prints it make it instead, such as printf with a backslash and 000")
	}
	if _, err = commandTimeout(tool.Timeout, parsed.Timeout); err != nil {
		return nil, invalidArguments(call.Name, "timeout_seconds must be "+schemaTypes["timeout_seconds"])
	}
	return []string(parsed.Commands), nil
}

// Read is the lenient reading of a call, for a call that will not run: whatever commands its arguments name, in any shape a model sends them, or nil. Commands is the strict reading that execution uses.
func (Tool) Read(call core.Call) []string { return bashcall.Commands(call) }

// Edits reports whether the later commands of a list must wait for this one. Only the text of the command is read, so an edit by another program, such as a formatter, is missed and runs next to the others.
func (tool Tool) Edits(command core.Command) bool {
	return tool.WaitForEdits && bashcall.Edits(command.Text)
}

// InOrder reports whether a command uses the session of the run, whose scripts must see the state that the one before left. A command that only mentions the name counts too: that costs it some waiting, while a missed call would run at a random moment.
func (tool Tool) InOrder(command core.Command) bool {
	return tool.Session != "" && (bashcall.IsSessionTool(command.Call.Name) || strings.Contains(command.Text, bashcall.SessionTool))
}

// toolList names the tools of the conversation that a call can use, for the answer to a call of an unknown tool.
func (tool Tool) toolList() string {
	if tool.Declared != nil && tool.Session != "" && slices.Contains(tool.Declared(), bashcall.SessionTool) {
		return "The tools are bash and " + bashcall.SessionTool + "."
	}
	return "The only tool is bash."
}

// sessionProblem is why a call to bash_session cannot run, or empty when it can. The declaration is frozen with the conversation, so the model can call the tool after the user turned it off.
func (tool Tool) sessionProblem() string {
	if tool.Session == "" {
		return bashcall.SessionTool + " is turned off."
	}
	if tool.LinkDirectory == "" {
		return bashcall.SessionTool + " is not available in this run, because uio could not link its command."
	}
	return ""
}

// commandText is the text that Bash runs for a command. The command of a call to bash_session is the script, as displays, labels and the history show it, so the call to the session is added only here.
func commandText(command core.Command) string {
	if bashcall.IsSessionTool(command.Call.Name) {
		return bashcall.SessionCommand(command.Text)
	}
	return command.Text
}

// Launch runs one command in a supervisor process and returns its captured result. The supervisor starts in its own process group, which is authorized (recorded durably) before the command is released, so a crash at any point leaves a process that can be found and stopped. Four pipes connect the processes: "proceed" releases the supervisor, "liveness" tells it that this process is still alive, "report" carries its start signal and the exit status, and "output" carries the command's combined output. Output is captured in bounded memory. A flood or the command's own timeout stops the command and still returns a result with the output so far; a lost supervisor or a canceled run returns an error instead.
func (tool Tool) Launch(ctx context.Context, run core.Run, command core.Command, authorize func(core.Process) error, pause func(string) error) (core.Result, error) {
	parsed, err := decode(command.Call)
	if err != nil {
		return core.Result{}, err
	}
	timeout, err := commandTimeout(tool.Timeout, parsed.Timeout)
	if err != nil {
		return core.Result{}, err
	}
	// The first command of a run waits here for its packages, which does not count as its own time.
	tool.Sandbox.prepare(ctx)
	// The command's own timeout only stops the command; the run's deadline and an interruption cancel ctx and end the run.
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	start := time.Now()
	executable, err := os.Executable()
	if err != nil {
		return core.Result{}, err
	}
	pipes := []*os.File{}
	defer func() {
		for _, pipeEnd := range pipes {
			// The operation's result is already determined; closing a handle that was already closed or handed to the child is cleanup only.
			_ = pipeEnd.Close()
		}
	}()
	pipe := func() (*os.File, *os.File, error) {
		reader, writer, err := os.Pipe()
		if err == nil {
			pipes = append(pipes, reader, writer)
		}
		return reader, writer, err
	}
	proceedRead, proceedWrite, err := pipe()
	if err != nil {
		return core.Result{}, err
	}
	livenessRead, livenessWrite, err := pipe()
	if err != nil {
		return core.Result{}, err
	}
	reportRead, reportWrite, err := pipe()
	if err != nil {
		return core.Result{}, err
	}
	outputRead, outputWrite, err := pipe()
	if err != nil {
		return core.Result{}, err
	}
	refusedFrom := tool.Sandbox.refusedPosition()
	capture := Capture{Limit: tool.StoreBytes, files: tool.Files}
	if capture.Limit <= 0 {
		capture.Limit = 262144
	}
	var drained <-chan error
	defer func() {
		// This runs after the cleanup below has closed the output pipe, so the reader is about to end and close drained. Only then does nothing write to the file any more. A file that the result names is closed already and stays.
		if drained != nil {
			for range drained {
				continue
			}
		}
		capture.file.discard()
	}()
	supervisor, delegationPayload, err := tool.supervisor(run, command, executable)
	if err != nil {
		return core.Result{}, err
	}
	supervisor.ExtraFiles = []*os.File{proceedRead, livenessRead, reportWrite}
	supervisor.Stdout = outputWrite
	supervisor.Stderr = outputWrite
	if err = supervisor.Start(); err != nil {
		return core.Result{}, err
	}
	// The parent keeps only the ends it uses: the child owns its copies now, and an open write end here would stop the output pipe from ever reaching end of file.
	_ = proceedRead.Close()
	_ = livenessRead.Close()
	_ = reportWrite.Close()
	_ = outputWrite.Close()
	waited := false
	// The supervisor reports the command's status through its report pipe, so its own exit status is not needed: done only says that it has exited and been reaped.
	done := make(chan struct{})
	go func() { _ = supervisor.Wait(); close(done) }()
	var identity core.Process
	defer func() {
		// Closing the liveness pipe tells the supervisor to clean up its group.
		_ = livenessWrite.Close()
		if !waited {
			if identity.PID != 0 {
				cleanup, cancelCleanup := context.WithTimeout(context.Background(), 3*time.Second)
				// This is deferred best-effort cleanup after the primary operation failed.
				_ = tool.Stop(cleanup, identity)
				cancelCleanup()
			} else {
				// The process may have exited already; the wait above still reaps it.
				_ = supervisor.Process.Kill()
			}
			<-done
		}
		_ = outputRead.Close()
	}()
	inspected, err := procinfo.Inspect(supervisor.Process.Pid)
	if err != nil {
		return core.Result{}, err
	}
	bootID, err := procinfo.BootID()
	if err != nil {
		return core.Result{}, err
	}
	identity = core.Process{ProcessIdentity: core.ProcessIdentity{Boot: bootID, PID: inspected.PID, Start: inspected.Start}, Group: inspected.PID}
	if err = authorize(identity); err != nil {
		return core.Result{}, err
	}
	if err = pause("after_tool_started"); err != nil {
		return core.Result{}, err
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(delegationPayload)))
	if _, err = proceedWrite.Write(header[:]); err != nil {
		return core.Result{}, err
	}
	if _, err = proceedWrite.Write(delegationPayload); err != nil {
		return core.Result{}, err
	}
	if _, err = proceedWrite.Write([]byte{1}); err != nil {
		return core.Result{}, err
	}
	_ = proceedWrite.Close()
	ready := make(chan error, 1)
	go func() { var startSignal [1]byte; _, err := io.ReadFull(reportRead, startSignal[:]); ready <- err }()
	select {
	case err = <-ready:
		if err != nil {
			return core.Result{}, errors.New("supervisor did not start Bash")
		}
	case <-ctx.Done():
		return core.Result{}, ctx.Err()
	case <-deadline.C:
		return core.Result{}, errors.New("supervisor did not start Bash before the command timeout")
	}
	totalLimit := tool.TotalBytes
	if totalLimit <= 0 {
		totalLimit = 16 << 20
	}
	flood := make(chan struct{}, 1)
	drained = drain(outputRead, &capture, totalLimit, flood)
	if err = pause("mid_tool"); err != nil {
		return core.Result{}, err
	}
	// A command that runs too long or prints too much is stopped, and its result keeps the output it printed, so the model can read what happened and continue.
	status, err := tool.await(ctx, run.ID, identity.Group, timeout, deadline, flood, done)
	if err != nil {
		return core.Result{}, err
	}
	// Stopping the group also ends a detached child that still owns the output pipe after the shell exited, so draining below cannot hang. The timeout context may have expired, so the stop gets its own.
	stopContext, cancelStop := context.WithTimeout(context.Background(), 3*time.Second)
	err = tool.Stop(stopContext, identity)
	cancelStop()
	if err != nil {
		return core.Result{}, err
	}
	<-done
	waited = true
	select {
	case err = <-drained:
	case <-time.After(100 * time.Millisecond):
		_ = outputRead.Close()
		err = <-drained
		if errors.Is(err, os.ErrClosed) {
			err = nil
		}
	}
	if err != nil {
		return core.Result{}, err
	}
	if capture.Total > totalLimit {
		status = core.ToolOutputLimit
	}
	code, signalName := stoppedExitCode, ""
	if status == core.ToolDeadline {
		code = 0
	}
	if status == core.ToolCompleted {
		if code, signalName, err = readExitStatus(reportRead); err != nil {
			return core.Result{}, err
		}
	}
	result := core.Result{Status: status, ExitCode: code, Signal: signalName, Bytes: capture.Total, DurationMS: time.Since(start).Milliseconds()}
	return tool.finish(result, command, parsed, &capture, refusedFrom), nil
}

// await waits until a running command exits, floods its output, reaches its timeout or reaches the run's deadline, and returns the status of its result. An interruption returns the error instead, and finalization records the outcome. deadline first fires after timeout.
func (tool Tool) await(ctx context.Context, run string, group int, timeout time.Duration, deadline *time.Timer, flood, done <-chan struct{}) (core.ToolStatus, error) {
	delegated := false
	for {
		select {
		case <-flood:
			return core.ToolOutputLimit, nil
		case <-done:
			return core.ToolCompleted, nil
		case <-ctx.Done():
			// The run's deadline ends the run, but the command did run until then, so its result keeps the output and the time instead of an unknown outcome.
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return "", ctx.Err()
			}
			return core.ToolDeadline, nil
		case <-deadline.C:
			// A subagent is bounded by its own limits and those of the run, and its answer is what the parent waits for, so the command timeout only stops the call once no subagent in it is still at work.
			if tool.Delegating != nil && tool.Delegating(ctx, run, group) {
				delegated = true
				deadline.Reset(delegationRecheck)
				continue
			}
			// The time of the subagent used up the timeout, so the work that follows it gets the full timeout again. The run's deadline, if it has one, and the shared token pool of the subagents still bound a command that runs one subagent after another.
			if delegated {
				delegated = false
				deadline.Reset(timeout)
				continue
			}
			return core.ToolTimedOut, nil
		}
	}
}

// supervisor prepares the supervisor process of one command: the shell, wrapped by the sandbox when there is one, in a process group of its own, and returns the encoded delegation payload to send over the private proceed pipe so environment variables never appear in process argv.
func (tool Tool) supervisor(run core.Run, command core.Command, executable string) (*exec.Cmd, []byte, error) {
	text := commandText(command)
	shell := []string{"bash", "-c", text}
	if tool.Sandbox != nil {
		shell = sandbox.Wrap(tool.Sandbox.Policy, text)
	}
	// The command never gets the provider keys, but a uio it starts needs them, so it hands its arguments to the supervisor, which keeps uio's whole environment and starts the real uio. A delegated command starts from the policy's short environment; without the sandbox the command gets uio's environment without the keys, and the uio it starts may reach what the command itself can.
	delegated := delegation{Unlimited: true, Environment: tool.environment(run, command.Call, withoutVariables(os.Environ(), tool.KeyVariables))}
	if tool.Sandbox != nil {
		policy := tool.Sandbox.Policy
		delegated = delegation{
			Environment: tool.environment(run, command.Call, policy.Environment()),
			Limits: delegate.Limits{
				Read:           policy.ReadRoots,
				Write:          policy.WriteRoots,
				Network:        policy.Network.String(),
				Closed:         policy.Private,
				Reopened:       slices.Concat(policy.PrivateReadable, policy.PrivateWritable),
				HiddenBuiltin:  policy.Hidden.Builtin,
				HiddenPatterns: policy.Hidden.Patterns,
				HiddenRoots:    policy.HiddenRoots,
				HiddenFiles:    policy.Credentials(),
			},
		}
	}
	delegated.Environment = append(delegated.Environment, delegate.Variable+"=3")
	encoded, err := json.Marshal(delegated)
	if err != nil {
		return nil, nil, err
	}
	supervisorArguments := []string{"__supervise"}
	supervisor := exec.Command(executable, append(supervisorArguments, shell...)...)
	supervisor.Dir = run.WorkDir
	supervisor.Env = tool.environment(run, command.Call, os.Environ())
	// Either way the supervisor leads a process group of its own, which is how the run stops it. In a new session a sandboxed command has no controlling terminal, so it cannot open /dev/tty to ask the user a false question. Without the sandbox it keeps the terminal, because a program may ask for a password there.
	supervisor.SysProcAttr = &syscall.SysProcAttr{Setpgid: tool.Sandbox == nil, Setsid: tool.Sandbox != nil}
	return supervisor, encoded, nil
}

// drain reads the command's output into capture until the pipe ends, and sends the read error, or nil at the end of the output, on the returned channel, which it then closes. It signals flood once the output passes totalLimit, so the caller can stop a command that prints without end while the capture itself stays bounded.
func drain(output io.Reader, capture *Capture, totalLimit int64, flood chan<- struct{}) <-chan error {
	drained := make(chan error, 1)
	go func() {
		defer close(drained)
		buffer := make([]byte, 8192)
		for {
			count, err := output.Read(buffer)
			if count > 0 {
				// Capture always returns a nil error.
				_, _ = capture.Write(buffer[:count])
				if capture.Total > totalLimit {
					select {
					case flood <- struct{}{}:
					default:
					}
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					err = nil
				}
				drained <- err
				return
			}
		}
	}()
	return drained
}

// finish fills in the output of a result from the capture: the text, or a summary of binary output, with secrets redacted, the files in it, and the excerpt the model reads, minified and cut to the model's token limit. When the excerpt leaves information out, the whole output is kept in a file that the result names once: in the marker where the excerpt is cut, or else in the label. Notes about sandbox refusals and restored paths follow the excerpt, because the model has to know about them to make sense of the output.
func (tool Tool) finish(result core.Result, command core.Command, parsed arguments, capture *Capture, refusedFrom int) core.Result {
	text, summary, pictures := tool.binaryOutput(capture)
	if tool.Secrets != nil {
		text = textutil.RedactSecrets(text, tool.Secrets())
	}
	modelTokens := tool.ModelTokens
	if modelTokens <= 0 {
		modelTokens = DefaultModelTokens
	}
	fits := func(excerpt string) bool { return tokens.Within(tool.Tokenizer, excerpt, modelTokens) }
	result.Output = text
	if summary != "" {
		// Binary bytes cleaned into text are unreadable for the model and for the history alike, so both get the summary instead.
		result.Output, result.ModelOutput = summary, summary
	} else {
		result.Media = pictures
		excerpt, lossy := text, false
		if tool.Minify != "" && tool.Minify != MinifyOff && (parsed.Verbatim == nil || !*parsed.Verbatim) {
			excerpt, result.Minified, lossy = MinifyMode(command.Text, text, tool.Minify, fits)
		}
		cut, inMarker := !fits(excerpt), ""
		if cut || lossy || capture.dropped() > 0 {
			if saved := capture.save(); cut && modelTokens >= markerReferenceTokens {
				inMarker = saved
			} else {
				result.SavedOutput = saved
			}
		}
		result.ModelOutput = Truncate(excerpt, modelTokens, tool.Tokenizer, capture.dropped(), inMarker)
	}
	if note := tool.Sandbox.denialNote(text, refusedFrom); note != "" {
		result.ModelOutput += "\n" + note
	}
	return result
}

// markerReferenceTokens is the smallest token limit at which the marker names the file. The name takes about 20 tokens of the excerpt, so below this the label names it instead, which does not count toward the limit.
const markerReferenceTokens = 256

// delegationRecheck is how often a command that outlived its timeout because of a subagent checks again whether that subagent still works.
const delegationRecheck = time.Second

// stoppedExitCode is the exit code of a command that uio stopped at its timeout or output limit. Such a command has no exit status of its own; 124 is what the timeout command reports for a command it stopped, so a reader that only checks the code still sees a failure, and the result's status says why.
const stoppedExitCode = 124

// readExitStatus reads the line the supervisor reports when the command exits: the exit code, followed by the signal's name when a signal killed it.
func readExitStatus(report io.Reader) (int, string, error) {
	line, err := bufio.NewReader(report).ReadString('\n')
	if err != nil {
		return 0, "", errors.New("supervisor exit status unavailable; outcome unknown")
	}
	fields := strings.Fields(line)
	if len(fields) == 0 || len(fields) > 2 {
		return 0, "", errors.New("invalid supervisor exit status")
	}
	code, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, "", errors.New("invalid supervisor exit status")
	}
	signalName := ""
	if len(fields) == 2 {
		signalName = fields[1]
	}
	return code, signalName, nil
}

// binaryOutput returns the text of the output and the images and PDFs in it, or a one-line summary for binary output that cannot be shown. Each file in the output is replaced by a line that describes it, so text printed around files, such as file names, keeps its place. The files themselves follow the text of the result. A file is described but not sent when the model does not read that kind of file or a provider would refuse it.
func (tool Tool) binaryOutput(capture *Capture) (text, summary string, pictures []core.Media) {
	found := capture.Found()
	if len(found) == 0 {
		switch {
		case !capture.Binary():
			return capture.Text(), "", nil
		case capture.Late() && (tool.Images || tool.PDFs):
			return "", fmt.Sprintf("[binary output, %s, not shown: images and PDFs reach you only when at most %d KiB of text comes before them. Print the files first, or without the other output.]", textutil.Size(capture.Total), capture.Limit>>10), nil
		case capture.TooLarge() && (tool.Images || tool.PDFs):
			return "", fmt.Sprintf("[binary output, %s, not shown: images and PDFs reach you only in output of at most %d MiB. Print fewer files, or make images smaller with: magick FILE -resize 2000x2000 png:- (ImageMagick)]", textutil.Size(capture.Total), imageOutputLimit>>20), nil
		case tool.Images && tool.PDFs:
			// The guidance does not list the formats, so the model learns them here, when a file it printed is not one of them.
			return "", fmt.Sprintf("[binary output, %s, not shown: only whole PNG, JPEG, GIF and WebP still images and PDFs reach you as files; convert other images with: magick 'FILE[0]' png:-]", textutil.Size(capture.Total)), nil
		case tool.Images:
			return "", fmt.Sprintf("[binary output, %s, not shown: only whole PNG, JPEG, GIF and WebP still images reach you as images; convert others with: magick 'FILE[0]' png:-]", textutil.Size(capture.Total)), nil
		case tool.PDFs:
			return "", fmt.Sprintf("[binary output, %s, not shown: only whole PDFs reach you as files]", textutil.Size(capture.Total)), nil
		}
		return "", fmt.Sprintf("[binary output, %s, not shown]", textutil.Size(capture.Total)), nil
	}
	raw := capture.Raw()
	rebuilt := Capture{Limit: capture.Limit}
	position := 0
	for index, item := range found {
		between := raw[position:item.Offset]
		if bytes.IndexByte(between, 0) >= 0 {
			// Binary bytes besides the files, such as a cut or animated image, cannot become text.
			return "", fmt.Sprintf("[binary output, %s, not shown: it holds whole files and other binary data. Print the images and PDFs without other binary output.]", textutil.Size(capture.Total)), nil
		}
		_, _ = rebuilt.Write(between)
		if len(between) > 0 && between[len(between)-1] != '\n' {
			_, _ = rebuilt.Write([]byte("\n"))
		}
		name := item.Media.Kind()
		if len(found) > 1 {
			name = fmt.Sprintf("%s %d", name, index+1)
		}
		reads := tool.Images
		if item.Media.IsDocument() {
			reads = tool.PDFs
			// The providers ask for a file name, and the output has none, so the name follows the file's place in the output.
			item.Media.Name = fmt.Sprintf("output-%d.pdf", index+1)
		}
		picture, err := item.Media, error(nil)
		if reads {
			if picture, err = mediafile.Fit(item.Media, mediafile.RuleNamed(tool.ImageResize), tool.ShrinkImages); err == nil {
				err = mediafile.Check(picture, "FILE")
			} else {
				picture = item.Media
			}
		}
		line := fmt.Sprintf("[%s: %s, shown after the text of this result]\n", name, picture.Describe())
		if !reads || err != nil {
			reason := "this model does not read images"
			if item.Media.IsDocument() {
				reason = "this model does not read PDFs; print the text with: pdftotext FILE -"
			}
			if err != nil {
				reason = err.Error()
			}
			line = fmt.Sprintf("[%s: %s, not shown: %s]\n", name, picture.Describe(), reason)
		} else {
			pictures = append(pictures, picture)
		}
		_, _ = rebuilt.Write([]byte(line))
		position = item.Offset + item.Media.Bytes
	}
	rest := raw[position:]
	if bytes.IndexByte(rest, 0) >= 0 {
		return "", fmt.Sprintf("[binary output, %s, not shown: it holds whole files and other binary data. Print the images and PDFs without other binary output.]", textutil.Size(capture.Total)), nil
	}
	_, _ = rebuilt.Write(rest)
	return strings.TrimSuffix(rebuilt.Text(), "\n"), "", pictures
}

// fileDenials and networkDenials are the error messages that usually mean the sandbox refused a file or a connection. Programs word them themselves, so the list holds the common C library and resolver messages rather than every possible wording. The phrases are in lower case, because containsAny ignores case.
var (
	fileDenials    = []string{"operation not permitted", "permission denied", "read-only file system"}
	networkDenials = []string{"could not resolve host", "temporary failure in name resolution", "nodename nor servname provided", "network is unreachable", "no such host", "enotfound"}
)

// listenWord finds the system calls that open a server, as a word of a message and not as a part of a path.
var listenWord = regexp.MustCompile(`(?i)(^|[\s:(.])(bind|listen)($|[\s:(])`)

// refusalNote names what the proxy refused while a command ran, with the remedy that fits each reason. All commands of a run share the proxy, so the note does not say that this command caused the refusal.
func refusalNote(refusals []netproxy.Refusal) string {
	var hosts, ports, local []string
	for _, refusal := range refusals {
		switch refusal.Reason {
		case netproxy.PortClosed:
			ports = append(ports, net.JoinHostPort(refusal.Host, refusal.Port))
		case netproxy.LocalAddress:
			local = append(local, refusal.Host)
		default:
			hosts = append(hosts, refusal.Host)
		}
	}
	var parts []string
	if len(hosts) > 0 {
		parts = append(parts, "It does not allow "+strings.Join(hosts, ", ")+"; if the task needs these hosts, tell the user, who can allow them with sandbox.allowed_domains.")
	}
	if len(ports) > 0 {
		parts = append(parts, "It connects only to ports 80 and 443, so it refused "+strings.Join(ports, ", ")+"; allowing the host does not change that.")
	}
	if len(local) > 0 {
		parts = append(parts, "It does not connect to local or private addresses, which "+strings.Join(local, ", ")+" leads to; allowing the host does not change that.")
	}
	return "uio: the shell sandbox's network proxy refused a connection while this command ran. Another command that ran at the same time can have caused it. " + strings.Join(parts, " ") + " Do not look for a way around it."
}

// denialNote is the line added to a result whose output looks like a sandbox refusal. Without it, a model tends to try one path after another to get around the refusal; the note tells it to stop and names the setting the user can change instead.
func (shell *Sandbox) denialNote(output string, refusedFrom int) string {
	if shell == nil {
		return ""
	}
	if shell.Proxy != nil {
		if refusals, _ := shell.Proxy.Refused(refusedFrom); len(refusals) > 0 {
			return refusalNote(refusals)
		}
		if containsAny(output, networkDenials) {
			return "uio: in the shell sandbox, commands reach the network only through the proxy in HTTPS_PROXY and ALL_PROXY, which allows package registries and the hosts in sandbox.allowed_domains. Do not look for a way around it; if the task needs another host, tell the user."
		}
	}
	if shell.Policy.Network == sandbox.NetworkOff && containsAny(output, networkDenials) {
		return "uio: the shell sandbox has no network for commands. Do not look for a way around it; if the task needs the network, tell the user, who can allow it with --network or sandbox.network."
	}
	if note := shell.listenNote(output); note != "" {
		return note
	}
	if containsAny(output, fileDenials) && shell.namesHidden(output) {
		return "uio: the shell sandbox hides secret files from commands (" + strings.Join(shell.Policy.Hidden.All(), ", ") + "). Do not look for a way around it, such as a copy of the file; if the task needs a value from it, ask the user, who can change sandbox.hidden_files."
	}
	if name := shell.namesCredential(output); name != "" {
		return "uio: the shell sandbox hides " + name + " from commands, because its name is that of a credential file and Git does not track it. Do not look for a way around it, such as a copy of the file; if the task needs this file, ask the user, who can open it with sandbox.read_paths."
	}
	if containsAny(output, fileDenials) {
		if name, editable := shell.namesProtected(output); name != "" {
			note := "uio: the shell sandbox keeps files that can start programs outside it read-only, such as " + name + ". Do not look for a way around it; show the change to the user, who can make it"
			if editable {
				note += " or allow it with sandbox.editable_paths in the user settings"
			}
			return note + "."
		}
		return "uio: the shell sandbox may have refused this. Do not look for a way around it; if the task needs this access, tell the user, who can allow more paths with sandbox.read_paths or sandbox.write_paths." + shell.localServerHint()
	}
	return ""
}

// listenNote explains a refusal to open a server, or returns empty when the output holds none. The settings for paths cannot help there, so it comes before the notes about files.
func (shell *Sandbox) listenNote(output string) string {
	for line := range strings.Lines(output) {
		if !containsAny(line, []string{"operation not permitted"}) || !listenWord.MatchString(line) {
			continue
		}
		if containsAny(line, []string{"unix", ".sock"}) {
			return "uio: the shell sandbox lets commands use Unix sockets only inside $TMPDIR. Put the socket there."
		}
		if shell.Policy.Network != sandbox.NetworkOn {
			return "uio: the shell sandbox does not let commands listen on a local port. Do not look for a way around it; if the task needs a local server, tell the user, who can allow it with sandbox.network = \"on\"."
		}
	}
	return ""
}

// localServerHint is the part of the general note about local servers, for a program that does not say which system call failed. It is empty when the network is on, because commands can listen then.
func (shell *Sandbox) localServerHint() string {
	if shell.Policy.Network == sandbox.NetworkOn {
		return ""
	}
	return " A command that listens on a local port needs sandbox.network = \"on\"."
}

// namesHidden reports whether the output names a hidden file, which tells a refusal of a secret file from one of a path outside the sandbox.
func (shell *Sandbox) namesHidden(output string) bool {
	return !shell.Policy.Hidden.Empty() && slices.ContainsFunc(shell.namedPaths(output), shell.Policy.Hidden.Match)
}

// namesCredential returns the first hidden credential file that a refusal in the output names, or empty. A command may name it from a subfolder, so the end of its path is enough.
func (shell *Sandbox) namesCredential(output string) string {
	for line := range strings.Lines(output) {
		if !containsAny(line, fileDenials) {
			continue
		}
		for _, path := range shell.namedPaths(line) {
			if path == "" {
				continue
			}
			if slices.ContainsFunc(shell.Policy.Credentials(), func(file string) bool {
				return strings.HasSuffix(strings.ToLower(file), "/"+strings.ToLower(path))
			}) {
				return path
			}
		}
	}
	return ""
}

// namesProtected returns the first path in the output that uio keeps read-only by name, or empty, and whether sandbox.editable_paths can open it. Only lines with a refusal count, because other lines may name such a file for another reason.
func (shell *Sandbox) namesProtected(output string) (string, bool) {
	for line := range strings.Lines(output) {
		if !containsAny(line, fileDenials) {
			continue
		}
		for _, path := range shell.namedPaths(line) {
			// A startup file outside the project is out of reach for another reason: a command cannot read it either.
			if filepath.IsAbs(path) {
				continue
			}
			if protected, editable := sandbox.ProtectedName(path); protected {
				return path, editable
			}
		}
	}
	return "", false
}

// namedPaths splits output into the words that can be paths, each relative to the root that holds it.
func (shell *Sandbox) namedPaths(output string) []string {
	words := strings.FieldsFunc(output, func(character rune) bool {
		return unicode.IsSpace(character) || strings.ContainsRune(":'\"`()", character)
	})
	for index, word := range words {
		for _, root := range shell.Policy.HiddenRoots {
			if rest, found := strings.CutPrefix(word, root+"/"); found {
				words[index] = rest
			}
		}
		words[index] = strings.TrimPrefix(words[index], "./")
	}
	return words
}

// containsAny reports whether text contains one of the phrases, which are in lower case. Case does not count: C programs print "Operation not permitted", Go and Node print "operation not permitted".
func containsAny(text string, phrases []string) bool {
	text = strings.ToLower(text)
	for _, phrase := range phrases {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// commandTimeout picks the deadline of one command: the call's own timeout when given, else the configured default, else 300 seconds.
func commandTimeout(fallback time.Duration, seconds *int) (time.Duration, error) {
	if seconds != nil {
		// Check before converting so a large model argument cannot overflow the deadline.
		if *seconds <= 0 || int64(*seconds) > int64((1<<63-1)/time.Second) {
			return 0, errors.New("bash timeout_seconds must be positive and fit in a duration")
		}
		return time.Duration(*seconds) * time.Second, nil
	}
	if fallback <= 0 {
		fallback = 300 * time.Second
	}
	return fallback, nil
}

// delegation is what the supervisor needs to start a command and the uio commands it hands over: the command's own environment, and the limits of those uio commands.
type delegation struct {
	Environment []string        `json:"environment"`
	Limits      delegate.Limits `json:"limits"`
	// Unlimited is set for a command outside the sandbox. A uio it starts is not checked against Limits, because the command could do anything that uio does itself.
	Unlimited bool `json:"unlimited"`
}

// maximumDelegationPayload bounds the delegation setup received over the private proceed pipe.
const maximumDelegationPayload = 32 << 20

// signalledExitWait is how long a supervisor that received a stop signal waits for its shell to exit by itself. It is well below procinfo.StopGrace, after which a stop that came from uio kills the group.
const signalledExitWait = 500 * time.Millisecond

// Internal is the supervisor process that Launch starts (the hidden "__supervise" command). It reads the delegation setup and release byte from descriptor 3, starts the command line it was given (Bash, or Bash inside the sandbox), and sends a start signal and then the exit status on descriptor 5. Descriptor 4 is the liveness pipe: when the parent closes it or dies, or the supervisor receives a termination signal, the whole process group is terminated, so no command outlives the run that started it.
func Internal(command []string, check func(*delegate.Request, delegate.Limits) error) int {
	proceedRead := os.NewFile(3, "go")
	livenessRead := os.NewFile(4, "liveness")
	reportWrite := os.NewFile(5, "report")
	defer func() { _ = proceedRead.Close() }()
	defer func() { _ = livenessRead.Close() }()
	// The report handle is also closed explicitly below once the status is written; closing it twice cannot affect the result.
	defer func() { _ = reportWrite.Close() }()
	// Descriptors above 2 must not leak into the command.
	for _, descriptor := range []int{3, 4, 5} {
		unix.CloseOnExec(descriptor)
	}
	terminate := make(chan os.Signal, 1)
	signal.Notify(terminate, unix.SIGTERM, unix.SIGINT, unix.SIGHUP)
	defer signal.Stop(terminate)
	parentGone := make(chan struct{})
	// EOF and read failures both mean the parent liveness pipe is gone.
	go func() { _, _ = io.Copy(io.Discard, livenessRead); close(parentGone) }()
	type proceedResult struct {
		delegated *delegation
		ok        bool
	}
	allowed := make(chan proceedResult, 1)
	go func() {
		var header [4]byte
		if _, err := io.ReadFull(proceedRead, header[:]); err != nil {
			allowed <- proceedResult{}
			return
		}
		length := binary.BigEndian.Uint32(header[:])
		if length > maximumDelegationPayload {
			allowed <- proceedResult{}
			return
		}
		var parsed *delegation
		if length > 0 {
			payload := make([]byte, length)
			if _, err := io.ReadFull(proceedRead, payload); err != nil {
				allowed <- proceedResult{}
				return
			}
			parsed = &delegation{}
			if json.Unmarshal(payload, parsed) != nil {
				allowed <- proceedResult{}
				return
			}
		}
		var release [1]byte
		_, err := io.ReadFull(proceedRead, release[:])
		allowed <- proceedResult{delegated: parsed, ok: err == nil && release[0] == 1}
	}()
	var delegated *delegation
	select {
	case <-parentGone:
		return 0
	case <-terminate:
		return 0
	case result := <-allowed:
		if !result.ok {
			return 0
		}
		delegated = result.delegated
	}
	// The release and the parent's death can arrive together; never start a command for a parent that is gone.
	select {
	case <-parentGone:
		return 0
	default:
	}
	// A command that cannot start is reported like a shell reports one: the cause on the output, and 127 for a missing program or 126 for any other failure. The run then shows the model and the user what went wrong, where a supervisor that exits without a word leaves only "supervisor did not start Bash".
	startFailed := func(err error) int {
		code := 126
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			code = 127
		}
		_, _ = fmt.Fprintf(os.Stdout, "uio: cannot start the command: %v\n", err)
		_, _ = reportWrite.Write([]byte{1})
		_, _ = fmt.Fprintln(reportWrite, code)
		return 1
	}
	shell := exec.Command(command[0], command[1:]...)
	shell.Stdout = os.Stdout
	shell.Stderr = os.Stdout
	nullFile, err := os.Open(os.DevNull)
	if err != nil {
		return startFailed(err)
	}
	defer func() { _ = nullFile.Close() }()
	shell.Stdin = nullFile
	var listener, commandEnd *os.File
	if delegated != nil {
		if listener, commandEnd, err = delegate.Listen(); err != nil {
			return startFailed(fmt.Errorf("setting up uio for the command: %w", err))
		}
		shell.Env = delegated.Environment
		shell.ExtraFiles = []*os.File{commandEnd}
	}
	if err = shell.Start(); err != nil {
		return startFailed(err)
	}
	if delegated != nil {
		// Only the command may hold the other end, so Serve ends once the command and everything it started have exited.
		_ = commandEnd.Close()
		go delegate.Serve(listener, func(request *delegate.Request) (*exec.Cmd, error) {
			// From a sandboxed caller only the forwarded settings are kept; anything else in the list is dropped. A caller outside the sandbox could start uio with any environment itself, so all of it is kept except internal delegation transport variables.
			if !delegated.Unlimited {
				forwarded := config.EnvironmentVariables()
				var environment []string
				for _, entry := range request.Environment {
					name, _, _ := strings.Cut(entry, "=")
					if slices.Contains(forwarded, name) && !delegate.IsInternalVariable(name) {
						environment = append(environment, entry)
					}
				}
				request.Environment = environment
			} else {
				var environment []string
				for _, entry := range request.Environment {
					name, _, _ := strings.Cut(entry, "=")
					if !delegate.IsInternalVariable(name) {
						environment = append(environment, entry)
					}
				}
				request.Environment = environment
			}
			if !delegated.Unlimited {
				if err := check(request, delegated.Limits); err != nil {
					return nil, err
				}
			}
			executable, err := os.Executable()
			if err != nil {
				return nil, err
			}
			// The started uio stays in this process group, so stopping the Bash call stops it too, and it finds this supervisor among its ancestors, which is how it is checked as a subagent of this run.
			started := exec.Command(executable, request.Arguments...)
			started.Dir = request.Directory
			started.Env = append(os.Environ(), request.Environment...)
			if !delegated.Unlimited {
				reach, err := json.Marshal(delegated.Limits.Write)
				if err != nil {
					return nil, err
				}
				started.Env = append(started.Env, delegate.BoundMarkerVariable+"=1", delegate.BoundReachVariable+"="+string(reach))
				if request.BoundDir != nil {
					descriptor := 3 + len(started.ExtraFiles)
					started.ExtraFiles = append(started.ExtraFiles, request.BoundDir)
					started.Env = append(started.Env, delegate.BoundDirVariable+"="+strconv.Itoa(descriptor))
				}
				if len(request.BoundFiles) > 0 {
					var descriptors []string
					for _, file := range request.BoundFiles {
						descriptor := 3 + len(started.ExtraFiles)
						started.ExtraFiles = append(started.ExtraFiles, file)
						descriptors = append(descriptors, strconv.Itoa(descriptor))
					}
					started.Env = append(started.Env, delegate.BoundFilesVariable+"="+strings.Join(descriptors, ","))
				}
				if request.BoundSchema != nil {
					descriptor := 3 + len(started.ExtraFiles)
					started.ExtraFiles = append(started.ExtraFiles, request.BoundSchema)
					started.Env = append(started.Env, delegate.BoundSchemaVariable+"="+strconv.Itoa(descriptor))
				}
			}
			return started, nil
		})
	}
	// A disconnected parent closes liveness too, which triggers group cleanup below.
	_, _ = reportWrite.Write([]byte{1})
	return overseeShell(shell, reportWrite, parentGone, terminate)
}

// overseeShell waits for the started shell, reports its exit status and returns the supervisor's own exit code. When the parent goes away, a stop signal arrives or the shell leaves processes behind, it ends the whole process group.
func overseeShell(shell *exec.Cmd, reportWrite *os.File, parentGone <-chan struct{}, terminate <-chan os.Signal) int {
	done := make(chan error, 1)
	go func() { done <- shell.Wait() }()
	// finished sends the exit status of the shell and tells whether its group is empty.
	finished := func(err error) bool {
		code, signalName, ok := procinfo.ExitStatus(err)
		if !ok {
			// The shell could not be run at all, the convention for "command not found".
			code = 127
		}
		// A lost status reader cannot prevent terminating detached descendants. The signal name follows the code on the same line, so Launch can tell a killed command from one that exited with the same code.
		_, _ = fmt.Fprintln(reportWrite, strings.TrimSpace(fmt.Sprint(code, " ", signalName)))
		_ = reportWrite.Close()
		alive, err := procinfo.GroupAlive(os.Getpid(), os.Getpid())
		if err == nil && !alive {
			return true
		}
		return false
	}
	select {
	case <-parentGone:
	case <-terminate:
		// A command such as "kill 0" signals its whole group, which holds this supervisor. The shell then exits by itself, and its status keeps the run going, where a missing status would end it.
		select {
		case err := <-done:
			if finished(err) {
				return 0
			}
		case <-parentGone:
		case <-time.After(signalledExitWait):
		}
	case err := <-done:
		if finished(err) {
			return 0
		}
	}
	// Cleanup must attempt SIGKILL even if this group has already exited.
	_ = unix.Kill(-os.Getpid(), unix.SIGTERM)
	// An error reading the group leaves the forced stop below as the safe outcome.
	_, _ = procinfo.AwaitGroupExit(context.Background(), os.Getpid(), os.Getpid())
	// There is no surviving process group to clean if the signal target has gone.
	_ = unix.Kill(-os.Getpid(), unix.SIGKILL)
	return 1
}

// Stop ends the tracked process group, after checking that the recorded identity is the one Launch authorized (the supervisor leads its own group).
func (Tool) Stop(ctx context.Context, process core.Process) error {
	if process.Group != process.PID {
		return errors.New("invalid tracked tool identity")
	}
	return procinfo.StopGroup(ctx, process.ProcessIdentity)
}
