package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash"
)

// candidates are transforms under measurement that the Bash tool does not apply. A new idea starts here, is measured on the corpus next to the applied transforms, and moves into bash.Transforms or bash.FitTransforms only for a clear token saving.
var candidates = []bash.Transform{
	{Name: "columns", Version: 1, Apply: tableColumns},
	{Name: "progress", Version: 1, Apply: layerProgress},
	{Name: "identical", Version: 1, Apply: identicalLines},
	{Name: "jsonstream", Version: 1, Apply: jsonStream},
}

// jsonStream compacts output that is two or more JSON values one after another, such as go list -json, onto one line per value, the form JSON lines already have. The json transform only reads one value or JSON lines, so this output reaches the model indented. Text that is anything else is returned unchanged.
func jsonStream(text string) string {
	decoder := json.NewDecoder(strings.NewReader(text))
	var lines []string
	for {
		var value json.RawMessage
		err := decoder.Decode(&value)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return text
		}
		var compact bytes.Buffer
		if json.Compact(&compact, value) != nil {
			return text
		}
		lines = append(lines, compact.String())
	}
	if len(lines) < 2 {
		return text
	}
	return strings.Join(lines, "\n") + "\n"
}

// minimumTableRows is the smallest block treated as a table. Two lines that happen to share a gap are not a table.
const minimumTableRows = 3

// tableColumns rewrites space-padded tables, such as those of docker ps, kubectl get and ls -l, with one tab between cells. A table is a block of at least three lines that each have two spaces in a row after their first word. Cells are cut where every line of the block has a space, so an empty cell becomes an empty field between two tabs and no value moves into a neighbouring column.
func tableColumns(text string) string {
	lines := strings.Split(text, "\n")
	for start := 0; start < len(lines); {
		end := start
		for end < len(lines) && padded(lines[end]) {
			end++
		}
		if end-start >= minimumTableRows {
			rewriteTable(lines[start:end])
			start = end
			continue
		}
		start = max(end, start+1)
	}
	return strings.Join(lines, "\n")
}

// padded reports whether a line has two spaces in a row after its leading indentation, which table padding has and ordinary text almost never does.
func padded(line string) bool {
	return strings.Contains(strings.TrimLeft(line, " "), "  ")
}

// rewriteTable replaces the lines of one table in place. A column of the block is a gap when it is a space, or past the end, in every line; each run of gap columns separates two cells.
func rewriteTable(rows []string) {
	width := 0
	for _, row := range rows {
		width = max(width, len(row))
	}
	gap := make([]bool, width)
	for column := range width {
		gap[column] = true
		for _, row := range rows {
			if column < len(row) && row[column] != ' ' {
				gap[column] = false
				break
			}
		}
	}
	for index, row := range rows {
		var cells []string
		cell := strings.Builder{}
		for column := 0; column < width; column++ {
			if gap[column] {
				if column == 0 || !gap[column-1] {
					cells = append(cells, cell.String())
					cell.Reset()
				}
				continue
			}
			if column < len(row) {
				cell.WriteByte(row[column])
			}
		}
		if width == 0 || !gap[width-1] {
			cells = append(cells, cell.String())
		}
		// A leading gap produces an empty first cell, which only repeats the indentation.
		if len(cells) > 0 && cells[0] == "" && gap[0] {
			cells = cells[1:]
		}
		for cellIndex := range cells {
			cells[cellIndex] = strings.TrimSpace(cells[cellIndex])
		}
		rows[index] = strings.TrimRight(strings.Join(cells, "\t"), "\t")
	}
}

// layerLine matches a docker pull status line for one layer, with the layer's short ID and its status.
var layerLine = regexp.MustCompile(`^([0-9a-f]{12}): (.+)$`)

// layerProgress drops the intermediate status lines of a layer, such as "Pulling fs layer", "Waiting" and "Download complete", when the same layer later reports "Pull complete". A layer that never completes keeps every line, so a failed pull still shows how far each layer came.
func layerProgress(text string) string {
	lines := strings.Split(text, "\n")
	completed := map[string]bool{}
	for _, line := range lines {
		if match := layerLine.FindStringSubmatch(line); match != nil && match[2] == "Pull complete" {
			completed[match[1]] = true
		}
	}
	if len(completed) == 0 {
		return text
	}
	kept := lines[:0]
	for _, line := range lines {
		if match := layerLine.FindStringSubmatch(line); match != nil && completed[match[1]] && match[2] != "Pull complete" {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// identicalLines folds runs of three or more byte-identical lines into the first and a count. Nothing is lost, so unlike the repeats fit step it could run below the limit.
func identicalLines(text string) string {
	lines := strings.Split(text, "\n")
	var folded []string
	for start := 0; start < len(lines); {
		end := start + 1
		for end < len(lines) && lines[end] == lines[start] {
			end++
		}
		folded = append(folded, lines[start])
		if end-start >= 3 {
			folded = append(folded, fmt.Sprintf("[repeated %d more times]", end-start-1))
		} else {
			folded = append(folded, lines[start+1:end]...)
		}
		start = end
	}
	return strings.Join(folded, "\n")
}
