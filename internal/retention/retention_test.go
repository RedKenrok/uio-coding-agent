package retention

import (
	"context"
	"fmt"
	"sort"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// memory is an in-memory store: conversations, attachments and run links, with the protection flags and sizes the real store would compute. It lets policy tests set any fact directly, without building the rows that would produce it.
type memory struct {
	conversations map[string]store.RetentionConversation
	attachments   []store.RetentionAttachment
	links         []store.RetentionRunLink
	// protected marks roots that a recheck under the write lock finds protected.
	protected map[string]bool
	sizes     map[string]store.RetentionGroupSize
	removed   []string
	sweeps    int
	vacuumed  int
	// bytes is the database size Size reports; each removed conversation takes conversationBytes off it.
	bytes int64
}

// conversationBytes is how much the in-memory database shrinks for each removed conversation.
const conversationBytes = 100

// newMemory returns an empty in-memory store.
func newMemory() *memory {
	return &memory{conversations: map[string]store.RetentionConversation{}, protected: map[string]bool{}, sizes: map[string]store.RetentionGroupSize{}}
}

// add stores a conversation, replacing one with the same ID.
func (memoryStore *memory) add(conversation store.RetentionConversation) {
	memoryStore.conversations[conversation.ID] = conversation
}

// Read passes the memory itself as the snapshot.
func (memoryStore *memory) Read(_ context.Context, callback func(store.RetentionReader) error) error {
	return callback(memoryStore)
}

// Write passes the memory itself as the transaction; nothing rolls back.
func (memoryStore *memory) Write(_ context.Context, callback func(store.RetentionWriter) error) error {
	return callback(memoryStore)
}

// Sweep counts sweeps so tests can tell a dry run from a real pass.
func (memoryStore *memory) Sweep(context.Context) (int, error) { memoryStore.sweeps++; return 0, nil }

// ReclaimSpace records the page count so tests can check the vacuum bound.
func (memoryStore *memory) ReclaimSpace(_ context.Context, pages int, _ bool) (bool, error) {
	memoryStore.vacuumed = pages
	return false, nil
}

// Size reports the current in-memory database size.
func (memoryStore *memory) Size(context.Context) (int64, error) { return memoryStore.bytes, nil }

// RemoveUsage has no totals to remove, because the memory store keeps no usage.
func (memoryStore *memory) RemoveUsage(context.Context, int64, bool) (int, error) { return 0, nil }

// Conversations returns every stored conversation.
func (memoryStore *memory) Conversations(context.Context) ([]store.RetentionConversation, error) {
	var conversations []store.RetentionConversation
	for _, conversation := range memoryStore.conversations {
		conversations = append(conversations, conversation)
	}
	return conversations, nil
}

// Attachments returns the attachments in the order the test gave them.
func (memoryStore *memory) Attachments(context.Context) ([]store.RetentionAttachment, error) {
	return memoryStore.attachments, nil
}

// RunLinks returns the run links the test gave.
func (memoryStore *memory) RunLinks(context.Context) ([]store.RetentionRunLink, error) {
	return memoryStore.links, nil
}

// PromptUses reports no prompts; prompt counting is covered against the real store.
func (memoryStore *memory) PromptUses(context.Context) ([]store.RetentionPromptUse, error) {
	return nil, nil
}

// GroupSize sums the sizes the test assigned to the members.
func (memoryStore *memory) GroupSize(_ context.Context, ids []string) (store.RetentionGroupSize, error) {
	var total store.RetentionGroupSize
	for _, id := range ids {
		total.Events += memoryStore.sizes[id].Events
		total.EventBytes += memoryStore.sizes[id].EventBytes
	}
	return total, nil
}

// Attachment finds one attachment by ID.
func (memoryStore *memory) Attachment(_ context.Context, id int64) (store.RetentionAttachment, bool, error) {
	for _, attachment := range memoryStore.attachments {
		if attachment.ID == id {
			return attachment, true, nil
		}
	}
	return store.RetentionAttachment{}, false, nil
}

// DeleteAttachment removes one attachment by ID.
func (memoryStore *memory) DeleteAttachment(_ context.Context, id int64) (int, error) {
	for index, attachment := range memoryStore.attachments {
		if attachment.ID == id {
			memoryStore.attachments = append(memoryStore.attachments[:index], memoryStore.attachments[index+1:]...)
			return 1, nil
		}
	}
	return 0, nil
}

// Candidate returns a root with its direct nested children and its attachments.
func (memoryStore *memory) Candidate(_ context.Context, root string) (store.RetentionCandidate, bool, error) {
	conversation, found := memoryStore.conversations[root]
	if !found {
		return store.RetentionCandidate{}, false, nil
	}
	group := []string{root}
	for id, child := range memoryStore.conversations {
		if child.Parent == root && child.Origin == "subagent" {
			group = append([]string{id}, group...)
		}
	}
	var attachments []store.RetentionAttachment
	for _, attachment := range memoryStore.attachments {
		if attachment.Conversation == root {
			attachments = append(attachments, attachment)
		}
	}
	return store.RetentionCandidate{Conversation: conversation, Group: group, Protected: memoryStore.protected[root], Attachments: attachments}, true, nil
}

// DeleteGroup removes the group's conversations and their attachments.
func (memoryStore *memory) DeleteGroup(_ context.Context, group []string) (int, error) {
	members := map[string]bool{}
	for _, id := range group {
		delete(memoryStore.conversations, id)
		memoryStore.removed = append(memoryStore.removed, id)
		memoryStore.bytes -= conversationBytes
		members[id] = true
	}
	kept := memoryStore.attachments[:0]
	for _, attachment := range memoryStore.attachments {
		if !members[attachment.Conversation] {
			kept = append(kept, attachment)
		}
	}
	detached := len(memoryStore.attachments) - len(kept)
	memoryStore.attachments = kept
	return detached, nil
}

// running reports every recorded owner as stopped except the listed ones.
func running(owners ...procinfo.Identity) func(procinfo.Identity) (bool, error) {
	return func(owner procinfo.Identity) (bool, error) {
		for _, listed := range owners {
			if listed == owner {
				return true, nil
			}
		}
		return false, nil
	}
}

// old is a timestamp so far in the past that every retention period has expired.
const old = int64(1)

// sorted returns a sorted copy, because removal order follows map iteration.
func sorted(ids []string) []string {
	copied := append([]string(nil), ids...)
	sort.Strings(copied)
	return copied
}

// TestCollectAppliesRetentionPolicy checks which conversations the age rules expire, named ones included, and that protection by a lease or a surviving fork keeps the rest and is counted by reason.
func TestCollectAppliesRetentionPolicy(t *testing.T) {
	memoryStore := newMemory()
	memoryStore.add(store.RetentionConversation{ID: "empty", Origin: "new", LastActiveAt: now() - emptyGrace})
	memoryStore.add(store.RetentionConversation{ID: "starting", Origin: "new", LastActiveAt: now()})
	memoryStore.add(store.RetentionConversation{ID: "expired", Origin: "new", HasUserMessage: true, LastActiveAt: old})
	memoryStore.add(store.RetentionConversation{ID: "recent", Origin: "new", HasUserMessage: true, LastActiveAt: now()})
	memoryStore.add(store.RetentionConversation{ID: "named", Origin: "new", Named: true, HasUserMessage: true, LastActiveAt: old})
	memoryStore.add(store.RetentionConversation{ID: "deleted", Origin: "new", Named: true, Deleted: true, DeletedAt: old, HasUserMessage: true})
	memoryStore.add(store.RetentionConversation{ID: "busy", Origin: "new", HasUserMessage: true, LastActiveAt: old, Busy: true})
	memoryStore.add(store.RetentionConversation{ID: "nested", Parent: "expired", Origin: "subagent", HasUserMessage: true, LastActiveAt: old})
	memoryStore.add(store.RetentionConversation{ID: "forked", Origin: "new", HasUserMessage: true, LastActiveAt: old})
	memoryStore.add(store.RetentionConversation{ID: "fork", Parent: "forked", Origin: "fork", Named: true, HasUserMessage: true, LastActiveAt: now()})
	memoryStore.bytes = 10000
	policy := Policy{InactiveHours: 30 * 24, DeletedHours: 7 * 24}
	dry, err := Collect(context.Background(), memoryStore, running(), policy, true)
	if err != nil || len(memoryStore.removed) != 0 || memoryStore.sweeps != 0 {
		t.Fatal("dry run changed data", dry, err)
	}
	report, err := Collect(context.Background(), memoryStore, running(), policy, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"deleted", "empty", "expired", "named", "nested"}
	if fmt.Sprint(sorted(report.Conversations)) != fmt.Sprint(want) || fmt.Sprint(sorted(dry.Conversations)) != fmt.Sprint(want) {
		t.Fatal(dry.Conversations, report.Conversations)
	}
	wantKept := map[string]int{KeptRunning: 1, KeptFork: 1}
	if fmt.Sprint(report.Kept) != fmt.Sprint(wantKept) || fmt.Sprint(dry.Kept) != fmt.Sprint(wantKept) {
		t.Fatal("kept counts differ", dry.Kept, report.Kept)
	}
	if dry.BytesBefore != 10000 || dry.BytesAfter != 10000 || report.BytesBefore != 10000 || report.BytesAfter != 10000-5*conversationBytes {
		t.Fatal("sizes around the pass are wrong", dry, report)
	}
	if memoryStore.sweeps != 1 || memoryStore.vacuumed != ExplicitVacuumPages {
		t.Fatal("explicit pass did not sweep and vacuum fully", memoryStore.sweeps, memoryStore.vacuumed)
	}
}

// TestCollectRechecksUnderWriteLock checks that a root the recheck finds protected survives even though the snapshot planned it.
func TestCollectRechecksUnderWriteLock(t *testing.T) {
	memoryStore := newMemory()
	memoryStore.add(store.RetentionConversation{ID: "candidate", Origin: "new", HasUserMessage: true, LastActiveAt: old})
	memoryStore.protected["candidate"] = true
	report, err := Collect(context.Background(), memoryStore, running(), Policy{}, false)
	if err != nil || len(report.Conversations) != 0 || len(memoryStore.removed) != 0 {
		t.Fatal("plan was used as authority to delete", report, err)
	}
}

// TestCollectKeepsLiveShells checks that the current conversation of a running shell stays, and that it goes with its attachment once the shell has stopped.
func TestCollectKeepsLiveShells(t *testing.T) {
	memoryStore := newMemory()
	owner := procinfo.Identity{Boot: "boot", PID: 7, Start: 7}
	memoryStore.add(store.RetentionConversation{ID: "attached", Origin: "new", HasUserMessage: true, LastActiveAt: old})
	memoryStore.attachments = []store.RetentionAttachment{{ID: 1, ShellKey: "shell", Conversation: "attached", Owner: &owner, Rank: 1}}
	report, err := Collect(context.Background(), memoryStore, running(owner), Policy{InactiveHours: 30 * 24}, false)
	if err != nil || len(report.Conversations) != 0 {
		t.Fatal("a live shell's conversation was purged", report, err)
	}
	report, err = Collect(context.Background(), memoryStore, running(), Policy{InactiveHours: 30 * 24}, false)
	if err != nil || fmt.Sprint(report.Conversations) != "[attached]" || report.Attachments != 1 {
		t.Fatal("stopped shell kept its conversation", report, err)
	}
}

// TestAutomaticPassBoundsWork checks that an automatic pass stops at its root limit, defers a large group and vacuums less, and that an explicit pass then finishes the rest.
func TestAutomaticPassBoundsWork(t *testing.T) {
	memoryStore := newMemory()
	memoryStore.add(store.RetentionConversation{ID: "large", Origin: "new", HasUserMessage: true, LastActiveAt: old})
	memoryStore.sizes["large"] = store.RetentionGroupSize{Events: 1, EventBytes: largeBytes + 1}
	for index := range 40 {
		memoryStore.add(store.RetentionConversation{ID: fmt.Sprintf("small-%02d", index), Origin: "new", LastActiveAt: old})
	}
	report, err := Collect(context.Background(), memoryStore, running(), Policy{Automatic: true}, false)
	if err != nil || report.Deferred != 1 || len(report.Conversations) != automaticRoots || memoryStore.vacuumed != automaticVacuumPages {
		t.Fatal(len(report.Conversations), report.Deferred, memoryStore.vacuumed, err)
	}
	if _, found := memoryStore.conversations["large"]; !found {
		t.Fatal("automatic pass deleted a large group")
	}
	report, err = Collect(context.Background(), memoryStore, running(), Policy{}, false)
	if err != nil || len(report.Conversations) != 9 {
		t.Fatal("explicit pass did not finish the deferred work", report, err)
	}
}

// TestPolicyEligibility checks the age rules on their own: named and unnamed conversations expire after the same inactivity period, a deleted one after its restore window, an empty unnamed one after a minute, and an age given in hours or as zero replaces the settings for one pass.
func TestPolicyEligibility(t *testing.T) {
	clock := now()
	ago := func(hours int64) int64 { return clock - hours*hour }
	settings := Policy{InactiveHours: 30 * 24, DeletedHours: 7 * 24}
	for _, test := range []struct {
		name         string
		policy       Policy
		conversation store.RetentionConversation
		eligible     bool
	}{
		{"unnamed inactive", settings, store.RetentionConversation{HasUserMessage: true, LastActiveAt: ago(31 * 24)}, true},
		{"unnamed recent", settings, store.RetentionConversation{HasUserMessage: true, LastActiveAt: ago(29 * 24)}, false},
		{"named inactive", settings, store.RetentionConversation{Named: true, HasUserMessage: true, LastActiveAt: ago(31 * 24)}, true},
		{"named recent", settings, store.RetentionConversation{Named: true, HasUserMessage: true, LastActiveAt: ago(29 * 24)}, false},
		{"unnamed empty", settings, store.RetentionConversation{LastActiveAt: clock - emptyGrace}, true},
		{"unnamed empty just made", settings, store.RetentionConversation{LastActiveAt: clock}, false},
		{"unnamed empty just made with zero", Policy{}, store.RetentionConversation{LastActiveAt: clock}, false},
		{"named empty", settings, store.RetentionConversation{Named: true, LastActiveAt: clock}, false},
		{"deleted within window", settings, store.RetentionConversation{Deleted: true, DeletedAt: ago(6 * 24), LastActiveAt: ago(60 * 24)}, false},
		{"deleted after window", settings, store.RetentionConversation{Deleted: true, DeletedAt: ago(8 * 24), HasUserMessage: true, LastActiveAt: clock}, true},
		{"nested", settings, store.RetentionConversation{Origin: "subagent", LastActiveAt: ago(60 * 24)}, false},
		{"twelve hours past", Policy{InactiveHours: 12, DeletedHours: 12}, store.RetentionConversation{Named: true, HasUserMessage: true, LastActiveAt: ago(13)}, true},
		{"twelve hours not yet", Policy{InactiveHours: 12, DeletedHours: 12}, store.RetentionConversation{HasUserMessage: true, LastActiveAt: ago(11)}, false},
		{"deleted twelve hours not yet", Policy{InactiveHours: 12, DeletedHours: 12}, store.RetentionConversation{Deleted: true, DeletedAt: ago(11)}, false},
		{"one day past", Policy{InactiveHours: 24, DeletedHours: 24}, store.RetentionConversation{HasUserMessage: true, LastActiveAt: ago(25)}, true},
		{"zero takes a turn just made", Policy{}, store.RetentionConversation{Named: true, HasUserMessage: true, LastActiveAt: clock}, true},
		{"zero takes a deletion just made", Policy{}, store.RetentionConversation{Deleted: true, DeletedAt: clock}, true},
	} {
		if got := test.policy.eligible(test.conversation, clock); got != test.eligible {
			t.Errorf("%s: eligible %v, want %v", test.name, got, test.eligible)
		}
	}
}

// TestZeroAgeKeepsEveryProtection checks that a pass with age zero, as uio cleanup --older-than 0 runs, still keeps a busy conversation, a live shell's conversation, a subagent tree and a fork parent, counts each by reason, and vacuums the whole free list.
func TestZeroAgeKeepsEveryProtection(t *testing.T) {
	memoryStore := newMemory()
	owner := procinfo.Identity{Boot: "boot", PID: 7, Start: 7}
	forkOwner := procinfo.Identity{Boot: "boot", PID: 8, Start: 8}
	memoryStore.add(store.RetentionConversation{ID: "busy", Origin: "new", HasUserMessage: true, LastActiveAt: old, Busy: true})
	memoryStore.add(store.RetentionConversation{ID: "attached", Origin: "new", HasUserMessage: true, LastActiveAt: old})
	memoryStore.add(store.RetentionConversation{ID: "root", Origin: "new", HasUserMessage: true, LastActiveAt: old})
	memoryStore.add(store.RetentionConversation{ID: "child", Parent: "root", Origin: "subagent", HasUserMessage: true, LastActiveAt: old})
	memoryStore.add(store.RetentionConversation{ID: "parent", Origin: "new", HasUserMessage: true, LastActiveAt: old})
	memoryStore.add(store.RetentionConversation{ID: "fork", Parent: "parent", Origin: "fork", HasUserMessage: true, LastActiveAt: now()})
	memoryStore.add(store.RetentionConversation{ID: "free", Origin: "new", Named: true, HasUserMessage: true, LastActiveAt: now()})
	memoryStore.attachments = []store.RetentionAttachment{
		{ID: 1, ShellKey: "shell", Conversation: "attached", Owner: &owner, Rank: 1},
		{ID: 2, ShellKey: "fork-shell", Conversation: "fork", Owner: &forkOwner, Rank: 1},
	}
	memoryStore.links = []store.RetentionRunLink{{Root: "root", Child: "child", Active: true}}
	policy := Policy{ReclaimAll: true}
	dry, err := Collect(context.Background(), memoryStore, running(owner, forkOwner), policy, true)
	if err != nil {
		t.Fatal(err)
	}
	report, err := Collect(context.Background(), memoryStore, running(owner, forkOwner), policy, false)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(report.Conversations) != "[free]" || fmt.Sprint(dry.Conversations) != "[free]" {
		t.Fatal("age zero removed a protected conversation or kept a free one", dry.Conversations, report.Conversations)
	}
	want := map[string]int{KeptRunning: 1, KeptAttached: 2, KeptSubagent: 1, KeptFork: 1}
	if fmt.Sprint(report.Kept) != fmt.Sprint(want) || fmt.Sprint(dry.Kept) != fmt.Sprint(want) {
		t.Fatal("kept counts are wrong", dry.Kept, report.Kept)
	}
	if memoryStore.vacuumed != 0 {
		t.Fatal("a pass that reclaims all space vacuumed a bounded number of pages", memoryStore.vacuumed)
	}
}
