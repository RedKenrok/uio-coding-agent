package report

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/search"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// searchRows is how many matching conversations a search shows. A query that matches more is too broad to read through, so the rest are only counted.
const searchRows = 20

// excerptWidth is how many terminal cells an excerpt takes, so a row fits an 80-column terminal after its indent and role.
const excerptWidth = 64

// searchMatch is one row of "uio search": the conversation that stores the matched message, the excerpt around the match, and the forks that inherit the message.
type searchMatch struct {
	Conversation conversationView `json:"conversation"`
	Role         string           `json:"role"`
	EventID      string           `json:"event_id"`
	Excerpt      search.Excerpt   `json:"excerpt"`
	Forks        []string         `json:"forks"`
}

// searchResult is the JSON of "uio search": the rows shown, total matching items, and optional next_cursor when more pages remain.
type searchResult struct {
	Matches    []searchMatch `json:"matches"`
	Total      int           `json:"total"`
	NextCursor *string       `json:"next_cursor,omitempty"`
}

// Search lists the conversations whose user messages, answers or names match query, or with commands set their Bash commands, most recently active first. after and limit page past the default 20 rows.
func (reporter Reporter) Search(ctx context.Context, query search.Query, project string, commands bool, after string, limit int) error {
	found, err := reporter.Store.Search(ctx, query.Find, commands)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	if project != "" {
		matches := projectFilter(project)
		kept := found[:0]
		for _, match := range found {
			if matches(match.Conversation.WorkDir) {
				kept = append(kept, match)
			}
		}
		found = kept
	}
	total := len(found)
	pageStart := 0
	if after != "" {
		located := -1
		for index, match := range found {
			if strings.HasPrefix(match.Conversation.ID, after) || (match.Key != "" && strings.HasPrefix(match.Key, after)) {
				located = index
				break
			}
		}
		if located < 0 {
			return exitcode.With(core.ExitUsage, fmt.Errorf("cursor %q not found in search results", after))
		}
		pageStart = located + 1
	}
	pageSize := searchRows
	if limit > 0 {
		pageSize = limit
	}
	remaining := found[min(pageStart, len(found)):]
	page := remaining[:min(len(remaining), pageSize)]
	result := searchResult{Matches: []searchMatch{}, Total: total}
	for _, match := range page {
		result.Matches = append(result.Matches, buildSearchMatchRow(match))
	}
	more := len(remaining) - len(page)
	if more > 0 && len(page) > 0 {
		cursor := page[len(page)-1].Conversation.ID
		result.NextCursor = &cursor
	}
	return reporter.Write(result, func() error {
		conversations, err := reporter.Store.List(ctx)
		if err != nil {
			return err
		}
		reporter.printSearch(ctx, result, conversations, page, more)
		return nil
	})
}

// SearchConversation lists every matching message (or command) inside one conversation, with event IDs ready for "uio fork --at", supporting --after and --limit paging.
func (reporter Reporter) SearchConversation(ctx context.Context, conversation store.Conversation, query search.Query, commands bool, after string, limit int) error {
	found, err := reporter.Store.SearchConversation(ctx, conversation, query.Find, commands)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	total := len(found)
	pageStart := 0
	if after != "" {
		located := -1
		for index, match := range found {
			if strings.HasPrefix(match.Key, after) {
				located = index
				break
			}
		}
		if located < 0 {
			return exitcode.With(core.ExitUsage, fmt.Errorf("event %q not found in search results", after))
		}
		pageStart = located + 1
	}
	pageSize := searchRows
	if limit > 0 {
		pageSize = limit
	}
	remaining := found[min(pageStart, len(found)):]
	page := remaining[:min(len(remaining), pageSize)]
	result := searchResult{Matches: []searchMatch{}, Total: total}
	for _, match := range page {
		result.Matches = append(result.Matches, buildSearchMatchRow(match))
	}
	more := len(remaining) - len(page)
	if more > 0 && len(page) > 0 {
		cursor := page[len(page)-1].Key
		result.NextCursor = &cursor
	}
	return reporter.Write(result, func() error {
		reporter.printConversationSearch(ctx, conversation, result, more)
		return nil
	})
}

// buildSearchMatchRow converts one store.SearchMatch into its presentation and JSON row.
func buildSearchMatchRow(match store.SearchMatch) searchMatch {
	row := searchMatch{Conversation: viewOf(match.Conversation), Role: "user", EventID: match.Key, Excerpt: search.Cut(match.Text, match.Start, match.End, excerptWidth), Forks: []string{}}
	switch {
	case match.NameMatch:
		row.Role = "name"
	case match.Command:
		row.Role = "command"
	case match.Kind == core.EventAssistantTurn:
		row.Role = "assistant"
	}
	for _, fork := range match.Forks {
		row.Forks = append(row.Forks, fork.ID)
	}
	return row
}

