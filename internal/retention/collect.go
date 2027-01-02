package retention

import (
	"context"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// Store is the part of store.Maintenance a pass uses.
type Store interface {
	Read(context.Context, func(store.RetentionReader) error) error
	Write(context.Context, func(store.RetentionWriter) error) error
	Sweep(context.Context) (int, error)
	RemoveUsage(ctx context.Context, startedBeforeMS int64, dryRun bool) (int, error)
	ReclaimSpace(ctx context.Context, pages int, requested bool) (walPending bool, err error)
	Size(context.Context) (int64, error)
}

// Collect plans from one consistent snapshot, then removes in small batches. Every removal is rechecked under the write lock, so the plan is never authority to delete. A dry run reports the plan and changes nothing. alive reports whether a recorded shell owner still runs.
func Collect(ctx context.Context, maintenance Store, alive func(procinfo.Identity) (bool, error), policy Policy, dryRun bool) (Report, error) {
	var report Report
	clock := time.Now().UnixMilli()
	// The automatic pass has no reader for the sizes, so it does not spend its budget measuring them.
	if !policy.Automatic {
		size, err := maintenance.Size(ctx)
		if err != nil {
			return report, err
		}
		report.BytesBefore, report.BytesAfter = size, size
	}
	var planned plan
	err := maintenance.Read(ctx, func(reader store.RetentionReader) error {
		var err error
		planned, err = makePlan(ctx, reader, policy, clock, alive, dryRun && !policy.Automatic)
		return err
	})
	if err != nil {
		return report, err
	}
	report.Deferred, report.DeferredBytes = planned.deferred, planned.deferredBytes
	report.Kept, report.Focus = planned.kept, planned.focus
	if dryRun {
		report.Attachments = planned.attachmentCount
		report.Conversations = planned.conversations
		report.Prompts = planned.prompts
		report.Outlooks = planned.outlooks
		report.UsageRequests, err = removeUsage(ctx, maintenance, policy, clock, true)
		return report, err
	}
	expired := planned.attachments
	if policy.Automatic && len(expired) > automaticAttachments {
		expired = expired[:automaticAttachments]
	}
	err = inBatches(ctx, maintenance, expired, &report, func(writer store.RetentionWriter, id int64, batch *Report) error {
		removed, err := removeAttachment(ctx, writer, id, alive)
		batch.Attachments += removed
		return err
	})
	if err != nil {
		return report, err
	}
	err = inBatches(ctx, maintenance, planned.roots, &report, func(writer store.RetentionWriter, root string, batch *Report) error {
		group, attachments, err := removeGroup(ctx, writer, root, policy, clock, alive)
		batch.Conversations = append(batch.Conversations, group...)
		batch.Attachments += attachments
		return err
	})
	if err != nil {
		return report, err
	}
	// Usage totals go after the conversations, because purging a conversation adds its requests to them.
	if report.UsageRequests, err = removeUsage(ctx, maintenance, policy, clock, false); err != nil {
		return report, err
	}
	if report.Prompts, err = maintenance.Sweep(ctx); err != nil {
		return report, err
	}
	// Nobody waits for an automatic pass, so it gives up on other readers sooner. The removed text then leaves the WAL when a later uio ends.
	walPending, err := maintenance.ReclaimSpace(ctx, policy.vacuumPages(), !policy.Automatic)
	if err != nil || policy.Automatic {
		return report, err
	}
	report.WALPending = walPending
	report.BytesAfter, err = maintenance.Size(ctx)
	return report, err
}

// removeUsage removes the request records of purged conversations the policy asks for, or counts them on a dry run.
func removeUsage(ctx context.Context, maintenance Store, policy Policy, clock int64, dryRun bool) (int, error) {
	if policy.UsageAgeHours == nil {
		return 0, nil
	}
	return maintenance.RemoveUsage(ctx, clock-int64(*policy.UsageAgeHours)*hour, dryRun)
}

// inBatches removes items in write transactions of at most batchSize items each, so other processes can write between batches. Each batch counts into its own report, which joins report only after the batch commits, because a failed batch rolls back as a whole and removed nothing.
func inBatches[Item any](ctx context.Context, maintenance Store, items []Item, report *Report, remove func(store.RetentionWriter, Item, *Report) error) error {
	for start := 0; start < len(items); start += batchSize {
		var batch Report
		err := maintenance.Write(ctx, func(writer store.RetentionWriter) error {
			batch = Report{}
			for _, item := range items[start:min(start+batchSize, len(items))] {
				if err := remove(writer, item, &batch); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		report.Attachments += batch.Attachments
		report.Conversations = append(report.Conversations, batch.Conversations...)
	}
	return nil
}

// removeAttachment rereads a planned attachment under the write lock and deletes it only if it is still expired, because its shell may have attached again since the snapshot.
func removeAttachment(ctx context.Context, writer store.RetentionWriter, id int64, alive func(procinfo.Identity) (bool, error)) (int, error) {
	attachment, found, err := writer.Attachment(ctx, id)
	if err != nil || !found || classifyAttachment(attachment, alive) != attachmentExpired {
		return 0, err
	}
	return writer.DeleteAttachment(ctx, id)
}

// removeGroup rechecks one planned root under the write lock and removes its group when it is still eligible, unprotected and, on an automatic pass, small enough. It returns the removed conversations and the number of shell attachments that went with them.
func removeGroup(ctx context.Context, writer store.RetentionWriter, root string, policy Policy, clock int64, alive func(procinfo.Identity) (bool, error)) ([]string, int, error) {
	candidate, found, err := writer.Candidate(ctx, root)
	if err != nil || !found || candidate.Protected || !policy.eligible(candidate.Conversation, clock) {
		return nil, 0, err
	}
	for _, attachment := range candidate.Attachments {
		if classifyAttachment(attachment, alive).protects(candidate.Conversation) {
			return nil, 0, nil
		}
	}
	if deferred, _, err := policy.defers(ctx, writer, candidate.Group); err != nil || deferred {
		return nil, 0, err
	}
	attachments, err := writer.DeleteGroup(ctx, candidate.Group)
	if err != nil {
		return nil, 0, err
	}
	return candidate.Group, attachments, nil
}
