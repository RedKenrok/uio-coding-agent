package retention

import (
	"cmp"
	"context"
	"slices"
	"sort"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// plan is what one pass intends to remove, made from a single snapshot. roots are rechecked one by one under the write lock before anything is deleted.
type plan struct {
	roots []string
	// conversations lists every member of every planned group, as a dry run reports them.
	conversations []string
	attachments   []int64
	deferred      int
	deferredBytes int64
	// focus is the outlook of Policy.Focus.
	focus *Outlook
	// outlooks holds the eligibility date and protection of every surviving non-subagent conversation for an explicit dry run.
	outlooks []ConversationOutlook
	// kept counts eligible conversations that protection kept, by reason.
	kept map[string]int
	// prompts and attachmentCount are what a dry run reports as freed alongside the groups.
	prompts         int
	attachmentCount int
}

// node is a snapshot conversation with the protection the plan derives for it. keptBy is the first reason found that protects it, or empty when nothing does.
type node struct {
	store.RetentionConversation
	keptBy string
}

// protect records reason unless an earlier reason already protects the node, so each kept conversation is counted once.
func (conversation *node) protect(reason string) {
	if conversation.keptBy == "" {
		conversation.keptBy = reason
	}
}

// makePlan reads the snapshot and decides what to remove. It visits children before parents, so an expiring fork releases its parent in the same pass, and stops early on an automatic pass once it has as many roots as one pass may remove. When includeOutlooks is true, it also computes the cleanup eligibility date and protection of every surviving non-subagent conversation.
func makePlan(ctx context.Context, reader store.RetentionReader, policy Policy, clock int64, alive func(procinfo.Identity) (bool, error), includeOutlooks bool) (plan, error) {
	planned := plan{kept: map[string]int{}}
	rows, err := reader.Conversations(ctx)
	if err != nil {
		return planned, err
	}
	nodes := map[string]*node{}
	children := map[string][]string{}
	for _, row := range rows {
		nodes[row.ID] = &node{RetentionConversation: row}
		if row.Busy {
			nodes[row.ID].keptBy = KeptRunning
		}
		children[row.Parent] = append(children[row.Parent], row.ID)
	}
	attachments, err := reader.Attachments(ctx)
	if err != nil {
		return planned, err
	}
	for _, attachment := range attachments {
		state := classifyAttachment(attachment, alive)
		if state == attachmentExpired {
			planned.attachments = append(planned.attachments, attachment.ID)
			continue
		}
		if conversation := nodes[attachment.Conversation]; conversation != nil && state.protects(conversation.RetentionConversation) {
			conversation.protect(KeptAttached)
		}
	}
	links, err := reader.RunLinks(ctx)
	if err != nil {
		return planned, err
	}
	for _, link := range links {
		// A finished subagent inside its root's own nested tree is removed with that tree.
		if !link.Active && nestedWithin(nodes, link.Child, link.Root) {
			continue
		}
		if nodes[link.Root] != nil {
			nodes[link.Root].protect(KeptSubagent)
		}
		if nodes[link.Child] != nil {
			nodes[link.Child].protect(KeptSubagent)
		}
	}
	order, err := childrenFirst(nodes, children)
	if err != nil {
		return planned, err
	}
	removed := map[string]bool{}
	for _, id := range order {
		if err = ctx.Err(); err != nil {
			return planned, err
		}
		if !policy.eligible(nodes[id].RetentionConversation, clock) {
			continue
		}
		group, keptBy := collectGroup(nodes, children, removed, id)
		if keptBy != "" {
			planned.kept[keptBy]++
			continue
		}
		deferred, bytes, err := policy.defers(ctx, reader, group)
		if err != nil {
			return planned, err
		}
		if deferred {
			planned.deferred++
			planned.deferredBytes += bytes
			continue
		}
		planned.roots = append(planned.roots, id)
		planned.conversations = append(planned.conversations, group...)
		for _, member := range group {
			removed[member] = true
		}
		if policy.Automatic && len(planned.roots) >= automaticRoots {
			break
		}
	}
	if focus := nodes[policy.Focus]; focus != nil {
		_, keptBy := collectGroup(nodes, children, removed, policy.Focus)
		planned.focus = &Outlook{EligibleAtMS: policy.eligibleAt(focus.RetentionConversation), KeptBy: keptBy}
	}
	if includeOutlooks {
		planned.outlooks = buildOutlooks(nodes, children, removed, policy)
	}
	uses, err := reader.PromptUses(ctx)
	if err != nil {
		return planned, err
	}
	referenced := map[string]bool{}
	for _, use := range uses {
		if _, found := referenced[use.Hash]; !found {
			referenced[use.Hash] = false
		}
		if use.Conversation != "" && !removed[use.Conversation] {
			referenced[use.Hash] = true
		}
	}
	for _, used := range referenced {
		if !used {
			planned.prompts++
		}
	}
	expired := map[int64]bool{}
	for _, id := range planned.attachments {
		expired[id] = true
	}
	for _, attachment := range attachments {
		if expired[attachment.ID] || removed[attachment.Conversation] {
			planned.attachmentCount++
		}
	}
	return planned, nil
}

// nestedWithin reports whether child is root itself or reaches root through nested parents only.
func nestedWithin(nodes map[string]*node, child, root string) bool {
	seen := map[string]bool{}
	for id := child; nodes[id] != nil && !seen[id]; id = nodes[id].Parent {
		seen[id] = true
		if id == root {
			return true
		}
		if nodes[id].Origin != "subagent" {
			return false
		}
	}
	return false
}

// childrenFirst orders every conversation after its children, so expiring forks can release their ancestors in the same pass. IDs are visited in sorted order to make the plan stable.
func childrenFirst(nodes map[string]*node, children map[string][]string) ([]string, error) {
	const (
		visiting = 1
		visited  = 2
	)
	state := map[string]int{}
	var order []string
	var visit func(string) error
	visit = func(id string) error {
		if state[id] == visiting {
			return store.ErrAncestryCycle
		}
		if state[id] == visited {
			return nil
		}
		state[id] = visiting
		for _, child := range children[id] {
			if err := visit(child); err != nil {
				return err
			}
		}
		state[id] = visited
		order = append(order, id)
		return nil
	}
	ids := make([]string, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// collectGroup gathers a root with its nested subagent conversations. A protected member or a surviving fork or summary child keeps the whole group; the second result is the first such reason found, or empty when the group can go.
func collectGroup(nodes map[string]*node, children map[string][]string, removed map[string]bool, root string) ([]string, string) {
	var group []string
	keptBy := ""
	// An empty reason leaves keptBy empty, so a member without protection never blocks.
	block := func(reason string) {
		if keptBy == "" {
			keptBy = reason
		}
	}
	var collect func(string)
	collect = func(id string) {
		if removed[id] {
			return
		}
		group = append(group, id)
		block(nodes[id].keptBy)
		for _, child := range children[id] {
			if removed[child] {
				continue
			}
			if nodes[child].Origin == "subagent" {
				collect(child)
			} else {
				block(KeptFork)
			}
		}
	}
	collect(root)
	return group, keptBy
}

// buildOutlooks returns the eligibility date and current protection of every surviving non-subagent conversation, ordered earliest eligible first.
func buildOutlooks(nodes map[string]*node, children map[string][]string, removed map[string]bool, policy Policy) []ConversationOutlook {
	var outlooks []ConversationOutlook
	for id, conversation := range nodes {
		if conversation.Origin == "subagent" || removed[id] {
			continue
		}
		_, keptBy := collectGroup(nodes, children, removed, id)
		outlooks = append(outlooks, ConversationOutlook{ID: id, EligibleAtMS: policy.eligibleAt(conversation.RetentionConversation), KeptBy: keptBy})
	}
	slices.SortFunc(outlooks, func(first, second ConversationOutlook) int {
		switch {
		case first.EligibleAtMS == nil && second.EligibleAtMS == nil:
		case first.EligibleAtMS == nil:
			return 1
		case second.EligibleAtMS == nil:
			return -1
		case *first.EligibleAtMS != *second.EligibleAtMS:
			return cmp.Compare(*first.EligibleAtMS, *second.EligibleAtMS)
		}
		return cmp.Compare(first.ID, second.ID)
	})
	return outlooks
}
