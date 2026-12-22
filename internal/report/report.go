// Package report holds the read-only views of stored conversations (status, list, history and usage) and the text formatting they share with other commands. A view reads the store and writes through the invocation's presentation; it changes nothing.
package report

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
)

// Reporter is where a view reads from and writes to. JSON selects the machine-readable form of every view, which --json asks.
type Reporter struct {
	Parent       *store.Parent
	Store        *store.Store
	Presentation *output.Presentation
	JSON         bool
	// Subscription tells whether a provider is used through a subscription, so a usage object prices its requests at their API equivalent; nil treats every provider as billed per token.
	Subscription func(provider string) bool
}

// resultVersion is the schema_version of every result. A result type whose shape changes in a way old readers cannot follow gets its own, higher version; the others keep theirs.
const resultVersion = 1

// versioned encodes value, which must be a JSON object, with schema_version as its first member, so every result can grow without breaking readers.
func versioned(value any) ([]byte, error) {
	encoded, err := textutil.EncodeJSON(value)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(encoded, []byte("{")) {
		return nil, errors.New("a JSON result must be an object")
	}
	prefix := fmt.Appendf(nil, `{"schema_version":%d`, resultVersion)
	if !bytes.Equal(encoded, []byte("{}")) {
		prefix = append(prefix, ',')
	}
	return append(prefix, encoded[1:]...), nil
}

// Versioned encodes a result as the JSON object --json prints, with its schema_version, so other outputs can embed the same object.
func Versioned(value any) ([]byte, error) { return versioned(value) }

// Write writes value as JSON when --json was given and the text form otherwise, so every command chooses between them the same way. A failure to write exits with a failure code.
func (reporter Reporter) Write(value any, text func() error) error {
	var err error
	switch {
	case reporter.JSON:
		var encoded []byte
		if encoded, err = versioned(value); err != nil {
			break
		}
		if reporter.Parent != nil && reporter.Store != nil {
			settings, readErr := reporter.Store.CurrentSettings(context.Background(), *reporter.Parent)
			if readErr != nil {
				return exitcode.With(core.ExitFailure, readErr)
			}
			// A truncated JSON object cannot be consumed. Leave room for the tool label and a newline.
			if settings.ToolOutput > 0 && !tokens.Within(tokens.Family(settings.Tokenizer), string(encoded), max(0, settings.ToolOutput-32)) {
				return exitcode.With(core.ExitUsage, errors.New("report exceeds the tool output limit; narrow the query or request a smaller page"))
			}
		}
		err = reporter.Presentation.Print(string(encoded) + "\n")
	default:
		err = text()
	}
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	return nil
}

// Report sums requests into a usage object, pricing subscription requests at their API equivalent.
func (reporter Reporter) Report(requests []store.LedgerRequest) core.UsageReport {
	return store.Report(requests, reporter.Subscription)
}

// conversationRef is how a result names the conversation it changed or attached: its ID and its name, which is null for an unnamed conversation.
type conversationRef struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
}

// Conversation prints a state change as a sentence, or with --json as {"conversation":{"id","name"}}, the form every command that changes or attaches a conversation shares.
func (reporter Reporter) Conversation(conversation store.Conversation, sentence string) error {
	return reporter.Write(ConversationResult(conversation), func() error {
		reporter.Presentation.Println(sentence)
		return nil
	})
}

// ConversationChange is the result of a command that changes or attaches one conversation; delete --purge embeds it and adds what the purge left behind.
type ConversationChange struct {
	Conversation conversationRef `json:"conversation"`
}

// ConversationResult is the result that names conversation.
func ConversationResult(conversation store.Conversation) ConversationChange {
	return ConversationChange{conversationRef{conversation.ID, nullable(conversation.Name)}}
}
