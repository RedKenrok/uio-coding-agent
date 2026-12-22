package output

import (
	"io"
	"strings"
)

// streamBlock is one complete Markdown block ready to render and write to the terminal during live streaming.
type streamBlock struct {
	text       string
	isListItem bool
	endsList   bool
}

// markdownStreamer buffers streamed Markdown deltas until a complete block ends (a blank line outside a code fence, a heading, a closed fenced code block, or a finished list item), keeping tables intact until they finish. Already-written blocks stay on the terminal if the run is interrupted.
type markdownStreamer struct {
	flushed strings.Builder
	pending string
	printed bool
	inList  bool
}

// Reset clears the streamer state between turns of a run.
func (streamer *markdownStreamer) Reset() {
	streamer.flushed.Reset()
	streamer.pending = ""
	streamer.printed = false
	streamer.inList = false
}

// Flushed returns the raw Markdown bytes already emitted in this turn.
func (streamer *markdownStreamer) Flushed() string {
	return streamer.flushed.String()
}

// Append adds delta to the buffer and returns any newly completed blocks ready to print.
func (streamer *markdownStreamer) Append(delta string) []streamBlock {
	streamer.pending += delta
	var blocks []streamBlock
	for {
		block, consumed, ok := nextStreamBlock(streamer.pending)
		if !ok {
			break
		}
		streamer.flushed.WriteString(streamer.pending[:consumed])
		streamer.pending = streamer.pending[consumed:]
		if strings.TrimSpace(block.text) != "" {
			blocks = append(blocks, block)
		}
	}
	return blocks
}

// Flush renders and writes block to presentation's stdout, preserving blank-line separation between blocks while keeping consecutive tight list items adjacent.
func (streamer *markdownStreamer) Flush(presentation *Presentation, block streamBlock) error {
	width := presentation.Width()
	if width == 0 {
		width = 80
	}
	rendered := strings.TrimRight(presentation.renderMarkdown(block.text, width), "\n")
	if rendered == "" {
		return nil
	}
	if !streamer.printed {
		presentation.StreamingText()
		presentation.BeginText()
	}
	prefix := ""
	if streamer.printed && (!streamer.inList || !block.isListItem) {
		prefix = "\n"
	}
	streamer.printed = true
	streamer.inList = block.isListItem && !block.endsList
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	if presentation.outputError != nil {
		return presentation.outputError
	}
	_, presentation.outputError = io.WriteString(presentation.stdout, prefix+rendered+"\n")
	return presentation.outputError
}

// nextStreamBlock inspects complete lines in buffer and returns the first completed Markdown block with the exact byte count consumed from buffer.
func nextStreamBlock(buffer string) (streamBlock, int, bool) {
	// Skip leading blank lines once their newline has arrived.
	offset := 0
	for {
		newline := strings.IndexByte(buffer[offset:], '\n')
		if newline < 0 {
			return streamBlock{}, 0, false
		}
		line := buffer[offset : offset+newline+1]
		if strings.TrimSpace(line) != "" {
			break
		}
		offset += newline + 1
	}
	if offset > 0 {
		return streamBlock{}, offset, true
	}

	// Scan complete lines starting at offset 0.
	firstEnd := strings.IndexByte(buffer, '\n')
	if firstEnd < 0 {
		return streamBlock{}, 0, false
	}
	firstLine := buffer[:firstEnd+1]

	// ATX heading completes immediately on its newline.
	if isATXHeading(firstLine) {
		return streamBlock{text: firstLine}, len(firstLine), true
	}

	// Fenced code block stays buffered until its matching closing fence line arrives.
	if fenceChar, fenceLen, ok := openingFence(firstLine); ok {
		position := len(firstLine)
		for {
			newline := strings.IndexByte(buffer[position:], '\n')
			if newline < 0 {
				return streamBlock{}, 0, false
			}
			lineEnd := position + newline + 1
			if isClosingFence(buffer[position:lineEnd], fenceChar, fenceLen) {
				return streamBlock{text: buffer[:lineEnd]}, lineEnd, true
			}
			position = lineEnd
		}
	}

	// Table blocks stay buffered until a blank line or a non-table line follows them.
	if looksLikeTableLine(firstLine) {
		position := len(firstLine)
		for {
			newline := strings.IndexByte(buffer[position:], '\n')
			if newline < 0 {
				return streamBlock{}, 0, false
			}
			lineEnd := position + newline + 1
			line := buffer[position:lineEnd]
			if strings.TrimSpace(line) == "" {
				return streamBlock{text: buffer[:position]}, lineEnd, true
			}
			if !looksLikeTableLine(line) && position > len(firstLine) {
				// Non-table line ended the table; emit the table without consuming the new line.
				return streamBlock{text: buffer[:position]}, position, true
			}
			position = lineEnd
		}
	}

	// List item stays buffered until a sibling top-level list item starts, a blank line arrives, or another block opener (heading/fence) starts.
	if isTopLevelListItem(firstLine) {
		position := len(firstLine)
		for {
			newline := strings.IndexByte(buffer[position:], '\n')
			if newline < 0 {
				return streamBlock{}, 0, false
			}
			lineEnd := position + newline + 1
			line := buffer[position:lineEnd]
			if strings.TrimSpace(line) == "" {
				return streamBlock{text: buffer[:position], isListItem: true, endsList: true}, lineEnd, true
			}
			if isTopLevelListItem(line) {
				return streamBlock{text: buffer[:position], isListItem: true, endsList: false}, position, true
			}
			if isATXHeading(line) {
				return streamBlock{text: buffer[:position], isListItem: true, endsList: true}, position, true
			}
			if _, _, ok := openingFence(line); ok {
				return streamBlock{text: buffer[:position], isListItem: true, endsList: true}, position, true
			}
			position = lineEnd
		}
	}

	// Ordinary paragraph, blockquote, thematic break or HTML block flushes on a blank line, or before a heading or fenced code block.
	position := len(firstLine)
	for {
		newline := strings.IndexByte(buffer[position:], '\n')
		if newline < 0 {
			return streamBlock{}, 0, false
		}
		lineEnd := position + newline + 1
		line := buffer[position:lineEnd]
		if strings.TrimSpace(line) == "" {
			return streamBlock{text: buffer[:position]}, lineEnd, true
		}
		if isATXHeading(line) {
			return streamBlock{text: buffer[:position]}, position, true
		}
		if _, _, ok := openingFence(line); ok {
			return streamBlock{text: buffer[:position]}, position, true
		}
		position = lineEnd
	}
}

