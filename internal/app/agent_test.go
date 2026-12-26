package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaiauth"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// TestAgentHelpMatchesPolicy protects the pairing of agentHelp and the agent policy: a command an agent may run must explain itself to the agent, and a refused one must not advertise itself.
func TestAgentHelpMatchesPolicy(t *testing.T) {
	for _, candidate := range commandTable {
		if (candidate.agent == nil) != (candidate.agentHelp == "") {
			t.Errorf("%s: agent policy set=%v, agent help set=%v", candidate.Name, candidate.agent != nil, candidate.agentHelp != "")
		}
	}
}

// commandWords returns the table commands that text names after "uio" or a "|" separator, which is how the overviews list command forms.
func commandWords(text string) []string {
	var named []string
	for _, match := range regexp.MustCompile(`(?:uio|\|) ([a-z_]+)`).FindAllStringSubmatch(text, -1) {
		if found := findCommand(commandTable, match[1]); found != nil && !slices.Contains(named, found.Name) {
			named = append(named, found.Name)
		}
	}
	slices.Sort(named)
	return named
}

// TestAgentOverviewNamesExactlyTheAllowedCommands keeps the hand-written agent overview, which groups commands by task, in step with the agent policies. Implicit commands (the prompt and --version) have no word to name.
func TestAgentOverviewNamesExactlyTheAllowedCommands(t *testing.T) {
	var allowed []string
	for _, candidate := range commandTable {
		if candidate.agent != nil && !candidate.Implicit {
			allowed = append(allowed, candidate.Name)
		}
	}
	slices.Sort(allowed)
	if got := commandWords(agentOverview); !slices.Equal(got, allowed) {
		t.Fatalf("agent overview names %v, allowed commands are %v", got, allowed)
	}
	for _, word := range []string{"login", "trust", "clear", "-q"} {
		if strings.Contains(agentOverview, word) {
			t.Errorf("agent overview mentions %s", word)
		}
	}
}

// TestAgentTextsNameOnlyAllowedCommands protects every text an agent reads: it may only send the agent to commands it can run, because advice naming a refused command costs the agent a step and teaches it nothing.
func TestAgentTextsNameOnlyAllowedCommands(t *testing.T) {
	texts := map[string]string{
		"overview":     agentOverview,
		"refusal":      helpPointer,
		"restart":      usecase.AgentRestart,
		"context full": usecase.AgentContextFull,
		"elsewhere":    usecase.AgentElsewhere,
		"status hint":  agentStatusHint,
	}
	for _, candidate := range commandTable {
		texts["help "+candidate.Name] = candidate.agentHelp
	}
	for _, topic := range helpTopics {
		if topic.Agent {
			texts["topic "+topic.Name] = topic.Text
		}
	}
	for _, candidate := range remedies {
		texts["remedy for "+candidate.cause.Error()] = candidate.agent
	}
	for name, text := range texts {
		for _, word := range commandWords(text) {
			if found := findCommand(commandTable, word); found.agent == nil {
				t.Errorf("%s sends an agent to the refused command %s: %q", name, word, text)
			}
		}
	}
	subagentTexts := map[string]string{"overview": subagentOverview, "refusal": subagentRefusal("delegating").Error()}
	for _, candidate := range commandTable {
		subagentTexts["help "+candidate.Name] = candidate.subagentHelp
	}
	for name, text := range subagentTexts {
		for _, word := range commandWords(text) {
			if found := findCommand(commandTable, word); found.subagent == nil {
				t.Errorf("%s sends a subagent to the refused command %s: %q", name, word, text)
			}
		}
	}
}

// TestSubagentOverviewNamesExactlyTheAllowedCommands keeps the subagent overview complete and free of refused commands. Every command with a subagent policy also has subagent help.
func TestSubagentOverviewNamesExactlyTheAllowedCommands(t *testing.T) {
	var allowed []string
	for _, candidate := range commandTable {
		if (candidate.subagent == nil) != (candidate.subagentHelp == "") {
			t.Errorf("%s has a subagent policy without help, or help without a policy", candidate.Name)
		}
		if candidate.subagent != nil {
			allowed = append(allowed, candidate.Name)
		}
	}
	slices.Sort(allowed)
	if want := []string{"agent", "help", "history", "search", "status"}; !slices.Equal(allowed, want) {
		t.Fatalf("a subagent may run %v, want %v", allowed, want)
	}
	if got := commandWords(subagentOverview); !slices.Equal(got, allowed) {
		t.Fatalf("subagent overview names %v, allowed commands are %v", got, allowed)
	}
}

