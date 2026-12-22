package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// TestLastAnswerAmbiguousPrefix forces a collision instead of relying on randomly assigned run IDs.
func TestLastAnswerAmbiguousPrefix(t *testing.T) {
	storage, conversation, run := setup(t)
	ctx := context.Background()
	prefix := run.ID[:ShortIDLength]
	run.ID = prefix + "another"
	err := storage.transaction(ctx, func(connection *sql.Conn) error {
		if _, err := storage.insertRun(ctx, connection, chat(run), procinfo.Identity{}, core.IntentTurn); err != nil {
			return err
		}
		_, err := event(ctx, connection, run, core.EventRunStarted, "", struct{}{})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.LastAnswer(ctx, conversation.ID, prefix); !errors.Is(err, ErrAmbiguousRun) {
		t.Fatalf("expected ambiguous run, got %v", err)
	}
}
