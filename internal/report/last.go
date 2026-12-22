package report

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/schema"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// Last keeps stdout suitable for the same pipes as the original prompt, even when the latest attempt failed.
func (reporter Reporter) Last(ctx context.Context, conversation store.Conversation, prefix string) error {
	inspecting := ""
	if reporter.Parent != nil {
		inspecting = reporter.Parent.Run
	}
	answer, err := reporter.Store.AnswerBefore(ctx, conversation.ID, prefix, inspecting)
	switch {
	case errors.Is(err, store.ErrAmbiguousRun):
		return exitcode.With(core.ExitUsage, err)
	case errors.Is(err, store.ErrNotFound):
		if prefix != "" {
			return exitcode.With(core.ExitUsage, fmt.Errorf("no successful answer for run %s in this conversation; see uio history --runs", prefix))
		}
		return exitcode.With(core.ExitUsage, errors.New("no successful answer in this conversation"))
	case err != nil:
		return exitcode.With(core.ExitFailure, err)
	}
	result := struct {
		Conversation string          `json:"conversation_id"`
		Run          string          `json:"run_id"`
		Response     string          `json:"response"`
		Output       json.RawMessage `json:"output"`
	}{Conversation: conversation.ID, Run: answer.RunID, Response: answer.Text}
	text := answer.Text
	if answer.Structured {
		result.Output, err = schema.CompactAnswer(text)
		if err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
		text = string(result.Output)
	}
	if prefix == "" && answer.NewerPrompt {
		if err := reporter.Presentation.Line(output.Warning, "uio: a newer prompt has no successful answer; showing run "+answer.RunID); err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
	}
	return reporter.Write(result, func() error { return reporter.Presentation.Print(text + "\n") })
}
