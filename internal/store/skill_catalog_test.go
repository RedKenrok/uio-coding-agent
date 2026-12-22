package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// skillCatalogFixture opens a store and admits a first message that freezes a one-entry skill catalog, so tests can check how later messages and forks see it.
func skillCatalogFixture(t testing.TB) (*Store, Conversation, core.Run) {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	conversation, err := store.Select(ctx, procinfo.Route{Key: "catalog"}, Selection{}, true)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	skills := []core.Skill{{Name: "frozen", Path: "skills/frozen/SKILL.md", Description: "Frozen catalog", DisableModelInvocation: true}}
	run, err = store.Admit(ctx, chat(run), owner, Message{Cwd: directory, Text: "hello", Skills: skills}, true)
	if err != nil {
		t.Fatal(err)
	}
	return store, conversation, run
}

// TestSkillCatalogFrozenAcrossForksAndLaterMessages protects discovery stability: every later message and every fork resolves the catalog frozen by the first message, not the latest one.
func TestSkillCatalogFrozenAcrossForksAndLaterMessages(t *testing.T) {
	store, conversation, run := skillCatalogFixture(t)
	ctx := context.Background()
	want, err := store.SkillCatalog(ctx, conversation.ID)
	if err != nil || len(want) != 1 || want[0].Name != "frozen" {
		t.Fatal(want, err)
	}
	if err = store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	var boundary int64
	if err = store.DB.QueryRow(`SELECT max(id) FROM events WHERE conversation_id=?`, conversation.ID).Scan(&boundary); err != nil {
		t.Fatal(err)
	}
	var hash string
	if err = store.DB.QueryRow(`SELECT prompt_hash FROM conversations WHERE id=?`, conversation.ID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"branch", conversation.ID}, {"grandchild", "branch"}} {
		var forkEvent any = boundary
		if pair[0] == "grandchild" {
			forkEvent = nil
		}
		_, err = store.DB.Exec(`INSERT INTO conversations(id,origin,parent_id,fork_event_id,prompt_hash,work_dir,created_at_ms,last_active_at_ms) VALUES (?,'fork',?,?,?,?,1,1)`, pair[0], pair[1], forkEvent, hash, conversation.WorkDir)
		if err != nil {
			t.Fatal(err)
		}
	}
	owner, _ := procinfo.Self()
	run, _, err = store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Admit(ctx, chat(run), owner, Message{Cwd: conversation.WorkDir, Text: "later", Skills: []core.Skill{{Name: "later"}}}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{conversation.ID, "branch", "grandchild"} {
		got, err := store.SkillCatalog(ctx, id)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal(id, got, err)
		}
	}
}

// TestSkillCatalogEmptyFirstMessageStaysEmpty protects the same rule for an empty catalog: a later message that carries skills does not fill a catalog the first message froze empty.
func TestSkillCatalogEmptyFirstMessageStaysEmpty(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	if err := store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	owner, _ := procinfo.Self()
	run, _, err := store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Admit(ctx, chat(run), owner, Message{Cwd: conversation.WorkDir, Text: "later", Skills: []core.Skill{{Name: "later"}}}, true); err != nil {
		t.Fatal(err)
	}
	got, err := store.SkillCatalog(ctx, conversation.ID)
	if err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
}

// BenchmarkSkillCatalogHistory compares reading only the frozen catalog with loading the whole history, to show the catalog lookup stays cheap in a conversation with large diagnostic events.
func BenchmarkSkillCatalogHistory(b *testing.B) {
	store, conversation, run := skillCatalogFixture(b)
	ctx := context.Background()
	payload := core.PartialNotice(strings.Repeat("diagnostic", 4096))
	if err := store.transaction(ctx, func(connection *sql.Conn) error {
		for range 1000 {
			if _, err := event(ctx, connection, run, core.EventNotice, "", payload); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	for _, method := range []string{"catalog", "history"} {
		b.Run(method, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if method == "catalog" {
					skills, err := store.SkillCatalog(ctx, conversation.ID)
					if err != nil || len(skills) != 1 {
						b.Fatal(skills, err)
					}
				} else {
					events, err := store.events(ctx, conversation.ID)
					if err != nil {
						b.Fatal(err)
					}
					var message Message
					if err = json.Unmarshal(events[1].Payload, &message); err != nil || len(message.Skills) != 1 {
						b.Fatal(message, err)
					}
				}
			}
		})
	}
}

// TestSkillCatalogEmptyForkDoesNotReadLaterParentTurns protects fork isolation: a fork of an empty conversation never sees a catalog the parent froze after the fork point.
func TestSkillCatalogEmptyForkDoesNotReadLaterParentTurns(t *testing.T) {
	store, _, _ := skillCatalogFixture(t)
	ctx := context.Background()
	route := procinfo.Route{Key: "empty-catalog"}
	conversation, err := store.Select(ctx, route, Selection{New: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := procinfo.Self()
	run, _, err := store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := store.Fork(ctx, run, route, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Admit(ctx, chat(run), owner, Message{Cwd: t.TempDir(), Text: "later", Skills: []core.Skill{{Name: "parent-later"}}}, true); err != nil {
		t.Fatal(err)
	}
	got, err := store.SkillCatalog(ctx, fork.ID)
	if err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
}
