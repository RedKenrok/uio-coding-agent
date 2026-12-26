package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCompactFocusNote verifies that uio compact "FOCUS" passes the focus note into the summary request while uio compact without a note keeps the default request unchanged.
func TestCompactFocusNote(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "--tools=off", "first migration step")
	fixture.run(0, "--tools=off", "second migration step")
	fixture.run(0, "name", "plain")
	fixture.run(0, "fork", "focused")

	plainRequestPath := filepath.Join(filepath.Dir(fixture.dataDirectory), "compact-plain.json")
	plainCommand := fixture.command("compact", "-c", "plain")
	plainCommand.Env = append(plainCommand.Env, "UIO_TEST_REQUEST="+plainRequestPath)
	if output, err := plainCommand.CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	plainBytes, err := os.ReadFile(plainRequestPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plainBytes), "Focus:") {
		t.Fatalf("plain compact unexpectedly included a focus note: %s", string(plainBytes))
	}

	focusedRequestPath := filepath.Join(filepath.Dir(fixture.dataDirectory), "compact-focused.json")
	focusedCommand := fixture.command("compact", "-c", "focused", "keep the migration findings")
	focusedCommand.Env = append(focusedCommand.Env, "UIO_TEST_REQUEST="+focusedRequestPath)
	if output, err := focusedCommand.CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	focusedBytes, err := os.ReadFile(focusedRequestPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(focusedBytes), "keep the migration findings") {
		t.Fatalf("focused compact request did not include the focus note: %s", string(focusedBytes))
	}
}

// TestSearchForPeoplePagingConversationAndNames verifies human paging past 20 results, per-conversation search across turn 1 and turn 64 with forkable event IDs, and matching conversations by name.
func TestSearchForPeoplePagingConversationAndNames(t *testing.T) {
	fixture := setup(t)

	// Create 22 conversations matching "pagingword" so the default page size of 20 requires paging with --after.
	for index := 1; index <= 22; index++ {
		fixture.run(0, "--new", "--tools=off", fmt.Sprintf("pagingword item %02d", index))
	}
	type pagedSearchResult struct {
		Matches []struct {
			Conversation struct {
				ID   string  `json:"id"`
				Name *string `json:"name"`
			} `json:"conversation"`
			Role    string `json:"role"`
			EventID string `json:"event_id"`
			Excerpt struct {
				Match string `json:"match"`
			} `json:"excerpt"`
		} `json:"matches"`
		Total      int     `json:"total"`
		NextCursor *string `json:"next_cursor"`
	}
	runSearch := func(arguments ...string) pagedSearchResult {
		t.Helper()
		output, _ := fixture.run(0, append(append([]string{"search"}, arguments...), "--json")...)
		var result pagedSearchResult
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatal(err, output)
		}
		return result
	}

	pageOne := runSearch("pagingword")
	if pageOne.Total != 22 || len(pageOne.Matches) != 20 || pageOne.NextCursor == nil || *pageOne.NextCursor == "" {
		t.Fatalf("unexpected first page: total=%d len=%d cursor=%v", pageOne.Total, len(pageOne.Matches), pageOne.NextCursor)
	}
	pageTwo := runSearch("pagingword", "--after", *pageOne.NextCursor)
	if pageTwo.Total != 22 || len(pageTwo.Matches) != 2 || pageTwo.NextCursor != nil {
		t.Fatalf("unexpected second page: total=%d len=%d cursor=%v", pageTwo.Total, len(pageTwo.Matches), pageTwo.NextCursor)
	}
	textPageOne, _ := fixture.run(0, "search", "pagingword")
	shortCursor := (*pageOne.NextCursor)[:min(12, len(*pageOne.NextCursor))]
	if !strings.Contains(textPageOne, "--after "+shortCursor) {
		t.Fatalf("text output did not print --after cursor hint (%s):\n%s", shortCursor, textPageOne)
	}
	pageTwoFromShort := runSearch("pagingword", "--after", shortCursor)
	if len(pageTwoFromShort.Matches) != 2 {
		t.Fatalf("short cursor from text hint did not return remaining 2 matches: %+v", pageTwoFromShort)
	}

	// Verify matching a conversation by name when none of its messages contain the query.
	fixture.run(0, "--name", "migration-notes", "--tools=off", "completely unrelated message body")
	nameResult := runSearch("migration-notes")
	if nameResult.Total != 1 || len(nameResult.Matches) != 1 || nameResult.Matches[0].Role != "name" || nameResult.Matches[0].Excerpt.Match != "migration-notes" {
		t.Fatalf("expected conversation name match, got %+v", nameResult)
	}
	nameText, _ := fixture.run(0, "search", "migration-notes")
	if !strings.Contains(nameText, "name: [migration-notes]") {
		t.Fatalf("expected name snippet in text output, got:\n%s", nameText)
	}

	// Verify per-conversation search returns both turn 1 and turn 64 with forkable event IDs.
	fixture.run(0, "clear")
	fixture.run(0, "--tools=off", "turn 1 holds needleword")
	fixture.run(0, "name", "longrun")
	for turn := 2; turn <= 63; turn++ {
		fixture.run(0, "--tools=off", fmt.Sprintf("filler turn %d", turn))
	}
	fixture.run(0, "--tools=off", "turn 64 also holds needleword")

	conversationMatches := runSearch("-c", "longrun", "needleword")
	// fake/echo repeats each prompt in its answer, so turn 1 and turn 64 each produce a user match and an assistant match.
	if conversationMatches.Total != 4 || len(conversationMatches.Matches) != 4 {
		t.Fatalf("expected 4 matches in longrun (turn 1 and turn 64 user/assistant), got %+v", conversationMatches)
	}
	turn64EventID := conversationMatches.Matches[2].EventID
	if turn64EventID == "" || turn64EventID == conversationMatches.Matches[0].EventID {
		t.Fatalf("expected distinct event IDs for turn 1 and turn 64: %+v", conversationMatches.Matches)
	}
	fixture.run(0, "fork", "before-turn-64", "--at", turn64EventID)
	history, _ := fixture.run(0, "history")
	if !strings.Contains(history, "turn 1 holds needleword") || strings.Contains(history, "turn 64 also holds needleword") {
		t.Fatalf("fork --at turn 64 did not land right before turn 64:\n%s", history)
	}
}
