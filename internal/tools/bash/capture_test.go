package bash

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
)

// TestFloodCapture protects the memory bound: a flood of output keeps only the head and tail, counts every byte and marks the cut.
func TestFloodCapture(t *testing.T) {
	capture := Capture{Limit: 32}
	// Capture writes only to bounded memory and always returns a nil error.
	_, _ = capture.Write([]byte("head:"))
	for i := 0; i < 10000; i++ {
		// Capture writes only to bounded memory and always returns a nil error.
		_, _ = capture.Write([]byte("0123456789"))
	}
	// Capture writes to bounded memory and always returns a nil error.
	_, _ = capture.Write([]byte("tail"))
	text := capture.Text()
	if len(capture.head)+len(capture.tail) > 32 || !strings.HasPrefix(text, "head:") || !strings.HasSuffix(text, "tail") || !strings.Contains(text, "truncated") {
		t.Fatal(text)
	}
	if capture.Total != 100009 {
		t.Fatal(capture.Total)
	}
}

// TestCutOutputKeepsItsSize protects the size of an output that is cut twice: the stored text says how much the capture dropped, also after bytes that grow or vanish when cleaned, and the shorter excerpt for the model counts those bytes too.
func TestCutOutputKeepsItsSize(t *testing.T) {
	for name, unit := range map[string]string{"text": "0123456789abcde\n", "invalid bytes": "\xff\xfe\xfd\n", "open escape": "\x1b]0;title", "wide characters": "é漢字\n"} {
		capture := Capture{Limit: 256 << 10}
		for capture.Total < 5<<20 {
			_, _ = capture.Write([]byte(unit))
		}
		text := capture.Text()
		if len(text) > capture.Limit || !utf8.ValidString(text) || !strings.Contains(text, "\n[truncated 4.") {
			t.Fatalf("%s: %d bytes without the size of the cut", name, len(text))
		}
		if name != "text" {
			continue
		}
		for _, family := range families {
			excerpt := Truncate(text, 1024, family, capture.dropped(), "")
			if !strings.Contains(excerpt, "[5.0 MiB omitted, about ") || tokens.Count(family, excerpt) > 1024 {
				t.Fatal(excerpt)
			}
		}
	}
}

// TestInvalidBytesAndANSI protects the cleaning of captured text: invalid UTF-8 becomes the replacement character and escape sequences are removed.
func TestInvalidBytesAndANSI(t *testing.T) {
	capture := Capture{Limit: 100}
	// Capture writes to bounded memory and always returns a nil error.
	_, _ = capture.Write([]byte("\xff\x1b[31mred\x1b[0m"))
	if capture.Text() != "�red" || !utf8.ValidString(capture.Text()) {
		t.Fatal(capture.Text())
	}
}

// TestSanitizedStorageCeiling protects the byte ceiling after cleaning, which can make invalid bytes longer.
func TestSanitizedStorageCeiling(t *testing.T) {
	capture := Capture{Limit: 100}
	// Capture writes to bounded memory and always returns a nil error.
	_, _ = capture.Write([]byte(strings.Repeat("\xff", 10000)))
	text := capture.Text()
	if len(text) > 100 || !utf8.ValidString(text) {
		t.Fatal(len(text), text)
	}
}

// families are the tokenizer families the cut is tested with: o200k is an exact count, claude stands for every estimate.
var families = []tokens.Family{tokens.O200k, tokens.Claude}

// numberedLines returns count lines of the form "line 0001", which every family counts at a steady rate.
func numberedLines(count int) string {
	var builder strings.Builder
	for i := 0; i < count; i++ {
		fmt.Fprintf(&builder, "line %04d\n", i)
	}
	return builder.String()
}

// parseMarker reads the size, such as "12 KiB", and the token count of a marker, the text between "[" and "]".
func parseMarker(marker string) (size string, omittedTokens int, err error) {
	size, rest, _ := strings.Cut(marker, " omitted, ")
	_, err = fmt.Sscanf(rest, "about %d tokens", &omittedTokens)
	return size, omittedTokens, err
}

// TestTruncateAroundLimit protects the boundary: output that costs exactly the limit stays whole, and one token more is cut to within the limit and keeps its end.
func TestTruncateAroundLimit(t *testing.T) {
	for _, family := range families {
		text := numberedLines(300) + "y"
		limit := tokens.Count(family, text)
		if got := Truncate(text, limit, family, 0, ""); got != text {
			t.Fatal(family, "output at the limit must stay whole")
		}
		got := Truncate(text, limit-1, family, 0, "")
		if got == text || tokens.Count(family, got) > limit-1 || !strings.HasSuffix(got, "y") || !strings.Contains(got, " omitted, about ") {
			t.Fatal(family, tokens.Count(family, got), got)
		}
	}
}

