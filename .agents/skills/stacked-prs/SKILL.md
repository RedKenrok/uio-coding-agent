---
name: stacked-prs
description: Open, update and repair pull requests that build on each other. Use when work needs a branch that is not merged yet, when a pull request below another one was merged, or when a pull request has a merge conflict.
---

# Stacked pull requests

A stacked pull request has another branch as its base instead of `main`. Its page then shows only its own changes. The repository allows only squash merges and deletes a merged branch. GitHub then moves the next pull request to `main`, but that branch still holds the original commits of the merged one. This causes most conflicts.

## Open

- Base a branch on `origin/main` when it does not need open work. Stack it when it needs another open branch, or changes the same lines.
- Create it with `gh pr create --base LOWER --head UPPER`, and start the description with "Stacked on #NUMBER."
- Keep a stack at two or three levels. Tell the user the order in which to merge.
- Use a worktree when another agent works in the main checkout.

## Merge

Every squash leaves the next pull request in conflict until its branch knows the squashed commit. So never tell the user to merge a stack in order without this step. Give the user this command when you hand over a stack, and ask them to leave it running while they merge:

```sh
sh .claude/skills/stacked-prs/merge-stack.sh
```

After each squash, it adds a merge of `main` to the next branch, with the head of the squashed branch as the common start, and prints which pull request is ready. It never rewrites a commit, so the branches above stay valid. Run it with `--once` when you find a stack in which something was merged already.

It adds commits on GitHub only. Before you work on such a branch again, run `git pull --ff-only` on it. When it reports a real conflict, merge `origin/main` into that branch yourself, resolve it and run the checks. Do not rebase a branch of the stack.

## Check the others

After each merge and each push, look at all open pull requests, so that the user does not have to report conflicts:

```sh
gh pr list --json number,title,baseRefName,mergeable
```

`UNKNOWN` means that GitHub is still computing the answer, so ask again. For `CONFLICTING`, resolve the conflict, keep the intent of both sides, and run the checks of `AGENTS.md` again before you push. Update the description when the change or its base is different now.