// isATXHeading reports whether line is a CommonMark ATX heading (# through ###### followed by space or end of line).
func isATXHeading(line string) bool {
	trimmed := strings.TrimRight(line, "\r\n")
	spaces := 0
	for spaces < len(trimmed) && spaces < 3 && trimmed[spaces] == ' ' {
		spaces++
	}
	rest := trimmed[spaces:]
	hashes := 0
	for hashes < len(rest) && hashes < 6 && rest[hashes] == '#' {
		hashes++
	}
	if hashes == 0 {
		return false
	}
	if hashes == len(rest) {
		return true
	}
	return rest[hashes] == ' ' || rest[hashes] == '\t'
}

// openingFence parses a CommonMark opening code fence (3+ backticks or tildes with up to 3 leading spaces).
func openingFence(line string) (byte, int, bool) {
	trimmed := strings.TrimRight(line, "\r\n")
	spaces := 0
	for spaces < len(trimmed) && spaces < 3 && trimmed[spaces] == ' ' {
		spaces++
	}
	rest := trimmed[spaces:]
	if len(rest) < 3 || (rest[0] != '`' && rest[0] != '~') {
		return 0, 0, false
	}
	marker := rest[0]
	count := 0
	for count < len(rest) && rest[count] == marker {
		count++
	}
	if count < 3 {
		return 0, 0, false
	}
	// CommonMark forbids backticks in the info string of a backtick fence.
	if marker == '`' && strings.ContainsRune(rest[count:], '`') {
		return 0, 0, false
	}
	return marker, count, true
}

// isClosingFence reports whether line closes an open fenced code block of marker and at least minCount characters.
func isClosingFence(line string, marker byte, minCount int) bool {
	trimmed := strings.TrimRight(line, "\r\n")
	spaces := 0
	for spaces < len(trimmed) && spaces < 3 && trimmed[spaces] == ' ' {
		spaces++
	}
	rest := trimmed[spaces:]
	count := 0
	for count < len(rest) && rest[count] == marker {
		count++
	}
	if count < minCount {
		return false
	}
	return strings.Trim(rest[count:], " \t") == ""
}

// looksLikeTableLine reports whether line contains a pipe character that could belong to a GFM table row or separator.
func looksLikeTableLine(line string) bool {
	return strings.ContainsRune(line, '|')
}

// isTopLevelListItem reports whether line begins an unindented unordered or ordered Markdown list item.
func isTopLevelListItem(line string) bool {
	trimmed := strings.TrimRight(line, "\r\n")
	if len(trimmed) < 2 {
		return false
	}
	if (trimmed[0] == '-' || trimmed[0] == '*' || trimmed[0] == '+') && (trimmed[1] == ' ' || trimmed[1] == '\t') {
		// Exclude thematic breaks such as "- - -".
		if strings.Trim(trimmed, "-*_ \t") == "" && strings.Count(trimmed, string(trimmed[0])) >= 3 {
			return false
		}
		return true
	}
	digits := 0
	for digits < len(trimmed) && digits < 9 && trimmed[digits] >= '0' && trimmed[digits] <= '9' {
		digits++
	}
	if digits > 0 && digits+1 < len(trimmed) && (trimmed[digits] == '.' || trimmed[digits] == ')') && (trimmed[digits+1] == ' ' || trimmed[digits+1] == '\t') {
		return true
	}
	return false
}
