package usecase

import (
	"context"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestCleanupRemovesCrashedConversation protects the age of a conversation whose run crashed: both uio cleanup and the automatic pass after a prompt finalize the run before they apply the retention policy, and the events that finalizing writes must not make the conversation look recently active.
func TestCleanupRemovesCrashedConversation(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		dependencies, conversation := crashedConversation(t)
		if automatic {
			settings := dependencies.Catalog.Settings
			settings.Retention.AutoCleanupHours = 0
			automaticCleanup(dependencies, settings)
		} else if err := Cleanup(context.Background(), dependencies, false, nil, false); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := dependencies.Store.DB.QueryRow(`SELECT count(*) FROM conversations WHERE id=?`, conversation.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatal("cleanup kept the crashed conversation after finalizing its run; automatic:", automatic)
		}
	}
}

// crashedConversation stores a conversation whose run was admitted by a process that is gone and still holds the lease, and moves its times past the retention period.
func crashedConversation(t *testing.T) (Dependencies, store.Conversation) {
	t.Helper()
	dependencies, conversation := testDependencies(t)
	ctx := context.Background()
	// An owner from an earlier boot is certainly not alive, like a process that crashed before the machine restarted.
	crashed := procinfo.Identity{Boot: "prior-boot", PID: 42, Start: 1}
	run, _, err := dependencies.Store.Acquire(ctx, conversation.ID, crashed)
	if err != nil {
		t.Fatal(err)
	}
	admission := core.Admission{Run: run, Model: "fake/echo"}
	admission.Protocol = core.ProtocolChat
	if _, err = dependencies.Store.Admit(ctx, admission, crashed, store.Message{Instruction: "crash", Text: "crash", Cwd: t.TempDir()}, false); err != nil {
		t.Fatal(err)
	}
	database := dependencies.Store.DB
	// Moving the stored times back stands in for moving the clock past the retention period.
	for _, statement := range []string{`UPDATE conversations SET created_at_ms=1,last_active_at_ms=1`, `DELETE FROM shell_attachments`} {
		if _, err = database.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	return dependencies, conversation
}
