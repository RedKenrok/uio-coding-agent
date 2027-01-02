#!/bin/sh
# Keeps your stacked pull requests free of conflicts while you squash them on GitHub, from the lowest to the highest.
#
# Usage: merge-stack.sh [--once]
# Leave it running while you merge, and wait for "ready" before you merge the next one. It ends when no open pull request builds on another one. With --once it looks one time and ends. It is safe to stop it and start it again at any moment.
#
# A squash gives main a new commit that the next branch does not know, so Git sees the same change twice. This script adds a merge of main to the next branch, with the head of the squashed branch as the common start. It only adds a commit, and never rewrites one. It changes only branches of your own pull requests, and pushes nothing when a real conflict remains.
set -u
once=${1:-}
told=" "

# common_start prints the commit up to which main already has the work of a branch. That is the newest commit that the branch shares with main or with a squashed pull request.
common_start() { # BRANCH
    start=$(git merge-base origin/main "origin/$1") || return 1
    for head in $merged; do
        git cat-file -e "$head" 2>/dev/null || git fetch --quiet origin "$head" || return 1
        shared=$(git merge-base "$head" "origin/$1") || continue
        if git merge-base --is-ancestor "$start" "$shared"; then start=$shared; fi
    done
    echo "$start"
}

# update adds main to a branch that still holds the commits of a squashed pull request. It does nothing for another branch without a conflict.
update() { # NUMBER BRANCH
    start=$(common_start "$2") || return 1
    if ! tree=$(git merge-tree --write-tree --merge-base="$start" origin/main "origin/$2" 2>/dev/null); then
        echo "#$1 has a real conflict with main. Nothing was pushed. Ask the agent to solve it."
        return 1
    fi
    [ "$start" != "$(git merge-base origin/main "origin/$2")" ] || return 0
    if [ "$tree" != "$(git rev-parse "origin/$2^{tree}")" ]; then
        echo "#$1 now also holds other work from main, so its files differ from the ones that were tested."
    fi
    commit=$(git commit-tree "$tree" -p "origin/$2" -p origin/main -m "Merge main into $2" -m "Signed-off-by: $(git config user.name) <$(git config user.email)>") || return 1
    git push --quiet origin "$commit:refs/heads/$2"
}

while :; do
    if git fetch --quiet --prune origin &&
        merged=$(gh pr list --author @me --state merged --limit 50 --json headRefOid --jq '.[].headRefOid' 2>/dev/null) &&
        open=$(gh pr list --author @me --state open --limit 100 --json number,headRefName,baseRefName,mergeable --jq 'sort_by(.number) | .[] | [.number, .headRefName, .baseRefName, .mergeable] | join(" ")'); then
        waiting=$(echo "$open" | awk 'NF && $3 != "main"' | wc -l | tr -d ' ')
        pending=0
        main=$(git rev-parse origin/main)
        while read -r number branch base mergeable; do
            # GitHub moves the next pull request to main just after the merge.
            [ "$base" = main ] || continue
            # Each pull request is named once for each state of main and of its branch.
            case "$told" in *" $number:$main:$(git rev-parse "origin/$branch") "*) continue ;; esac
            if ! update "$number" "$branch"; then
                told="$told$number:$main:$(git rev-parse "origin/$branch") "
            elif [ "$mergeable" = MERGEABLE ] && [ "$(git rev-parse "origin/$branch")" = "$(gh pr view "$number" --json headRefOid --jq .headRefOid 2>/dev/null)" ] && [ "$(common_start "$branch")" = "$(git merge-base origin/main "origin/$branch")" ]; then
                echo "#$number is ready: squash it on GitHub."
                told="$told$number:$main:$(git rev-parse "origin/$branch") "
            else
                # GitHub still has to look at the new commit.
                pending=$((pending + 1))
            fi
        done <<LIST
$open
LIST
        if [ "$waiting" -eq 0 ] && [ "$pending" -eq 0 ]; then echo "No open pull request builds on another one, so the script is done."; exit 0; fi
    fi
    [ "$once" != --once ] || exit 0
    sleep 5
done
