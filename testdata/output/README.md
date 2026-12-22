# Terminal presentation fixtures

`answer.md` and the 80, 24 and 4 column goldens exercise CommonMark plus table, task-list and strikethrough extensions. Wide tables use stacked header-labelled cells. Narrow prose wraps whole Unicode grapheme clusters; code keeps its original internal whitespace and relies on natural terminal wrapping. Tests also cover decoded control entities, inline HTML, combining marks, emoji, long code, unavailable width and descriptor fallback.

`transcript-plain.ansi`, `transcript-light.ansi` and `transcript-dark.ansi` fixture metadata, warnings, errors, answers, known and unknown costs. Only the light/dark samples contain renderer-owned SGR. Actual output never paints a background or detects one. The chosen 256-colour foregrounds are grey 240/250, amber 130/214, red 160/203 and blue 25/75 for light/dark respectively. Basic-colour terminals retain normal metadata foreground and yellow/red/blue accents.

Goldmark v1.7.17 supplies parsing and the AST. Its HTML renderer is never invoked; terminal rendering uses no external resource loading, shell execution, OSC hyperlinks, background queries or syntax highlighting. uniseg v0.4.7 supplies deterministic Unicode grapheme widths for prose and activity. Both dependencies use only Go's standard library. Sanitisation precedes decoration, including decoded entities and destinations.

Initialisation was compared with the unchanged HEAD using `GODEBUG=inittrace=1` on macOS arm64. The Goldmark packages added approximately 0.5 ms, 536 KiB and 3,546 allocations in that sample; uniseg has no runtime package initialiser. The existing fake-provider preparation harness used 100 samples after 10 warm-ups per history size. Before/after preparation medians were 14.598/14.096 ms for a fresh database, 5.274/5.305 ms for one turn and 7.261/7.196 ms for 100 turns. Process medians were 25.378/24.627, 13.644/14.492 and 16.581/17.186 ms respectively. This is a local startup comparison, not a provider/network benchmark or a performance guarantee. Markdown parsing is deferred until a completed eligible terminal turn.

To intentionally regenerate and then review the renderer goldens:

```sh
UIO_UPDATE_OUTPUT_FIXTURES=1 go test ./internal/output -run 'TestMarkdownGolden|TestTranscriptSamples'
go test ./internal/output
```
