package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// prefixStep compares one POST with the POST before it in the same conversation. Previous is zero for a conversation's first POST, which has nothing to extend.
type prefixStep struct {
	Shared     int  `json:"shared_bytes"`
	Previous   int  `json:"previous_bytes"`
	KeyChanged bool `json:"cache_key_changed,omitempty"`
}

// AppendOnly reports whether the whole previous request is a prefix of this one, which is what a provider prompt cache needs to reuse everything it stored for the previous POST.
func (step prefixStep) AppendOnly() bool { return step.Shared == step.Previous }

// promptOrder serializes a request in the order a provider reads it for prompt caching: every field except the conversation items first (model, tools, system text or instructions, generation controls), then each item on its own line. Raw JSON field order differs per adapter and can put tools after the messages, so comparing raw bodies would report breaks that providers never see. prompt_cache_key only routes the request and is compared separately.
func promptOrder(body []byte) ([]byte, string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, "", err
	}
	key := string(fields["prompt_cache_key"])
	delete(fields, "prompt_cache_key")
	itemField := "messages"
	if _, ok := fields[itemField]; !ok {
		if _, ok := fields["input"]; ok {
			itemField = "input"
		} else if _, ok := fields["contents"]; ok {
			itemField = "contents"
		}
	}
	var items []json.RawMessage
	if raw, ok := fields[itemField]; ok {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, "", err
		}
	}
	delete(fields, itemField)
	// Marshalling a map sorts its keys, so the head is the same for equal settings.
	head, err := json.Marshal(fields)
	if err != nil {
		return nil, "", err
	}
	var buffer bytes.Buffer
	buffer.Write(head)
	for _, item := range items {
		buffer.WriteByte('\n')
		buffer.Write(item)
	}
	return buffer.Bytes(), key, nil
}

// sharedPrefix returns how many leading bytes the two requests have in common. A provider can only reuse its cache for that shared part.
func sharedPrefix(first, second []byte) int {
	length := min(len(first), len(second))
	for i := 0; i < length; i++ {
		if first[i] != second[i] {
			return i
		}
	}
	return length
}

// prefixSummary condenses the per-POST comparisons of the successful measured samples. Durations inside tool results change a few bytes between samples, so a break is listed with the smallest shared length any sample had at that POST.
type prefixSummary struct {
	Posts      int      `json:"posts"`
	Compared   int      `json:"compared"`
	AppendOnly int      `json:"append_only"`
	Breaks     []string `json:"breaks,omitempty"`
	KeyChanges []int    `json:"cache_key_changes,omitempty"`
}

// summarizePrefix folds the per-request prefix comparisons of all successful measured samples of one binary into a single summary.
func summarizePrefix(rows []sample, binary int) *prefixSummary {
	report := &prefixSummary{}
	type worst struct {
		step   prefixStep
		broken bool
		key    bool
	}
	var positions []worst
	for _, row := range rows {
		if row.Binary != binary || row.Warmup || row.Exit != row.ExpectedExit {
			continue
		}
		for i, step := range row.Prefix {
			if i == len(positions) {
				positions = append(positions, worst{step: step})
			}
			worstPosition := &positions[i]
			if !step.AppendOnly() && (!worstPosition.broken || step.Shared < worstPosition.step.Shared) {
				worstPosition.step, worstPosition.broken = step, true
			}
			worstPosition.key = worstPosition.key || step.KeyChanged
		}
	}
	report.Posts = len(positions)
	for i, worstPosition := range positions {
		if worstPosition.step.Previous == 0 {
			continue
		}
		report.Compared++
		if worstPosition.broken {
			report.Breaks = append(report.Breaks, fmt.Sprintf("%d:%d/%d", i+1, worstPosition.step.Shared, worstPosition.step.Previous))
		} else {
			report.AppendOnly++
		}
		if worstPosition.key {
			report.KeyChanges = append(report.KeyChanges, i+1)
		}
	}
	return report
}

// printPrefixSummary writes one line per arm. A break reads POST:shared/previous bytes.
func printPrefixSummary(writer io.Writer, report *prefixSummary) {
	breaks := "none"
	if len(report.Breaks) > 0 {
		breaks = strings.Join(report.Breaks, ",")
	}
	keys := "none"
	if len(report.KeyChanges) > 0 {
		posts := make([]string, len(report.KeyChanges))
		for i, post := range report.KeyChanges {
			posts[i] = fmt.Sprint(post)
		}
		keys = strings.Join(posts, ",")
	}
	_, _ = fmt.Fprintf(writer, "  prefix posts=%d compared=%d append_only=%d breaks=%s cache_key_changes=%s\n", report.Posts, report.Compared, report.AppendOnly, breaks, keys)
}
