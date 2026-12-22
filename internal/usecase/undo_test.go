package usecase

import (
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestPickRun protects the order undo and redo walk the runs in, and the refusal to undo a run that a later run built on, or to redo one before an earlier run it builds on.
func TestPickRun(t *testing.T) {
	changes := func(paths ...string) []store.FileChange {
		var list []store.FileChange
		for _, path := range paths {
			list = append(list, store.FileChange{Path: path, Status: "modified"})
		}
		return list
	}
	runs := []store.FileRun{
		{RunID: "first", Changes: changes("a.go")},
		{RunID: "second", Changes: changes("b.go")},
		{RunID: "third", Changes: changes("a.go")},
		{RunID: "quiet"},
	}
	cases := []struct {
		name    string
		undone  map[string]int64
		request UndoRequest
		want    string
	}{
		{name: "undo takes the latest run that changed files", request: UndoRequest{}, want: "third"},
		{name: "undo again walks back", undone: map[string]int64{"third": 1}, request: UndoRequest{}, want: "second"},
		{name: "a named run without a later run on its files", request: UndoRequest{Run: "second"}, want: "second"},
		{name: "a named run that a later run built on", request: UndoRequest{Run: "first"}, want: ""},
		{name: "the later run undone first", undone: map[string]int64{"third": 1}, request: UndoRequest{Run: "first"}, want: "first"},
		{name: "redo takes the latest undo", undone: map[string]int64{"third": 1, "second": 2}, request: UndoRequest{Redo: true}, want: "second"},
		{name: "redo of a run before an earlier undone run on its files", undone: map[string]int64{"third": 1, "first": 2}, request: UndoRequest{Redo: true, Run: "third"}, want: ""},
		{name: "nothing to redo", request: UndoRequest{Redo: true}, want: ""},
	}
	for _, test := range cases {
		current := make([]store.FileRun, len(runs))
		copy(current, runs)
		for index := range current {
			if order, undone := test.undone[current[index].RunID]; undone {
				current[index].UndoGroups = map[string]int64{}
				for _, change := range current[index].Changes {
					current[index].UndoGroups[change.Path] = order
				}
				current[index].Undone, current[index].Restore = true, order
			}
		}
		got, err := pickRun(current, test.request)
		if test.want == "" && err == nil || test.want != "" && (err != nil || got.RunID != test.want) {
			t.Errorf("%s: got %q, %v; want %q", test.name, got.RunID, err, test.want)
		}
	}
}