// TestTruncateKeepsQuarterHeadAndTail protects the split of the budget (a quarter for the start, the rest for the end), the accuracy of the omitted counts and that both cuts fall on line boundaries.
func TestTruncateKeepsQuarterHeadAndTail(t *testing.T) {
	for _, family := range families {
		text := numberedLines(4000) + "error: cause at the end\n"
		got := Truncate(text, 1024, family, 0, "")
		head, tail, ok := strings.Cut(got, "[")
		if !ok || tokens.Count(family, got) > 1024 || !strings.HasPrefix(text, head) || !strings.HasSuffix(got, "error: cause at the end\n") {
			t.Fatal(family, tokens.Count(family, got), got)
		}
		marker, rest, _ := strings.Cut(tail, "]\n")
		size, omittedTokens, err := parseMarker(marker)
		if err != nil {
			t.Fatal(family, marker, err)
		}
		// The marker must give the size of exactly the part between the kept head and tail, and for about their tokens.
		if size != textutil.Size(int64(len(text)-len(head)-len(rest))) || !strings.HasSuffix(text, rest) {
			t.Fatal(family, len(head), size, len(rest), len(text))
		}
		if exact := tokens.Count(family, text[len(head):len(text)-len(rest)]); omittedTokens < exact-2 || omittedTokens > exact+2 {
			t.Fatal(family, "omitted tokens", omittedTokens, exact)
		}
		headTokens, tailTokens := tokens.Count(family, head), tokens.Count(family, rest)
		if headTokens > tailTokens/3+8 || headTokens < tailTokens/3-16 {
			t.Fatal(family, "expected a quarter of the budget for the head", headTokens, tailTokens)
		}
		// Both cuts fall on line boundaries, so no line is kept in part.
		if !strings.HasSuffix(head, "\n") || !strings.HasPrefix(rest, "line ") {
			t.Fatalf("%s: cuts inside lines: %q ... %q", family, head[len(head)-12:], rest[:12])
		}
	}
}

// TestTruncateCutsInsideAVeryLongLine protects the fallback to a cut inside a line when no line boundary is near.
func TestTruncateCutsInsideAVeryLongLine(t *testing.T) {
	for _, family := range families {
		// One line longer than the budget has no boundary near the cut, so the cut inside it stays.
		text := "start\n" + strings.Repeat("word ", 10000) + "\nend\n"
		got := Truncate(text, 500, family, 0, "")
		if tokens.Count(family, got) > 500 || !strings.HasPrefix(got, "start\nword") || !strings.Contains(got, "\n[") || !strings.HasSuffix(got, "word \nend\n") {
			t.Fatal(family, got)
		}
	}
}

// TestTruncateMultiByteCutPoints protects that a cut never splits a multi-byte character, whatever its alignment. An o200k token can end inside a character, so this holds only because the cut moves to the next character boundary.
func TestTruncateMultiByteCutPoints(t *testing.T) {
	for _, family := range families {
		// Each offset shifts the multi-byte runes against both cut points, so every alignment of a cut inside a rune is exercised.
		for offset := 0; offset < 4; offset++ {
			text := strings.Repeat("a", offset) + strings.Repeat("😀é漢", 600) + "é"
			for _, limit := range []int{64, 65, 66, 67, 100, 1001} {
				got := Truncate(text, limit, family, 0, "")
				if tokens.Count(family, got) > limit || !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
					t.Fatal(family, offset, limit, tokens.Count(family, got), got)
				}
				if !strings.HasSuffix(got, "é") || !strings.Contains(got, " omitted, about ") {
					t.Fatal(family, offset, limit, got)
				}
			}
		}
	}
}

// TestTruncateTinyLimit protects that a limit too small for the marker leaves only the marker, which still says how much was left out.
func TestTruncateTinyLimit(t *testing.T) {
	for _, family := range families {
		text := numberedLines(100)
		for _, limit := range []int{1, 5} {
			got := Truncate(text, limit, family, 0, "")
			if got != omitted(len(text), tokens.Count(family, text), 0, "")[1:] && got != omitted(len(text), tokens.Count(family, text), 0, "") {
				t.Fatalf("%s %d: %q", family, limit, got)
			}
		}
	}
}

