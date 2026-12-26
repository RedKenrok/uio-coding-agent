package bash

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/mediafile"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
)

// Capture retains the beginning and end without allocating in proportion to a flood. Total counts every byte written, so the caller can report the real size and how much was left out.
type Capture struct {
	Limit int
	Total int64
	// raw holds every byte of an output that can hold images or PDFs, because such a file must reach the model whole, or be described to a model that does not read it, while the head and tail keep only part of a large output. It is dropped, and overflow set, past imageOutputLimit, or past Limit while no NUL byte or PDF signature has shown that the output holds a file. So a text flood keeps only the head and tail in memory.
	raw      []byte
	overflow bool
	// media is set once a NUL byte or a PDF signature appears while raw is still kept.
	media bool
	// late is set when a NUL byte appears after raw was dropped for text, so the files in it can no longer be shown.
	late bool
	// binary is set once a NUL byte shows the output is not only text.
	binary bool
	head   []byte
	// tail is a ring buffer of the last bytes; tailStart is the position of its oldest byte once it is full.
	tail      []byte
	tailStart int
	// files takes the whole text once it is too long for raw; nil keeps none.
	files *OutputFiles
	// file holds every byte so far, from the moment raw was dropped for text.
	file *outputFile
}

// Write keeps the first half of Limit bytes in head and the most recent other half in the tail ring, and counts the rest. Text past Limit also goes to a file when the capture has files. It never fails, because a file that cannot be written is only left out.
func (capture *Capture) Write(data []byte) (int, error) {
	written := len(data)
	capture.Total += int64(written)
	binary := bytes.IndexByte(data, 0) >= 0
	capture.late = capture.late || binary && capture.overflow && !capture.media
	capture.binary = capture.binary || binary
	capture.keepRaw(data)
	half := capture.Limit / 2
	take := min(max(half-len(capture.head), 0), len(data))
	capture.head = append(capture.head, data[:take]...)
	data = data[take:]
	capacity := capture.Limit - half
	for _, value := range data {
		if len(capture.tail) < capacity {
			capture.tail = append(capture.tail, value)
		} else if capacity > 0 {
			capture.tail[capture.tailStart] = value
			capture.tailStart = (capture.tailStart + 1) % capacity
		}
	}
	return written, nil
}

// keepRaw adds data to raw while the output may still hold an image or PDF that has to reach the model whole. Text that outgrows raw moves to a file, so the model can still read all of it while memory stays bounded.
func (capture *Capture) keepRaw(data []byte) {
	if capture.overflow {
		if capture.late {
			// The model gets a summary of binary output, which names no file.
			capture.file.discard()
		}
		capture.file.write(data)
		return
	}
	capture.raw = append(capture.raw, data...)
	if !capture.media {
		// The window starts a few bytes before data, so a signature split between two writes is still found.
		window := capture.raw[max(len(capture.raw)-len(data)-len(pdfSignature)+1, 0):]
		capture.media = capture.binary || bytes.Contains(window, pdfSignature)
	}
	if len(capture.raw) > imageOutputLimit || !capture.media && len(capture.raw) > capture.Limit {
		if !capture.media {
			capture.file = capture.files.create()
			capture.file.write(capture.raw)
		}
		capture.overflow, capture.raw = true, nil
	}
}

// save keeps the whole output in a file and returns the text that names it for the model, or an empty string when the output is not only text or no file could be made.
func (capture *Capture) save() string {
	if capture.binary || len(capture.Found()) > 0 {
		return ""
	}
	if !capture.overflow {
		capture.file = capture.files.create()
		capture.file.write(capture.raw)
	}
	return capture.file.keep()
}

// pdfSignature starts every PDF. A PDF written without compressed streams holds no NUL byte, so this is the only sign of it in the output.
var pdfSignature = []byte("%PDF-")

// imageOutputLimit bounds the output of one command that can hold images or PDFs, so one large original can still be read and shrunk. Each image sent is at most mediafile.MaxBytes, so even without shrinking the images of one output are about 28 MB in base64, a small part of Anthropic's 128 MB request limit, which the rest of the conversation shares. PDFs have their own bound per request in the transport.
const imageOutputLimit = mediafile.MaxOriginalBytes

// Found returns the whole images and PDFs in the output with their offsets in Raw. Every image holds a NUL byte, in a length field or a block terminator, so text output is searched only when it names the PDF signature: a PDF written without compressed streams can be plain bytes.
func (capture *Capture) Found() []mediafile.Found {
	if capture.overflow || !capture.media {
		return nil
	}
	return mediafile.Find(capture.raw)
}