// printSearch writes each match as a row with the conversation's short ID, name, folder, last activity and the matched event, which "uio fork --at" accepts, then the excerpt and the forks that share it. conversations are every live conversation, which the short IDs must tell apart.
func (reporter Reporter) printSearch(ctx context.Context, result searchResult, conversations []store.Conversation, found []store.SearchMatch, more int) {
	presentation := reporter.Presentation
	if result.Total == 0 {
		presentation.Println("No conversation matches.")
		return
	}
	if len(result.Matches) == 0 {
		presentation.Println("No more matches.")
		return
	}
	ids := make([]string, 0, len(conversations))
	for _, conversation := range conversations {
		ids = append(ids, conversation.ID)
	}
	short := shortIDs(ids)
	now := time.Now()
	var rows [][]string
	for index, match := range result.Matches {
		conversation := found[index].Conversation
		name := conversation.Name
		if name == "" {
			name = "(unnamed)"
		}
		if conversation.Origin == "subagent" {
			name = "subagent " + name
		}
		eventColumn := ""
		if match.EventID != "" {
			// A failed lookup only costs brevity, so the row shows the whole key instead.
			event, err := reporter.Store.ShortEventKey(ctx, match.EventID)
			if err != nil {
				event = match.EventID
			}
			eventColumn = "event " + event
		}
		rows = append(rows, []string{short[conversation.ID], name, homeRelative(conversation.WorkDir), Ago(conversation.LastActive, now), eventColumn})
	}
	for index, line := range Table(rows) {
		if index > 0 {
			presentation.Println("")
		}
		match := result.Matches[index]
		presentation.Println(line)
		presentation.PrintMarked("  "+match.Role+": "+match.Excerpt.Before, match.Excerpt.Match, match.Excerpt.After)
		if len(match.Forks) > 0 {
			var forks []string
			for _, fork := range found[index].Forks {
				if fork.Name != "" {
					forks = append(forks, fork.Name)
				} else {
					forks = append(forks, short[fork.ID])
				}
			}
			presentation.Println("  also in " + Plural(len(forks), "fork", "forks") + ": " + strings.Join(forks, ", "))
		}
	}
	if more > 0 {
		presentation.Println("")
		nextHint := "Add words to narrow the search, or --project."
		if result.NextCursor != nil {
			nextHint = fmt.Sprintf("Use --after %s for the next page, or --project.", (*result.NextCursor)[:min(12, len(*result.NextCursor))])
		}
		presentation.Println(fmt.Sprintf("%d more %s matched. %s", more, Plural(more, "conversation", "conversations"), nextHint))
	}
}

// printConversationSearch prints every match within a single conversation with short event IDs ready for "uio fork --at".
func (reporter Reporter) printConversationSearch(ctx context.Context, conversation store.Conversation, result searchResult, more int) {
	presentation := reporter.Presentation
	if result.Total == 0 {
		presentation.Println("No match in " + ConversationLabel(ctx, reporter.Store, conversation) + ".")
		return
	}
	if len(result.Matches) == 0 {
		presentation.Println("No more matches.")
		return
	}
	presentation.Println(ConversationLabel(ctx, reporter.Store, conversation) + ":")
	for _, match := range result.Matches {
		event, err := reporter.Store.ShortEventKey(ctx, match.EventID)
		if err != nil {
			event = match.EventID
		}
		presentation.PrintMarked("  event "+event+"  "+match.Role+": "+match.Excerpt.Before, match.Excerpt.Match, match.Excerpt.After)
	}
	if more > 0 {
		presentation.Println("")
		nextHint := ""
		if result.NextCursor != nil {
			event, err := reporter.Store.ShortEventKey(ctx, *result.NextCursor)
			if err != nil {
				event = *result.NextCursor
			}
			nextHint = " Use --after " + event + " for the next page."
		}
		presentation.Println(fmt.Sprintf("%d more %s.%s", more, Plural(more, "match", "matches"), nextHint))
	}
}

// homeRelative writes a folder inside the home folder as ~/..., so rows stay narrow.
func homeRelative(directory string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return directory
	}
	if directory == home {
		return "~"
	}
	if relative, ok := strings.CutPrefix(directory, home+string(filepath.Separator)); ok {
		return "~/" + relative
	}
	return directory
}