// helpInvocation returns an invocation for handleHelp and a function that reads what it printed on stdout.
func helpInvocation(t *testing.T, parent *store.Parent, topic string) (*invocation, func() string) {
	t.Helper()
	stdout, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdout.Close() })
	invocation := &invocation{ctx: context.Background(), parent: parent, commands: commandTable, presentation: output.NewPresentation("plain", stdout, stdout, false)}
	invocation.options = cli.Options{Command: "help", Topic: topic}
	return invocation, func() string {
		contents, err := os.ReadFile(stdout.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(contents)
	}
}

// TestHelpChoosesItsReader protects which help text each reader gets: people read the full forms, a primary agent reads the agent forms, and a command refused to agents has no help for them.
func TestHelpChoosesItsReader(t *testing.T) {
	primary := &store.Parent{Role: core.RolePrimary}
	subagent := &store.Parent{Role: core.RoleSubagent}
	status := findCommand(commandTable, "status")
	for _, testCase := range []struct {
		parent *store.Parent
		topic  string
		want   string
	}{
		{nil, "", overview},
		{nil, "status", status.Help},
		{nil, "trust", findCommand(commandTable, "trust").Help},
		{primary, "", agentOverview},
		{primary, "status", status.agentHelp},
		{primary, "agent", findCommand(commandTable, "agent").agentHelp},
		{subagent, "", subagentOverview},
		{subagent, "status", status.subagentHelp},
	} {
		invocation, printed := helpInvocation(t, testCase.parent, testCase.topic)
		if err := handleHelp(invocation); err != nil || printed() != testCase.want {
			t.Errorf("parent=%v topic=%q: %v\n%s", testCase.parent != nil, testCase.topic, err, printed())
		}
	}
	for topic, refused := range map[string]bool{"exit-codes": false, "json": false, "providers": true, "permissions": true} {
		invocation, _ := helpInvocation(t, primary, topic)
		var exitError *exitcode.Error
		if err := handleHelp(invocation); refused != (errors.As(err, &exitError) && exitError.Code == core.ExitRefused) {
			t.Errorf("an agent reading the %s topic: %v", topic, err)
		}
	}
	// A subagent reads no topic, because each one names commands it may not run.
	for _, topic := range []string{"exit-codes", "json", "permissions", "diff", "last"} {
		invocation, printed := helpInvocation(t, subagent, topic)
		var exitError *exitcode.Error
		if err := handleHelp(invocation); !errors.As(err, &exitError) || exitError.Code != core.ExitRefused || err.Error() != subagentRefusal(map[bool]string{true: "uio ", false: "uio help "}[findTopic(topic) == nil]+topic).Error() || printed() != "" {
			t.Errorf("a subagent reading help for %s: %v", topic, err)
		}
	}
	invocation, printed := helpInvocation(t, primary, "trust")
	var exitError *exitcode.Error
	err := handleHelp(invocation)
	if !errors.As(err, &exitError) || exitError.Code != core.ExitRefused || err.Error() != `uio trust is not available to agents. Run "uio help" for what is.` || printed() != "" {
		t.Fatalf("help for a refused command: %v %q", err, printed())
	}
}