// Raw returns every byte of the output, or nil when the output went past what keepRaw holds.
func (capture *Capture) Raw() []byte { return capture.raw }

// TooLarge reports binary output that went past imageOutputLimit, which may have held images or PDFs that cannot be shown.
func (capture *Capture) TooLarge() bool { return capture.overflow && capture.binary && !capture.late }

// Late reports binary output that started after more than Limit bytes of text, so the files in it were not kept.
func (capture *Capture) Late() bool { return capture.late }

// Binary reports whether the output held a NUL byte, which text output never does.
func (capture *Capture) Binary() bool { return capture.binary }

// noteRoom is the space the note about dropped bytes takes in a full capture. A smaller limit than noteLimit has no room for it, and gets the plain marker of bound.
const (
	noteRoom  = 32
	noteLimit = 1024
)

// parts returns the kept start and end of the output, and how many bytes between them are missing. A cut output gives up a few more bytes, so its text and the note fit the limit together.
func (capture *Capture) parts() (head, tail []byte, dropped int64) {
	head, tail = capture.head, capture.tail
	if capture.Total <= int64(capture.Limit) {
		return head, tail, 0
	}
	if capture.tailStart > 0 {
		// Unroll the ring so the oldest byte comes first.
		tail = append(append([]byte{}, capture.tail[capture.tailStart:]...), capture.tail[:capture.tailStart]...)
	}
	if capture.Limit >= noteLimit {
		head, tail = head[:len(head)-noteRoom/2], tail[noteRoom/2:]
		// A cut inside a character would leave a replacement character on each side of the note.
		for step := 1; step < utf8.UTFMax && !utf8.RuneStart(tail[0]); step++ {
			tail = tail[1:]
		}
		for step := 1; step < utf8.UTFMax; step++ {
			if last, size := utf8.DecodeLastRune(head); last != utf8.RuneError || size != 1 {
				break
			}
			head = head[:len(head)-1]
		}
	}
	return head, tail, capture.Total - int64(len(head)+len(tail))
}

// dropped is how many bytes of the output Text leaves out, or zero when it holds all of them.
func (capture *Capture) dropped() int64 {
	_, _, dropped := capture.parts()
	return dropped
}

// Text returns the captured output in order, with a note where bytes were dropped, cleaned of escape sequences and bounded by the limit.
func (capture *Capture) Text() string {
	head, tail, dropped := capture.parts()
	switch {
	case dropped == 0:
		return bound(textutil.Clean(finalFrames(string(head)+string(tail))), capture.Limit)
	case capture.Limit < noteLimit:
		return bound(textutil.Clean(finalFrames(string(head)+droppedNote(dropped)+string(tail))), capture.Limit)
	}
	// Each side is cleaned and bounded alone, so neither an escape sequence that the cut left open nor bytes that grow when cleaned can remove the note.
	half := (capture.Limit - noteRoom) / 2
	return bound(textutil.Clean(finalFrames(string(head))), half) + droppedNote(dropped) + bound(textutil.Clean(finalFrames(string(tail))), half)
}

// droppedNote stands in the stored output where the capture dropped bytes.
func droppedNote(dropped int64) string { return "\n[truncated " + textutil.Size(dropped) + "]\n" }

// finalFrames keeps what a terminal would show of lines that redraw themselves. Progress bars from tools such as npm, pip, curl and git clone print each frame after a carriage return; removing the carriage returns without applying them, as Clean does, would join every frame into one long line. Within a line only the text after the last carriage return is kept. Carriage returns at the end of a line are skipped when looking for that last one, so a CRLF line ending or a bar that ends with a carriage return keeps its final frame. The remaining carriage returns are left for Clean, which removes them. Overwritten text is dropped rather than merged, because a shorter final frame such as "done" usually replaces the bar instead of correcting a few of its characters.
func finalFrames(text string) string {
	if !strings.Contains(text, "\r") {
		return text
	}
	var builder strings.Builder
	builder.Grow(len(text))
	for {
		line, rest, more := strings.Cut(text, "\n")
		body := strings.TrimRight(line, "\r")
		if index := strings.LastIndexByte(body, '\r'); index >= 0 {
			builder.WriteString(body[index+1:])
		} else {
			builder.WriteString(body)
		}
		builder.WriteString(line[len(body):])
		if !more {
			return builder.String()
		}
		builder.WriteByte('\n')
		text = rest
	}
}