// TestFinalFrames protects the redraw rule: only the last frame of a carriage-return line is kept, and line endings survive.
func TestFinalFrames(t *testing.T) {
	for _, testCase := range []struct{ input, want string }{
		{"plain\noutput\n", "plain\noutput\n"},
		{"10%\r20%\r100%\ndone\n", "100%\ndone\n"},
		{"50%\r100%\r\n", "100%\r\n"},
		{"crlf\r\nfile\r\n", "crlf\r\nfile\r\n"},
		{"\x1b[2K\r30%\x1b[2K\r60%", "60%"},
		{"a\r\rb\r", "b\r"},
		{"\r", "\r"},
		{"", ""},
	} {
		if got := finalFrames(testCase.input); got != testCase.want {
			t.Errorf("finalFrames(%q) = %q, want %q", testCase.input, got, testCase.want)
		}
	}
}

// TestCaptureKeepsFinalProgressFrame protects that a progress bar written through Capture reads as its final state.
func TestCaptureKeepsFinalProgressFrame(t *testing.T) {
	capture := Capture{Limit: 1000}
	for i := 0; i <= 100; i += 10 {
		// Capture writes to bounded memory and always returns a nil error.
		_, _ = fmt.Fprintf(&capture, "\rDownloading %d%%", i)
	}
	// Capture writes to bounded memory and always returns a nil error.
	_, _ = capture.Write([]byte("\r\nInstalled\r\n"))
	if got := capture.Text(); got != "Downloading 100%\nInstalled\n" {
		t.Fatalf("%q", got)
	}
}

// FuzzFinalFrames protects that finalFrames is deterministic, idempotent, keeps the line count and never breaks valid UTF-8.
func FuzzFinalFrames(f *testing.F) {
	for _, seed := range []string{"10%\r20%\n", "crlf\r\n", "\r\r\n\r", "\xff\r\x1b[K"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		got := finalFrames(input)
		if got != finalFrames(input) || finalFrames(got) != got {
			t.Fatalf("not deterministic or not idempotent: %q", input)
		}
		// Frames only ever remove text, never lines, so the line count must survive.
		if strings.Count(got, "\n") != strings.Count(input, "\n") || len(got) > len(input) {
			t.Fatalf("%q became %q", input, got)
		}
		if utf8.ValidString(input) && !utf8.ValidString(got) {
			t.Fatalf("%q became invalid UTF-8 %q", input, got)
		}
	})
}

// FuzzTruncate protects that Truncate stays within the limit, keeps valid UTF-8 and that its marker accounts for the removed bytes.
func FuzzTruncate(f *testing.F) {
	f.Add("line 1\nline 2\nline 3\nline 4\n", 20, false)
	f.Add(strings.Repeat("😀\n", 30), 40, true)
	f.Add(strings.Repeat("x", 300)+"\n"+strings.Repeat("y", 300), 100, false)
	f.Fuzz(func(t *testing.T, text string, limit int, exact bool) {
		family := tokens.Claude
		if exact {
			family = tokens.O200k
		}
		// Captured output is always clean, valid UTF-8; the marker check below needs text without brackets of its own.
		if limit < 1 || limit > 1<<16 || textutil.Clean(text) != text || strings.Contains(text, "[") {
			return
		}
		got := Truncate(text, limit, family, 0, "")
		if !utf8.ValidString(got) {
			t.Fatalf("Truncate(%q, %d) = %q", text, limit, got)
		}
		head, rest, cut := strings.Cut(got, "[")
		if !cut {
			if got != text || tokens.Count(family, text) > limit {
				t.Fatalf("Truncate(%q, %d) = %q", text, limit, got)
			}
			return
		}
		marker, tail, ok := strings.Cut(rest, "]\n")
		size, _, err := parseMarker(marker)
		if !ok || err != nil {
			t.Fatalf("no marker in %q", got)
		}
		// A limit too small for the marker leaves little more than the marker; any other cut stays within the limit.
		if limit >= tokens.Count(family, omitted(len(text), tokens.Count(family, text), 0, ""))+8 && tokens.Count(family, got) > limit {
			t.Fatalf("Truncate(%q, %d) = %q costs %d", text, limit, got, tokens.Count(family, got))
		}
		head = strings.TrimSuffix(head, "\n")
		// The newline before the marker can belong to the text, so the size may leave out one byte.
		removed := int64(len(text) - len(head) - len(tail))
		if !strings.HasPrefix(text, head) || !strings.HasSuffix(text, tail) || size != textutil.Size(removed) && size != textutil.Size(removed-1) {
			t.Fatalf("marker does not account for the cut: %q from %q", got, text)
		}
	})
}
