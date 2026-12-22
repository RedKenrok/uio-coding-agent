package e2e

import (
	"os"
	"strings"
	"testing"
)

// snapshotRun captures the fields that distinguish owners and phases across concurrent invocations.
type snapshotRun struct {
	Conversation string  `json:"conversation_id"`
	Run          string  `json:"run_id"`
	Root         *string `json:"root_run_id"`
	Name         *string `json:"name"`
	Owner        string  `json:"owner"`
	Phase        string  `json:"phase"`
	Model        string  `json:"model"`
	Elapsed      int64   `json:"elapsed_ms"`
	Settled      int     `json:"settled_requests"`
}

// snapshot checks the public JSON shape, including an array rather than null when idle.
func (fixture *testFixture) snapshot(count int, flags ...string) []snapshotRun {
	fixture.t.Helper()
	output, _ := fixture.run(0, append([]string{"list", "--active", "--json"}, flags...)...)
	var runs []snapshotRun
	if err := member(output, "runs", &runs); err != nil || runs == nil || len(runs) != count || strings.Contains(output, "private prompt") {
		fixture.t.Fatal(output, err)
	}
	for _, run := range runs {
		if run.Owner != "live" || run.Run == "" || run.Conversation == "" || run.Model == "" || run.Elapsed < 0 {
			fixture.t.Fatal(output)
		}
	}
	return runs
}

// TestActiveRuns keeps two conversations busy while an observer checks them without acquiring a lease or changing the database.
func TestActiveRuns(t *testing.T) {
	fixture := setup(t)
	fixture.snapshot(0)
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("created storage", err)
	}
	first, ready := paused(fixture, "mid_stream", "private prompt")
	other := setup(t)
	other.dataDirectory = fixture.dataDirectory
	other.key = "other-shell"
	second, _ := paused(other, "mid_tool", "fake:tools")
	database := fixture.database()
	database.SetMaxOpenConns(1)
	var before, after int
	if err := database.QueryRow(`PRAGMA data_version`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	fixture.snapshot(2)
	provider := fixture.snapshot(1, "--project")[0]
	tool := other.snapshot(1, "--project")[0]
	if provider.Phase != "provider" || provider.Settled != 0 || tool.Phase != "tool" || tool.Settled != 1 || tool.Run == provider.Run {
		t.Fatal(provider, tool)
	}
	text, _ := fixture.run(0, "list", "--active")
	if strings.Contains(text, "private prompt") || !strings.Contains(text, "provider") || !strings.Contains(text, "tool") {
		t.Fatal(text)
	}
	if err := database.QueryRow(`PRAGMA data_version`).Scan(&after); err != nil || before != after {
		t.Fatal("snapshot wrote to storage", before, after, err)
	}
	if err := os.WriteFile(ready+".release", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := first.Wait(); err != nil {
		t.Fatal(err)
	}
	if remaining := fixture.snapshot(1)[0]; remaining.Run != tool.Run {
		t.Fatal(remaining)
	}
	if err := second.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = second.Wait()
	fixture.snapshot(0)
	var stale int
	if err := database.QueryRow(`SELECT count(*) FROM leases WHERE run_id=?`, tool.Run).Scan(&stale); err != nil || stale != 1 {
		t.Fatal("snapshot recovered lease", stale, err)
	}
	if fixture.status().ID != provider.Conversation {
		t.Fatal("attachment changed")
	}
}