// Truncate cuts output for the model to at most limit tokens of the tokenizer family, which is exact for o200k and an estimate for the others. Build and test failures usually report their cause at the end, so a quarter of the budget keeps the start, where the command echo and early errors appear, and the rest keeps the end. The marker states the size and about how many tokens were left out, so the model can tell the excerpt from the whole output and judge whether rerunning a narrower command is worth it. The cut is deterministic, so replaying a stored result always produces the same bytes. dropped is how many bytes the capture already left out of text; the marker counts them too when it replaces the note about them. saved names the file with the whole output for the marker, or is empty.
func Truncate(text string, limit int, family tokens.Family, dropped int64, saved string) string {
	if tokens.Within(family, text, limit) {
		return text
	}
	profile := tokens.Measure(family, text)
	// The marker for the whole output costs about as many tokens as the one the cut produces. The loop corrects the few tokens by which a shorter number, such as "10 MiB" for "9.8 MiB", can differ.
	available := max(limit-tokens.Count(family, omitted(len(text), profile.Total(), dropped, saved)), 0)
	for {
		excerpt := cut(text, profile, available, dropped, saved)
		// Counting the parts separately can miss a token or two where they join, so the joined excerpt is counted again and cut once more with the excess taken off the budget.
		over := tokens.Count(family, excerpt) - limit
		if over <= 0 || available == 0 {
			return excerpt
		}
		available = max(available-over, 0)
	}
}

// cut keeps about a quarter of available tokens from the start of text and the rest from its end, joined by the marker.
func cut(text string, profile tokens.Profile, available int, dropped int64, saved string) string {
	head := profile.Prefix(available / 4)
	tail := max(profile.Suffix(available-available/4), head)
	// Stored output is valid UTF-8, but an o200k token can end inside a character. Stepping at most one rune keeps both cuts whole without scanning far through bytes that are not.
	for step := 1; step < utf8.UTFMax && head > 0 && !utf8.RuneStart(text[head]); step++ {
		head--
	}
	for step := 1; step < utf8.UTFMax && tail < len(text) && !utf8.RuneStart(text[tail]); step++ {
		tail++
	}
	// A cut inside a line leaves half a log line or half a JSON record at each end. When a line boundary is near, the cuts move to it and keep whole lines only; giving up at most half of the head or tail keeps a single long line from emptying either part.
	if newline := strings.LastIndexByte(text[:head], '\n'); newline >= 0 && newline+1 >= head/2 {
		head = newline + 1
	}
	if newline := strings.IndexByte(text[tail:], '\n'); newline >= 0 && newline+1 <= (len(text)-tail)/2 && tail > 0 && text[tail-1] != '\n' {
		tail += newline + 1
	}
	if dropped > 0 && !strings.Contains(text[head:tail], droppedNote(dropped)) {
		dropped = 0
	}
	marker := omitted(tail-head, profile.Between(head, tail), dropped, saved)
	if head > 0 && text[head-1] == '\n' {
		// The head already ends its line, so the marker needs no newline of its own.
		marker = marker[1:]
	}
	return text[:head] + marker + text[tail:]
}

// omitted is the marker that replaces the part Truncate leaves out, of the given bytes and tokens. The tokens of bytes that the capture dropped earlier are estimated from the rate of that part. saved names the file with the whole output, unless it is empty.
func omitted(bytes, count int, dropped int64, saved string) string {
	if dropped > 0 && bytes > 0 {
		count += int(float64(dropped) * float64(count) / float64(bytes))
	}
	reference := ""
	if saved != "" {
		reference = "; " + core.SavedOutputNote + saved
	}
	return fmt.Sprintf("\n[%s omitted, about %d tokens%s]\n", textutil.Size(int64(bytes)+dropped), count, reference)
}

// bound enforces a byte ceiling on already cleaned text. Sanitizing invalid bytes can expand UTF-8, so the ceiling must be applied again after cleaning.
func bound(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(text) <= limit {
		return text
	}
	marker := "\n[truncated]\n"
	if limit < len(marker) {
		return marker[:limit]
	}
	available := limit - len(marker)
	head := (available + 1) / 2
	tail := len(text) - available/2
	for head > 0 && !utf8.ValidString(text[:head]) {
		head--
	}
	for tail < len(text) && !utf8.RuneStart(text[tail]) {
		tail++
	}
	return text[:head] + marker + text[tail:]
}
