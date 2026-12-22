package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
)

// privateDirectory returns an empty temporary directory with the owner-only permissions the store requires.
func privateDirectory(t *testing.T) string {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	return directory
}

// TestConcurrentOpens checks that concurrent first opens of one empty database create the schema exactly once and leave every opener with a usable, fully initialized database.
func TestConcurrentOpens(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "fresh"
		if existing {
			name = "existing"
		}
		t.Run(name, func(t *testing.T) {
			directory := privateDirectory(t)
			ctx := context.Background()
			if existing {
				store, err := Open(ctx, directory, testOptions())
				if err != nil {
					t.Fatal(err)
				}
				// The operation's result is already determined; closing this handle is cleanup only.
				_ = store.Close()
			}
			// Each Open has its own connection, which locks the file like a separate process.
			const openers = 16
			var waitGroup sync.WaitGroup
			failures := make(chan error, openers)
			start := make(chan struct{})
			for range openers {
				waitGroup.Go(func() {
					<-start
					store, err := Open(ctx, directory, testOptions())
					if err == nil {
						err = checkInitialized(ctx, store.DB)
						// The operation's result is already determined; closing this handle is cleanup only.
						_ = store.Close()
					}
					failures <- err
				})
			}
			close(start)
			waitGroup.Wait()
			close(failures)
			for err := range failures {
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// TestTwoOpenersInitializeEmptyDatabase checks that when two openers find the same empty database and both take the locked path, the second waits for the first one's schema commit and then accepts it instead of creating the schema again or rejecting the database as foreign.
func TestTwoOpenersInitializeEmptyDatabase(t *testing.T) {
	directory := privateDirectory(t)
	ctx := context.Background()
	reached := make(chan struct{})
	release := make(chan struct{})
	hold := func(ctx context.Context, name string) error {
		if name == "before_migration_commit" {
			close(reached)
			<-release
		}
		return ctx.Err()
	}
	first := make(chan error, 1)
	go func() {
		options := testOptions()
		options.Pause = hold
		store, err := Open(ctx, directory, options)
		if err == nil {
			// The operation's result is already determined; closing this handle is cleanup only.
			_ = store.Close()
		}
		first <- err
	}()
	<-reached
	second := make(chan error, 1)
	go func() {
		store, err := Open(ctx, directory, testOptions())
		if err == nil {
			err = checkInitialized(ctx, store.DB)
			// The operation's result is already determined; closing this handle is cleanup only.
			_ = store.Close()
		}
		second <- err
	}()
	select {
	case err := <-second:
		t.Fatalf("second opener finished before the schema committed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
}

// checkInitialized verifies that the database has the supported schema version, incremental vacuum, write-ahead logging and the events table.
func checkInitialized(ctx context.Context, database *sql.DB) error {
	var version, vacuum, tables int
	var mode string
	if err := database.QueryRowContext(ctx, `SELECT v.user_version,a.auto_vacuum,j.journal_mode,(SELECT count(*) FROM sqlite_master WHERE type='table' AND name='events') FROM pragma_user_version v,pragma_auto_vacuum a,pragma_journal_mode j`).Scan(&version, &vacuum, &mode, &tables); err != nil {
		return err
	}
	if version != buildinfo.Schema || vacuum != 2 || mode != "wal" || tables != 1 {
		return fmt.Errorf("incomplete initialization: version %d, vacuum %d, mode %s, events tables %d", version, vacuum, mode, tables)
	}
	return nil
}
