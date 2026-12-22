package report

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/search"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// inspectionPage keeps the cursor on the last returned event rather than the extra row used to detect another page.
type inspectionPage struct {
	Events []store.InspectionEvent `json:"events"`
	More   bool                    `json:"has_more"`
	Last   *string                 `json:"last_event_id"`
}

// HistoryPage counts a transcript turn once per run and events individually. A run can have several assistant turns between tools.
func (reporter Reporter) HistoryPage(ctx context.Context, conversation store.Conversation, view, run, after string, limit int) error {
	filter := store.InspectionFilter{Conversations: []string{conversation.ID}, Run: run, After: after}
	if conversation.Origin != "subagent" {
		family, err := reporter.Store.Family(ctx, conversation.ID)
		if err != nil {
			return err
		}
		for _, child := range family {
			if child.ID != conversation.ID {
				filter.Conversations = append(filter.Conversations, child.ID)
			}
		}
	}
	page := inspectionPage{Events: []store.InspectionEvent{}}
	turns := map[string]bool{}
	if limit == 0 {
		limit = 50
	}
	err := reporter.Store.WalkInspection(ctx, filter, func(event store.InspectionEvent) bool {
		if view != "events" && event.Text == "" {
			return true
		}
		if view == "events" && len(page.Events) >= limit || view != "events" && !turns[event.Run] && len(turns) >= limit {
			page.More = true
			return false
		}
		turns[event.Run] = true
		event.Text = textutil.Redact(event.Text)
		page.Events = append(page.Events, event)
		page.Last = nullable(event.Key)
		return true
	})
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	return reporter.Write(page, func() error {
		for _, event := range page.Events {
			reporter.Presentation.Println(strings.TrimSpace(fmt.Sprintf("%s %s %s %s %s", event.Key, event.Conversation, event.Run, event.Kind, event.Status+" "+event.Text)))
		}
		if page.More {
			reporter.Presentation.Println("More history: --after " + *page.Last)
		}
		return nil
	})
}

// SearchFamily filters authorized conversations by project before matching any event. Inherited results point to the visible fork, not its source.
func (reporter Reporter) SearchFamily(ctx context.Context, query search.Query, project string, commands bool, after string, limit int) error {
	family, err := reporter.conversations(ctx)
	if err != nil {
		return err
	}
	filter := store.InspectionFilter{Parent: reporter.Parent, Search: true, Commands: commands, After: after}
	matches := projectFilter(project)
	for _, conversation := range family {
		if project == "" || matches(conversation.WorkDir) {
			filter.Conversations = append(filter.Conversations, conversation.ID)
		}
	}
	if limit == 0 {
		limit = searchRows
	}
	if limit > 100 {
		return exitcode.With(core.ExitUsage, errors.New("search --limit must not exceed 100"))
	}
	// A match identifies the visible conversation and its evidence without naming unrelated forks.
	type hit struct {
		Conversation string         `json:"conversation_id"`
		Run          string         `json:"run_id"`
		Event        string         `json:"event_id"`
		Role         string         `json:"role"`
		Excerpt      search.Excerpt `json:"excerpt"`
	}
	result := struct {
		Matches []hit   `json:"matches"`
		Next    *string `json:"next_cursor"`
	}{Matches: []hit{}}
	err = reporter.Store.WalkInspection(ctx, filter, func(event store.InspectionEvent) bool {
		text := textutil.Redact(event.Text)
		start, end, found := query.Find(text)
		if !found {
			return true
		}
		if len(result.Matches) == limit {
			result.Next = nullable(result.Matches[limit-1].Event)
			return false
		}
		role := "user"
		if commands {
			role = "command"
		} else if event.Kind == core.EventAssistantTurn {
			role = "assistant"
		}
		result.Matches = append(result.Matches, hit{event.Conversation, event.Run, event.Key, role, search.Cut(text, start, end, excerptWidth)})
		return true
	})
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	return reporter.Write(result, func() error {
		for _, match := range result.Matches {
			reporter.Presentation.Println(fmt.Sprintf("%s run %s event %s %s: %s%s%s", match.Conversation, match.Run, match.Event, match.Role, match.Excerpt.Before, match.Excerpt.Match, match.Excerpt.After))
		}
		if len(result.Matches) == 0 {
			reporter.Presentation.Println("No matches.")
		}
		if result.Next != nil {
			reporter.Presentation.Println("More matches: --after " + *result.Next)
		}
		return nil
	})
}

// Checks shows attempts that actually ran. Older records cannot establish a pass merely because no failure was sent to the model.
func (reporter Reporter) Checks(ctx context.Context, conversation store.Conversation, run string) error {
	// Each run keeps its admitted check order even when execution stopped at the first failure.
	type checkRun struct {
		Run    string             `json:"run_id"`
		Status string             `json:"status"`
		Checks []core.CheckResult `json:"checks"`
	}
	result := struct {
		Runs []checkRun `json:"runs"`
	}{Runs: []checkRun{}}
	filter := store.InspectionFilter{Conversations: []string{conversation.ID}, Run: run, Checks: true}
	err := reporter.Store.WalkInspection(ctx, filter, func(event store.InspectionEvent) bool {
		if event.Kind == core.EventUserMessage {
			row := checkRun{Run: event.Run, Status: "not_yet_run", Checks: event.Checks}
			if len(row.Checks) == 0 {
				row.Checks = []core.CheckResult{}
				row.Status = "skipped"
			}
			result.Runs = append(result.Runs, row)
		} else if len(result.Runs) > 0 {
			row := &result.Runs[len(result.Runs)-1]
			if event.Run != row.Run || len(row.Checks) == 0 {
				return true
			}
			if event.Checks == nil {
				row.Status = "unavailable"
				for i := range row.Checks {
					row.Checks[i].Status = row.Status
				}
				return true
			}
			row.Checks = event.Checks
			row.Status = "skipped"
			for _, check := range row.Checks {
				if check.Status != "skipped" {
					row.Status = check.Status
				}
				if check.Status == "failed" || check.Status == "unavailable" {
					break
				}
			}
		}
		return true
	})
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	return reporter.Write(result, func() error {
		for _, row := range result.Runs {
			reporter.Presentation.Println(row.Run + " " + row.Status)
			for _, check := range row.Checks {
				code := ""
				if check.ExitCode != nil {
					code = fmt.Sprintf(", exit %d", *check.ExitCode)
				}
				reporter.Presentation.Println(fmt.Sprintf("  %s: %s (%d attempts%s)", check.Command, check.Status, check.Attempts, code))
			}
		}
		return nil
	})
}
