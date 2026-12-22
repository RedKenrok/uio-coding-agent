package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// testInvocation returns an invocation backed by a fresh store with one attached conversation, so handlers can run without their own storage setup.
func testInvocation(t *testing.T) (*invocation, store.Conversation) {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	conversationStore, err := store.Open(context.Background(), directory, storeOptions(nil, prompt.Contract(8)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conversationStore.Close(); err != nil {
			t.Error(err)
		}
	})
	route := procinfo.Route{Key: "app-test"}
	conversation, err := conversationStore.Select(context.Background(), route, store.Selection{}, true)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := models.Load(config.Loaded{Settings: config.Defaults()})
	if err != nil {
		t.Fatal(err)
	}
	catalog.Tools.Enabled, catalog.Limits.MaxSteps = false, 7
	// Handlers run against this store directly, so commands skip their own storage setup.
	commands := slices.Clone(commandTable)
	for index := range commands {
		commands[index].prepare = nil
	}
	return &invocation{ctx: context.Background(), store: conversationStore, route: route, catalog: catalog, commands: commands, presentation: output.NewPresentation("plain", os.Stdout, os.Stderr, false)}, conversation
}

// TestDispatchAndAgentRefusals protects the dispatch path end to end: a handler runs against the store, unknown commands are usage errors for people and agents, and every command without an agent policy is refused inside an agent run.
func TestDispatchAndAgentRefusals(t *testing.T) {
	invocation, conversation := testInvocation(t)
	invocation.options.Command = "name"
	invocation.options.NewName = "renamed"
	if err := dispatch(invocation); err != nil {
		t.Fatal(err)
	}
	got, err := invocation.store.Select(invocation.ctx, invocation.route, store.Selection{Ref: "renamed"}, false)
	if err != nil || got.ID != conversation.ID {
		t.Fatalf("handler did not rename the attached conversation: %v %v", got, err)
	}
	for _, agent := range []bool{false, true} {
		invocation.route.Agent = agent
		invocation.options.Command = "unknown"
		var exitError *exitcode.Error
		if err := dispatch(invocation); !errors.As(err, &exitError) || exitError.Code != core.ExitUsage {
			t.Fatalf("dispatch error: %v, want usage", err)
		}
	}
	for _, candidate := range commandTable {
		if candidate.agent != nil {
			continue
		}
		invocation.route.Agent = false
		invocation.parent = &store.Parent{}
		invocation.options.Command = candidate.Name
		var exitError *exitcode.Error
		if err := dispatch(invocation); !errors.As(err, &exitError) || exitError.Code != core.ExitRefused {
			t.Fatalf("%s was allowed in agent context: %v", candidate.Name, err)
		}
	}
	invocation.options = cli.Options{Command: "settings", SettingsOperation: "set"}
	var exitError *exitcode.Error
	if err := dispatch(invocation); !errors.As(err, &exitError) || exitError.Code != core.ExitRefused {
		t.Fatalf("settings write allowed in agent context: %v", err)
	}
}

// TestMissingConversationMessage protects the error of a command that needs a conversation when none is attached, or none has the given name: it names what is missing and the next step, instead of the database driver's "no rows in result set".
func TestMissingConversationMessage(t *testing.T) {
	invocation, _ := testInvocation(t)
	invocation.route = procinfo.Route{Key: "unattached-shell"}
	invocation.options.Command = "history"
	_, err := selectConversation(invocation)
	var exitError *exitcode.Error
	if !errors.As(err, &exitError) || exitError.Code != core.ExitUsage || !strings.Contains(err.Error(), "no conversation is attached to this shell") {
		t.Fatal(err)
	}
	invocation.options.Name = "nobody"
	if _, err = selectConversation(invocation); err == nil || !strings.Contains(err.Error(), `no conversation is named "nobody"`) {
		t.Fatal(err)
	}
	invocation.options.Name, invocation.options.Conversation = "", "zzzz"
	if _, err = selectConversation(invocation); err == nil || !strings.Contains(err.Error(), `no conversation matches "zzzz"`) {
		t.Fatal(err)
	}
}
