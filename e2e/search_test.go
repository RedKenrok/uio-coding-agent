package e2e

import (
	"encoding/json"
	"strings"
	"testing"
)

// searchResult is the part of "uio search --json" the test reads.
type searchResult struct {
	Matches []struct {
		Conversation struct {
			ID string `json:"id"`
		} `json:"conversation"`
		Role    string   `json:"role"`
		EventID string   `json:"event_id"`
		Forks   []string `json:"forks"`
		Excerpt struct {
			Match string `json:"match"`
		} `json:"excerpt"`
	} `json:"matches"`
	Total int `json:"total"`
}

// TestSearch finds a user message and a final answer, reports history a fork inherited for its parent with the fork named, leaves tool output and deleted conversations out, and is refused to agents. --commands finds the commands of runs instead, and the event ID of a match is a fork point: a fork there leaves out the run that holds the match, even when that run is the first of its conversation.
func TestSearch(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "fake:tools look at the Rate Limit")
	fixture.run(0, "name", "base")
	base := fixture.status()
	fixture.run(0, "fork", "alt")
	alternative := fixture.status()
	fixture.run(0, "--tools=off", "try a token bucket")
	search := func(query ...string) searchResult {
		t.Helper()
		output, _ := fixture.run(0, append(append([]string{"search"}, query...), "--json")...)
		var result searchResult
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatal(err, output)
		}
		return result
	}

	result := search(`"rate limit"`)
	if result.Total != 1 || result.Matches[0].Conversation.ID != base.ID || result.Matches[0].Role != "user" || result.Matches[0].Excerpt.Match != "Rate Limit" || len(result.Matches[0].Forks) != 1 || result.Matches[0].Forks[0] != alternative.ID {
		t.Fatalf("%+v", result)
	}
	if result = search("tools", "finished"); result.Total != 1 || result.Matches[0].Role != "assistant" {
		t.Fatalf("%+v", result)
	}
	if result = search("bucket"); result.Total != 1 || result.Matches[0].Conversation.ID != alternative.ID || len(result.Matches[0].Forks) != 0 {
		t.Fatalf("%+v", result)
	}
	// The fake tool runs pwd, whose output holds the project folder; tool output is not searched.
	if result = search("project"); result.Total != 0 {
		t.Fatalf("%+v", result)
	}
	output, _ := fixture.run(0, "search", "rate")
	if !strings.Contains(output, "base") || !strings.Contains(output, "event ") || !strings.Contains(output, "user: fake:tools look at the [Rate] Limit") || !strings.Contains(output, "also in fork: alt") {
		t.Fatal(output)
	}
	if result = search("--commands", "pwd"); result.Total != 1 || result.Matches[0].Conversation.ID != base.ID || result.Matches[0].Role != "command" || result.Matches[0].Excerpt.Match != "pwd" {
		t.Fatalf("%+v", result)
	}
	if result = search("--commands", "rate"); result.Total != 0 {
		t.Fatalf("messages must not match a command search: %+v", result)
	}

	bucket := search("bucket").Matches[0].EventID
	fixture.run(0, "fork", "before-bucket", "--at", bucket)
	if history, _ := fixture.run(0, "history"); !strings.Contains(history, "Rate Limit") || strings.Contains(history, "bucket") {
		t.Fatal("the fork must keep the inherited run and leave out the matched one:", history)
	}
	fixture.run(0, "continue", base.ID)
	fixture.run(0, "fork", "before-rate", "--at", search(`"rate limit"`).Matches[0].EventID)
	if history, _ := fixture.run(0, "history"); strings.Contains(history, "Rate Limit") {
		t.Fatal("a fork before the first run must hold none of its events:", history)
	}

	fixture.run(0, "--new", "--tools=off", "a secret plan")
	if result = search("secret"); result.Total != 1 {
		t.Fatalf("%+v", result)
	}
	fixture.run(0, "delete", result.Matches[0].Conversation.ID)
	if result = search("secret"); result.Total != 0 {
		t.Fatalf("%+v", result)
	}
	if output, _ = fixture.run(0, "search", "secret"); output != "No conversation matches.\n" {
		t.Fatal(output)
	}
	fixture.run(2, "search")
	fixture.run(2, "search", `"unclosed`)
}
