package openaichat

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// reasoningDetail is one item of reasoning_details as it streams. An item stays as it arrived until a fragment merges into it; from then on fields holds it decoded and text the merged text or summary, which is encoded once at the end.
type reasoningDetail struct {
	raw    json.RawMessage
	fields map[string]json.RawMessage
	merged bool
	// field is the name of the merged text: text or summary.
	field string
	text  strings.Builder
}

// reasoningDetails is the list of reasoning items of a response.
type reasoningDetails []*reasoningDetail

// stringField returns a string field of a detail. Optional absent or non-string metadata compares as empty and is never replayed here.
func stringField(detail map[string]json.RawMessage, key string) string {
	var text string
	_ = json.Unmarshal(detail[key], &text)
	return text
}

// add adds one streamed reasoning detail to the list. OpenRouter streams consecutive text and summary fragments with reused indices, so fragments of the same type (and the same id, when both have one) are merged into one item. Encrypted items are separate opaque blocks and are never merged.
func (details *reasoningDetails) add(item json.RawMessage) error {
	var current map[string]json.RawMessage
	if err := json.Unmarshal(item, &current); err != nil || current == nil {
		return errors.New("invalid reasoning detail")
	}
	detailType := stringField(current, "type")
	if len(*details) == 0 || detailType != "reasoning.text" && detailType != "reasoning.summary" {
		*details = append(*details, &reasoningDetail{raw: item})
		return nil
	}
	previous := (*details)[len(*details)-1]
	if previous.fields == nil {
		if err := json.Unmarshal(previous.raw, &previous.fields); err != nil {
			return err
		}
	}
	if stringField(previous.fields, "type") != detailType {
		*details = append(*details, &reasoningDetail{raw: item})
		return nil
	}
	oldID, newID := stringField(previous.fields, "id"), stringField(current, "id")
	if oldID != "" && newID != "" && oldID != newID {
		*details = append(*details, &reasoningDetail{raw: item})
		return nil
	}
	field := "text"
	if detailType == "reasoning.summary" {
		field = "summary"
	}
	if !previous.merged {
		previous.merged, previous.field = true, field
		previous.text.WriteString(stringField(previous.fields, field))
	}
	previous.text.WriteString(stringField(current, field))
	for key, value := range current {
		if key == field || key == "index" {
			continue
		}
		existing := previous.fields[key]
		if len(existing) == 0 || string(existing) == "null" || string(existing) == `""` {
			previous.fields[key] = value
		}
	}
	return nil
}

// encode returns the items as the replay keeps them: an item nothing merged into as it arrived, and a merged one encoded with its whole text.
func (details reasoningDetails) encode() ([]json.RawMessage, error) {
	encoded := make([]json.RawMessage, 0, len(details))
	for _, detail := range details {
		if !detail.merged {
			encoded = append(encoded, detail.raw)
			continue
		}
		text, err := textutil.EncodeJSON(detail.text.String())
		if err != nil {
			return nil, err
		}
		detail.fields[detail.field] = text
		item, err := textutil.EncodeJSON(detail.fields)
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, item)
	}
	return encoded, nil
}
