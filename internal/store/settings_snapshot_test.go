package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// TestSettingsSnapshotSharingInspectionAndCleanup checks that identical settings are stored once and shared by messages, that inspection and history expand them, that snapshots cannot be changed, and that cleanup removes a snapshot with its last user.
func TestSettingsSnapshotSharingInspectionAndCleanup(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	local := &LocalSettings{ModelScope: "selected_and_configured", ProjectPath: "/project", Effective: map[string]any{"large": strings.Repeat("setting", 5000)}, Origins: map[string]core.SettingOrigin{"large": {Kind: "project_config", Path: "/project"}}, Captured: capturedDirectory(t, conversation.WorkDir)}
	for i := 0; i < 2; i++ {
		run, _, err = store.Acquire(ctx, conversation.ID, owner)
		if err != nil {
			t.Fatal(err)
		}
		run, err = store.Admit(ctx, chat(run), owner, Message{Text: "next", Cwd: conversation.WorkDir, LocalSettings: local}, true)
		if err != nil {
			t.Fatal(err)
		}
		if err = store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
			t.Fatal(err)
		}
	}
	var count, references int
	if err = store.DB.QueryRow(`SELECT count(*) FROM settings_snapshots`).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if err = store.DB.QueryRow(`SELECT count(DISTINCT settings_digest) FROM events WHERE settings_digest IS NOT NULL`).Scan(&references); err != nil || references != 1 {
		t.Fatal(references, err)
	}
	loaded, err := store.SettingsSnapshot(ctx, conversation.ID)
	if err != nil || loaded.RunID != run.ID || loaded.SettingsDigest != "" || loaded.Effective["large"] != local.Effective["large"] || !strings.Contains(string(loaded.Captured), conversation.WorkDir) {
		t.Fatal(loaded, err)
	}
	events, err := store.events(ctx, conversation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(events[len(events)-2].Payload), "setting") || strings.Contains(string(events[len(events)-2].Payload), "settings_digest") {
		t.Fatal("inspection did not expand settings")
	}
	if _, err = store.DB.Exec(`UPDATE settings_snapshots SET payload_json='{}'`); err == nil {
		t.Fatal("snapshot mutation accepted")
	}
	if _, err = store.DB.Exec(`UPDATE conversations SET last_active_at_ms=? WHERE id=?`, now()-int64((72*time.Hour)/time.Millisecond), conversation.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = store.DB.Exec(`DELETE FROM shell_attachments`); err != nil {
		t.Fatal(err)
	}
	purgeAll(t, store, conversation.ID)
	if err = store.DB.QueryRow(`SELECT count(*) FROM settings_snapshots`).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

// TestSettingsOriginsAreGrouped protects the size of a snapshot and the answer of uio history --settings: settings from one source share its path, every origin comes back as it was, and the groups have a fixed order, because the digest covers them.
func TestSettingsOriginsAreGrouped(t *testing.T) {
	origins := map[string]core.SettingOrigin{
		"model":               {Kind: "user_config", Path: "/config/config.toml", Key: "model"},
		"effort":              {Kind: "user_config", Path: "/config/config.toml", Key: "effort"},
		"limits.max_steps":    {Kind: "flag", Key: "limits.max_steps", Detail: "--max-steps"},
		"tools.enabled":       {Kind: "builtin", Key: "tools.enabled"},
		"tools.minify_output": {Kind: "user_config", Path: "/config/config.toml", Key: "tools.old_name"},
		"unnamed":             {Kind: "project_config", Path: "/project"},
	}
	groups, others := groupOrigins(origins)
	encoded, err := json.Marshal(groups)
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"kind":"user_config","path":"/config/config.toml","settings":["effort","model"]},{"kind":"flag","detail":"--max-steps","settings":["limits.max_steps"]},{"kind":"builtin","settings":["tools.enabled"]}]`; string(encoded) != want {
		t.Fatal(string(encoded))
	}
	if got := expandOrigins(groups, others); !reflect.DeepEqual(got, origins) {
		t.Fatal(got)
	}
}

// TestSettingsOriginsSurviveTheStore protects the origins that uio history --settings prints: they come back from the store as they were written, and a snapshot of an older release, which has one origin per setting, is still read.
func TestSettingsOriginsSurviveTheStore(t *testing.T) {
	store, _, _ := setup(t)
	ctx := context.Background()
	origins := map[string]core.SettingOrigin{
		"model":               {Kind: "user_config", Path: "/config/config.toml", Key: "model"},
		"effort":              {Kind: "user_config", Path: "/config/config.toml", Key: "effort"},
		"tools.minify_output": {Kind: "user_config", Path: "/config/config.toml", Key: "tools.old_name"},
	}
	older, err := json.Marshal(map[string]any{"project_path": "/project", "effective": map[string]any{"model": "x"}, "origins": origins})
	if err != nil {
		t.Fatal(err)
	}
	checksum := sha256.Sum256(older)
	olderDigest := hex.EncodeToString(checksum[:])
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		if _, err := connection.ExecContext(ctx, `INSERT INTO settings_snapshots(digest,payload_json) VALUES (?,?)`, olderDigest, string(older)); err != nil {
			return err
		}
		written, _, err := persistMessageSettings(ctx, connection, Message{LocalSettings: &LocalSettings{Origins: origins}})
		if err != nil {
			return err
		}
		for name, message := range map[string]Message{"written": written, "older": {LocalSettings: &LocalSettings{SettingsDigest: olderDigest}}} {
			if err := hydrateMessage(ctx, connection, &message, 0); err != nil {
				return err
			}
			if !reflect.DeepEqual(message.LocalSettings.Origins, origins) {
				t.Errorf("%s: %v", name, message.LocalSettings.Origins)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestSettingsRollbackWithEvent checks that a settings snapshot written in a transaction that later fails is rolled back with it.
func TestSettingsRollbackWithEvent(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	sentinel := errors.New("abort")
	err := store.transaction(ctx, func(connection *sql.Conn) error {
		message := Message{LocalSettings: &LocalSettings{Effective: map[string]any{"unique": "rollback"}}}
		if _, _, err := persistMessageSettings(ctx, connection, message); err != nil {
			return err
		}
		if _, err := event(ctx, connection, run, core.EventNotice, "", core.PartialNotice("rollback")); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	var count int
	if err = store.DB.QueryRow(`SELECT count(*) FROM settings_snapshots`).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

// TestBoundedSharedBaselineCountsReferencedSettings checks that the size limit on a first-message baseline counts the shared settings it references, whether the limit is exceeded by the settings alone or by the text and settings together.
func TestBoundedSharedBaselineCountsReferencedSettings(t *testing.T) {
	for _, size := range []int{600000, 1200000} {
		t.Run(map[int]string{600000: "combined", 1200000: "snapshot"}[size], func(t *testing.T) {
			store, _, _ := setup(t)
			ctx := context.Background()
			err := store.transaction(ctx, func(connection *sql.Conn) error {
				message := Message{Text: strings.Repeat("t", 600000), LocalSettings: &LocalSettings{Effective: map[string]any{"large": strings.Repeat("s", size)}}}
				stored, _, err := persistMessageSettings(ctx, connection, message)
				if err != nil {
					return err
				}
				err = hydrateMessage(ctx, connection, &stored, 1<<20)
				if err == nil || !strings.Contains(err.Error(), "baseline exceeds 1 MiB") {
					t.Fatalf("referenced settings bypassed baseline limit: %v", err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// capturedDirectory builds a captured discovery context that names directory. The store treats captured discovery context as opaque JSON; tests only need a stable value that names a directory.
func capturedDirectory(t *testing.T, directory string) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(map[string]string{"Dir": directory})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}
