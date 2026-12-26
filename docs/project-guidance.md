# Project guidance

Put project instructions in `AGENTS.md`: explain how to build and test, which areas require care, and what a completed change should include. At the first message, uio loads `AGENTS.md` files in this order:

1. Your global `$XDG_CONFIG_HOME/uio/AGENTS.md` (normally `~/.config/uio/AGENTS.md`), when it exists.
2. The Git working-tree root `AGENTS.md`, when running inside a Git repository.
3. The nearest `AGENTS.md` from the working directory up to the Git root (outside Git, only the starting directory).

When the root and nearest files resolve to the same file, uio loads it once. All loaded files share the 64 KiB instructions bound, with a visible truncation warning. `uio status --instructions` and the trust question list every loaded file. An unreadable selected file is an error. `AGENTS.md` and project skills may be symbolic links to files in the project or in your uio settings folder (`~/.config/uio`). A link that leads anywhere else, or to a hidden file such as `.env`, is refused with a warning, because a cloned repository or a command could otherwise point it at your credentials.

Editing a captured `AGENTS.md` never rewrites earlier context silently, so the prompt cache stays warm. `uio status` reports each captured file as `unchanged`, `changed`, `missing` or `unreadable`, without printing its text. Run `uio status --refresh` (or `-c REF`) to queue the current files as an additive notice on the next prompt; the notice states that the refreshed instructions replace the earlier ones while keeping the earlier request prefix unchanged.

## Recommended starting `AGENTS.md`

uio sends very little built-in guidance of its own, so models follow your own rules without fighting hidden defaults. Put your personal working-style rules in `~/.config/uio/AGENTS.md` (or `$XDG_CONFIG_HOME/uio/AGENTS.md`) so every project shares them at the start of the cached prefix. Here is a short starting template you can copy and adjust:

```markdown
# Global working rules

- Read the relevant files before editing them.
- Keep changes small and focused on the request; do not refactor unrelated code.
- Run the narrowest check or test that verifies your change, and state clearly what you ran and what you did not verify.
- Keep answers concise and plain so they read well in a terminal or piped to another command.
```

### Work with large output

The model sees only the start and end of long output. uio keeps the [whole output](reference/bash-tool.md#whole-output) in a file that the model can search, so you need no rule for that. But each command starts in a fresh shell. In the [sandbox](permissions.md), files in `$TMPDIR` last until the run ends, so a later command can read what an earlier one filtered or combined. Add rules such as these when your project needs such steps:

```markdown
- Save filtered or combined results that later commands need in $TMPDIR. Do not produce them again.
- Print only what you need: filter with rg, jq or awk before output reaches you.
- Combine steps that do not need a decision in between into one script.
```

## Add a skill

A skill is a folder containing `SKILL.md` with YAML metadata and instructions:

```markdown
---
name: release-notes
description: Draft release notes from completed changes.
---
Read the changes, group them by user-visible effect, and verify referenced issues.
```

Place it in `.agents/skills/release-notes/`. The nearest usable project skills folder wins within the same Git boundary. Global skills in `$XDG_CONFIG_HOME/uio/skills` (normally `~/.config/uio/skills`) are merged independently; project names shadow global names. The legacy `~/.agents/skills` is not searched. Copy personal skills to the global folder yourself.

The first message captures names, descriptions and paths, with separate default caps of 100 automatic and 100 manual-only entries. Bodies load later through Bash when relevant. New skills appear only in a new conversation; body edits are visible when read. Invalid metadata is skipped with diagnostics, detailed under `-v`. YAML `name` and `description` must be strings. `disable-model-invocation: true` hides a skill from automatic selection while allowing explicit invocation:

```sh
uio "/skill:release-notes Draft this release's notes"
```

Use the exact frontmatter name at the beginning of the prompt. Unknown names or invocation with disabled tools exit 2 before admission. Manual-only skills cannot be invoked by subagents. This visibility setting does not restrict filesystem access. A conversation that starts with tools disabled gets no skill catalogue or command list. When a later prompt enables tools, uio discovers them and adds them to the "Tool access has been granted" notice so the cached prefix stays unchanged.

Forks and compacted conversations retain captured instructions and skill selection; a compaction repeats the project context verbatim. [Requests and replay](technical/requests-and-replay.md) documents parsing bounds, discovery precedence and the exact captured context.


[User documentation](README.md) | [Implementation](technical/requests-and-replay.md)
