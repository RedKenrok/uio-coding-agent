# Skill metadata fixtures

These are reviewed frontmatter cases for uio's Go tests. The Markdown bodies are placeholders that must not appear in the initial catalog. No external validator or Python runtime is required.

Sources:

- [Agent Skills specification](https://agentskills.io/specification): required name/description fields, optional metadata and progressive disclosure. Specification-valid cases use matching directory names when installed by a test.
- [Reference parser](https://github.com/agentskills/agentskills/blob/69ef37e9424c0a7ea9dd2293b559e43ec8176379/skills-ref/src/skills_ref/parser.py) and [validator](https://github.com/agentskills/agentskills/blob/69ef37e9424c0a7ea9dd2293b559e43ec8176379/skills-ref/src/skills_ref/validator.py): reviewed source revision; no source is executed or copied into the runtime.
- [Client integration guide](https://agentskills.io/client-implementation/adding-skills-support): runtime compatibility warnings and metadata-only disclosure.

| Fixture | Classification | Expected result |
| --- | --- | --- |
| quoted.md | Specification-valid | Decode quotes, escapes and inline comments. |
| folded.md | Specification-valid | Decode folded multiline description and optional string metadata. |
| literal.md | Specification-valid | Preserve interior newlines and indented delimiter text. |
| manual.md | Client extension | Keep out of automatic catalogs; disclose metadata on explicit `/skill:manual` invocation. |
| compatible.md | Compatibility-only | Load mismatched/nonconforming name and unknown field with warnings. |
| duplicate.md | uio-rejected | Reject duplicate fields without copying source values into diagnostics. |
| alias.md | uio-rejected | Reject anchors and aliases. |
| invalid.md | uio-rejected | Reject malformed YAML without heuristic repair. |

Additional generated cases in internal/session/metadata_test.go cover character and byte limits, optional types, duplicate nested keys, explicit tags, multiple documents, files, deterministic discovery and frozen-context integration. The spec is a living document; changes require fixture review rather than automatic reinterpretation of stored conversations.