// TestSubagentPolicy protects the order of the agent rules: a subagent is judged by the subagent policy alone. So a command without one is refused even when a primary agent may run it, and a settings write is the same refusal as any other command.
func TestSubagentPolicy(t *testing.T) {
	invocation := &invocation{parent: &store.Parent{Role: core.RoleSubagent}}
	refused := func(options cli.Options) bool {
		invocation.options = options
		var exitError *exitcode.Error
		err := authorize(invocation, findCommand(commandTable, options.Command))
		return errors.As(err, &exitError) && exitError.Code == core.ExitRefused
	}
	for _, candidate := range commandTable {
		if candidate.subagent != nil {
			continue
		}
		for _, options := range []cli.Options{{Command: candidate.Name}, {Command: candidate.Name, SettingsOperation: "set", Refresh: true, DryRun: true}} {
			if !refused(options) {
				t.Errorf("a subagent may run %+v", options)
			}
		}
	}
	for _, testCase := range []struct {
		options cli.Options
		refused bool
	}{
		{cli.Options{Command: "help"}, false},
		{cli.Options{Command: "status"}, false},
		{cli.Options{Command: "status", Refresh: true}, true},
		{cli.Options{Command: "history"}, false},
		{cli.Options{Command: "search"}, false},
		{cli.Options{Command: "search", Conversation: "other"}, true},
		{cli.Options{Command: "agent", AgentCommand: "usage"}, false},
		{cli.Options{Command: "agent", AgentCommand: "compact"}, false},
		{cli.Options{Command: "agent", AgentCommand: "checks"}, true},
		{cli.Options{Command: "agent", AgentCommand: "diff"}, true},
	} {
		if got := refused(testCase.options); got != testCase.refused {
			t.Errorf("%+v refused: %v", testCase.options, got)
		}
	}
	invocation.parent.Role = core.RolePrimary
	invocation.options = cli.Options{Command: "settings", SettingsOperation: "set"}
	var exitError *exitcode.Error
	err := authorize(invocation, findCommand(commandTable, "settings"))
	if !errors.As(err, &exitError) || exitError.Code != core.ExitRefused || !strings.Contains(err.Error(), helpPointer) {
		t.Fatalf("primary agent's settings write: %v", err)
	}
}

// TestRemediesFitTheReader protects the advice appended to known errors: each reader gets its own wording, the exit code and the original error survive, and an error without a remedy is returned unchanged.
func TestRemediesFitTheReader(t *testing.T) {
	for _, candidate := range remedies {
		cause := fmt.Errorf("explanation: %w", candidate.cause)
		for _, agent := range []bool{false, true} {
			want := candidate.human
			if agent {
				want = candidate.agent
			}
			err := advise(exitcode.With(core.ExitUsage, cause), agent)
			var exitError *exitcode.Error
			if !errors.As(err, &exitError) || exitError.Code != core.ExitUsage || !errors.Is(err, candidate.cause) || err.Error() != cause.Error()+"; "+want {
				t.Errorf("agent=%v: %v", agent, err)
			}
		}
	}
	plain := errors.New("no remedy")
	if advise(plain, true) != plain { //nolint:errorlint // the test checks that the same error value comes back

		t.Fatal("an error without a remedy changed")
	}
	// A person reads the cause followed by the command that fixes it.
	for _, testCase := range []struct {
		err  error
		want string
	}{
		{prompt.ErrFrozenTools, "unsupported frozen tool contract; use uio clear to start a new conversation"},
		{fmt.Errorf("skill %q is %w", "lint", prompt.ErrSkillNotInCatalog), `skill "lint" is not in this conversation's initial catalog; check the name or use uio clear to discover skills again`},
		{openaiauth.ErrNotSignedIn, "not signed in; run uio login chatgpt"},
		// Plan usage errors keep their identifiers before the remedy, and an invalid sign-in gets the sign-in remedy.
		{openaiauth.PlanFailure(429, "subscription_sharing_usage_limit_exceeded", "req_1", ""), "ChatGPT plan usage limit reached (HTTP 429, subscription_sharing_usage_limit_exceeded, request req_1); see your usage and when it resets at https://chatgpt.com/settings/usage, or use an API key with --model openai/MODEL"},
		{openaiauth.PlanFailure(401, "subscription_sharing_invalid_user", "", ""), "ChatGPT sign-in is no longer valid: not signed in (HTTP 401, subscription_sharing_invalid_user); run uio login chatgpt"},
		{openaiauth.ErrPlanNotGranted, "ChatGPT plan usage was not allowed at sign-in; run uio login chatgpt again and allow ChatGPT plan usage, or set OPENAI_API_KEY and use --model openai/MODEL"},
	} {
		if got := advise(testCase.err, false).Error(); got != testCase.want {
			t.Errorf("got %q, want %q", got, testCase.want)
		}
	}
}
