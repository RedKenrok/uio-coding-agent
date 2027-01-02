// Package retention decides which conversations cleanup removes, in what order and how much one pass may do. The store supplies a consistent snapshot to plan from and primitives that recheck and delete under its write lock; it knows nothing of this policy.
package retention

import (
	"context"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// AutomaticBudget bounds the automatic pass that follows a prompt, including waiting for its claim. Work that does not fit waits for the next pass or an explicit uio cleanup.
const AutomaticBudget = 100 * time.Millisecond

// Automatic passes stop after this many removal roots and attachment rows, and defer a group larger than these limits to an explicit uio cleanup, because deleting it atomically could hold the write lock for longer than the budget. Purging 10,000 events took about 60 ms, so the row and byte limits leave room within AutomaticBudget while covering most coding conversations, which lower limits deferred until the user ran uio cleanup.
const (
	automaticRoots       = 32
	automaticAttachments = 128
	largeRows            = 4096
	largeBytes           = 8 << 20
	largeGroupMembers    = 32
)

// batchSize is the number of roots or attachments removed per write transaction, so other processes can write between batches.
const batchSize = 32

// ExplicitVacuumPages is how many free pages an explicit uio cleanup or uio delete --purge returns to the filesystem. The automatic pass returns fewer, so it stays inside its budget.
const (
	ExplicitVacuumPages  = 1024
	automaticVacuumPages = 64
)

// hour is one hour in milliseconds, the unit of stored timestamps.
const hour = int64(time.Hour / time.Millisecond)

// Policy is the retention settings of one pass. Ages are in hours, because uio cleanup --older-than accepts hours as well as days; settings give days.
type Policy struct {
	// InactiveHours is how long a conversation may go without a new turn. Named conversations expire by it too: a name makes a conversation easy to find, not permanent.
	InactiveHours int
	// DeletedHours is how long a deleted conversation can still be restored.
	DeletedHours int
	// Automatic marks the bounded pass after a prompt, which must finish within AutomaticBudget.
	Automatic bool
	// ReclaimAll vacuums the whole free list instead of a bounded number of pages, so the size a user reads afterwards holds no free pages.
	ReclaimAll bool
	// Focus names a conversation whose cleanup outlook the report describes, for uio status. Empty describes none.
	Focus string
	// UsageAgeHours, when set, also removes the request records that purged conversations left behind, of every request that started at least this many hours ago. Zero removes them all. nil keeps them, because uio usage counts past days from them.
	UsageAgeHours *int
}

// Reasons an eligible conversation is kept, as Report.Kept counts them. They are stable keys of the JSON report.
const (
	// KeptRunning is a conversation with a lease or an unfinished run.
	KeptRunning = "running"
	// KeptAttached is the current conversation of a live or unverifiable shell.
	KeptAttached = "attached"
	// KeptSubagent is a conversation tied to a subagent run whose budget link must survive.
	KeptSubagent = "subagent"
	// KeptFork is a conversation whose history a surviving fork or summary still reads.
	KeptFork = "fork"
)

// Report is what one pass removed, or on a dry run would remove. Deferred counts groups an automatic pass left for an explicit uio cleanup because they are too large. Kept counts eligible conversations that protection kept, by reason, so a user who expected more space knows why. BytesBefore and BytesAfter are the database size around the pass, without the write-ahead log; a dry run reports the current size for both. WALPending reports that another connection was reading when the pass ended, so the file on disk has not shrunk to BytesAfter yet and removed rows stay in the write-ahead log until a later checkpoint.
type Report struct {
	Conversations []string
	Attachments   int
	Prompts       int
	Deferred      int
	Kept          map[string]int
	BytesBefore   int64
	BytesAfter    int64
	WALPending    bool
	// UsageRequests counts the request records of purged conversations removed, or on a dry run those that would be.
	UsageRequests int
	// DeferredBytes is the stored size of the deferred groups, which only an explicit uio cleanup reclaims.
	DeferredBytes int64
	// Focus describes the conversation Policy.Focus names, or is nil without one or when it is not stored.
	Focus *Outlook
	// Outlooks lists the eligibility date and protection reason of every surviving non-subagent conversation on an explicit dry run, ordered earliest eligible first.
	Outlooks []ConversationOutlook
}

// ConversationOutlook is when automatic cleanup may remove one surviving conversation and what keeps it now.
type ConversationOutlook struct {
	ID           string
	EligibleAtMS *int64
	KeptBy       string
}

// Outlook is when automatic cleanup may remove one conversation, and what keeps it now.
type Outlook struct {
	// EligibleAtMS is when the age rules first allow the removal, which can be in the past. Eligible does not mean removed: protection keeps the conversation, and a pass removes it only when it runs. It is nil for a subagent's conversation, which goes only with its root.
	EligibleAtMS *int64
	// KeptBy is the protection reason that keeps the conversation now, such as KeptAttached, or empty when nothing does.
	KeptBy string
}

// emptyGrace is how long, in milliseconds, an unnamed conversation without a message is kept. A prompt with --new creates its conversation just before it takes the lease that protects it.
const emptyGrace = 60_000

// eligibleAt returns when the age rules expire a conversation, by the same rules as eligible, or nil for a subagent's conversation.
func (policy Policy) eligibleAt(conversation store.RetentionConversation) *int64 {
	var moment int64
	switch {
	case conversation.Origin == "subagent":
		return nil
	case conversation.Deleted:
		moment = conversation.DeletedAt + int64(policy.DeletedHours)*hour
	case !conversation.HasUserMessage && !conversation.Named:
		moment = conversation.LastActiveAt + emptyGrace
	default:
		moment = conversation.LastActiveAt + int64(policy.InactiveHours)*hour
	}
	return &moment
}

// eligible reports whether the age rules expire a conversation. Protection is decided separately, because a protected conversation stays eligible and goes once it is released. A conversation that never had a user message expires after emptyGrace when it is unnamed, because clear and --new leave many of them behind; a name is a deliberate choice, so an empty named conversation waits for the inactivity period like any other.
func (policy Policy) eligible(conversation store.RetentionConversation, clock int64) bool {
	if conversation.Origin == "subagent" {
		return false
	}
	if conversation.Deleted {
		return conversation.DeletedAt <= clock-int64(policy.DeletedHours)*hour
	}
	if !conversation.HasUserMessage && !conversation.Named {
		return conversation.LastActiveAt <= clock-emptyGrace
	}
	return conversation.LastActiveAt <= clock-int64(policy.InactiveHours)*hour
}

// groupSizer measures a group; both the snapshot and the write transaction can.
type groupSizer interface {
	GroupSize(context.Context, []string) (store.RetentionGroupSize, error)
}

// defers reports whether an automatic pass must leave the group for an explicit uio cleanup, with the group's stored size when it does. An explicit pass never measures, since it has no time budget to protect.
func (policy Policy) defers(ctx context.Context, sizer groupSizer, group []string) (bool, int64, error) {
	if !policy.Automatic {
		return false, 0, nil
	}
	size, err := sizer.GroupSize(ctx, group)
	if err != nil {
		return false, 0, err
	}
	bytes := size.EventBytes + size.SegmentBytes
	return size.Events+size.Segments+size.Attachments > largeRows || bytes > largeBytes || len(group) > largeGroupMembers, bytes, nil
}

// vacuumPages is how many free pages the pass returns to the filesystem at its end. Zero asks SQLite for the whole free list.
func (policy Policy) vacuumPages() int {
	switch {
	case policy.Automatic:
		return automaticVacuumPages
	case policy.ReclaimAll:
		return 0
	}
	return ExplicitVacuumPages
}

// attachmentState is what an attachment means for retention, given whether its shell owner still runs.
type attachmentState int

const (
	// attachmentExpired is a row whose verified owner stopped, or a row older than a live shell's two newest; it can be removed.
	attachmentExpired attachmentState = iota
	// attachmentCurrent is the newest row of a live shell, or a row whose owner cannot be verified; it keeps its conversation.
	attachmentCurrent
	// attachmentPrevious is the second newest row of a live shell, which uio continue - returns to. It keeps its conversation only while that is empty, because an empty conversation is otherwise removed at once, while one with messages still gets its full inactivity period.
	attachmentPrevious
)

// classifyAttachment inspects the attachment's owner once. An attachment without an owner belongs to an explicit UIO_SHELL_KEY, which is the identity itself, so it counts as alive and only its rank decides. An owner that cannot be inspected counts as alive and unverified, so its attachment is kept.
func classifyAttachment(attachment store.RetentionAttachment, alive func(procinfo.Identity) (bool, error)) attachmentState {
	running, verified := true, true
	if attachment.Owner != nil {
		var err error
		running, err = alive(*attachment.Owner)
		running, verified = running || err != nil, err == nil
	}
	switch {
	case !verified || running && attachment.Rank == 1:
		return attachmentCurrent
	case running && attachment.Rank == 2:
		return attachmentPrevious
	default:
		return attachmentExpired
	}
}

// protects reports whether an attachment in this state keeps conversation from expiring. A deleted conversation is never kept by a shell, because delete already moved live shells away.
func (state attachmentState) protects(conversation store.RetentionConversation) bool {
	if conversation.Deleted {
		return false
	}
	return state == attachmentCurrent || state == attachmentPrevious && !conversation.HasUserMessage
}
