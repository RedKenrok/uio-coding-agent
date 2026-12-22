package report

import (
	"context"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// List keeps the store's activity order and filters before grouping, so a matching subagent can appear without its parent.
func (reporter Reporter) List(ctx context.Context, attachedKey, project string) error {
	conversationStore := reporter.Store
	all, err := reporter.conversations(ctx)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	conversations := all
	if project != "" {
		conversations = nil
		matches := projectFilter(project)
		for _, conversation := range all {
			if matches(conversation.WorkDir) {
				conversations = append(conversations, conversation)
			}
		}
	}
	views := make([]conversationView, len(conversations))
	for index, conversation := range conversations {
		if reporter.Parent != nil && conversation.Origin == "fork" {
			conversation.ParentID = ""
		}
		views[index] = viewOf(conversation)
	}
	return reporter.Write(struct {
		Conversations []conversationView `json:"conversations"`
	}{views}, func() error {
		if project != "" && len(conversations) == 0 {
			return reporter.Presentation.Print("No conversations in this project.\n")
		}
		var attached string
		var prompts map[string]string
		if reporter.Parent == nil {
			if attached, err = conversationStore.Attached(ctx, attachedKey); err != nil {
				return err
			}
			if prompts, err = conversationStore.FirstPrompts(ctx); err != nil {
				return err
			}
		}
		// A printed prefix must still select one conversation when used without --project.
		ids := make([]string, 0, len(all))
		for _, conversation := range all {
			ids = append(ids, conversation.ID)
		}
		printTree(reporter.Presentation, conversations, attached, prompts, ids)
		return nil
	})
}

// printTree lists conversations with subagents indented under their parent. The attached conversation is marked with "*" so a shell user can see where the next prompt goes.
func printTree(presentation *output.Presentation, conversations []store.Conversation, attached string, prompts map[string]string, ids []string) {
	children := map[string][]store.Conversation{}
	listed := map[string]bool{}
	for _, conversation := range conversations {
		listed[conversation.ID] = true
		if conversation.Origin == "subagent" {
			children[conversation.ParentID] = append(children[conversation.ParentID], conversation)
		}
	}
	now := time.Now()
	rows := [][]string{}
	var add func(store.Conversation, int)
	add = func(conversation store.Conversation, depth int) {
		marker := " "
		if conversation.ID == attached {
			marker = "*"
		}
		name := conversation.Name
		if name == "" {
			name = "(unnamed)"
		}
		if conversation.Origin == "subagent" {
			name = "subagent " + name
		}
		name = strings.Repeat("  ", depth) + name
		rows = append(rows, []string{marker, name, store.ShortPrefix(conversation.ID, ids...), Ago(conversation.LastActive, now), snippet(prompts[conversation.ID], 50)})
		for _, child := range children[conversation.ID] {
			add(child, depth+1)
		}
	}
	// A subagent whose parent is not in the list is shown at the top level, so it does not disappear.
	for _, conversation := range conversations {
		if conversation.Origin != "subagent" || !listed[conversation.ParentID] {
			add(conversation, 0)
		}
	}
	if len(rows) == 0 {
		presentation.Println("No conversations yet. Start one with uio \"PROMPT\".")
		return
	}
	for _, line := range Table(rows) {
		presentation.Println(line)
	}
}

// conversations also scopes the set used to shorten IDs in status and history.
func (reporter Reporter) conversations(ctx context.Context) ([]store.Conversation, error) {
	if reporter.Parent == nil {
		return reporter.Store.List(ctx)
	}
	return reporter.Store.Family(ctx, reporter.Parent.Conversation)
}
