package app

import (
	"bytes"
	"context"
	byteorder "encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/mediafile"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// paddedPNG returns one whole PNG of exactly size bytes. A text chunk holds the padding, so the image stays valid at any size.
func paddedPNG(t *testing.T, size int) []byte {
	t.Helper()
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewGray(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	data := encoded.Bytes()
	// A chunk adds 12 bytes of length, type and checksum around its content, and the keyword with its NUL takes 2 more.
	padding := size - len(data) - 12 - 2
	if padding < 0 {
		t.Fatal("size too small for a PNG", size)
	}
	content := append([]byte("tEXtk\x00"), bytes.Repeat([]byte("x"), padding)...)
	chunk := byteorder.BigEndian.AppendUint32(nil, uint32(len(content)-4))
	chunk = append(chunk, content...)
	chunk = byteorder.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(content))
	padded := append(append(bytes.Clone(data[:len(data)-12]), chunk...), data[len(data)-12:]...)
	if len(padded) != size {
		t.Fatal("padded PNG has", len(padded), "bytes, want", size)
	}
	return padded
}

// readFiles runs readInput on files written to a temporary folder, with stdin left alone, and a text limit of textLimit bytes.
func readFiles(t *testing.T, textLimit int, contents ...[]byte) error {
	t.Helper()
	folder := t.TempDir()
	options := cli.Options{Prompt: "go", NoStdin: true}
	for index, content := range contents {
		path := filepath.Join(folder, "file"+string(rune('a'+index%26))+strings.Repeat("z", index/26))
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		options.Files = append(options.Files, path)
	}
	var settings config.Settings
	settings.Limits.InputBytes = textLimit
	_, err := readInput(context.Background(), &options, settings, output.NewPresentation("plain", os.Stderr, os.Stderr, false))
	return err
}

// TestInputBounds protects the bounds of one prompt's input: text up to limits.input_bytes, images and PDFs up to their total, and a bounded number of attachments, each refused one byte over its limit before more is read.
func TestInputBounds(t *testing.T) {
	// The prompt "go" counts against the text limit too.
	if err := readFiles(t, 102, bytes.Repeat([]byte("a"), 100)); err != nil {
		t.Fatal("text at the exact limit:", err)
	}
	if err := readFiles(t, 102, bytes.Repeat([]byte("a"), 101)); err == nil || !strings.Contains(err.Error(), "input exceeds 102 bytes") {
		t.Fatal("text one byte over:", err)
	}
	whole := paddedPNG(t, mediafile.MaxOriginalBytes)
	last := paddedPNG(t, maxMediaBytes-3*mediafile.MaxOriginalBytes)
	if err := readFiles(t, 102, whole, whole, whole, last, []byte("text")); err != nil {
		t.Fatal("media at the exact total, mixed with text:", err)
	}
	if err := readFiles(t, 102, whole, whole, whole, paddedPNG(t, len(last)+1)); err == nil || !strings.Contains(err.Error(), "images and PDFs together") {
		t.Fatal("media one byte over the total:", err)
	}
	if err := readFiles(t, 102, paddedPNG(t, mediafile.MaxOriginalBytes+1)); err == nil || !strings.Contains(err.Error(), "an image or PDF is limited") {
		t.Fatal("one image one byte over its own limit:", err)
	}
	small := make([][]byte, maxAttachments+1)
	for index := range small {
		small[index] = []byte{'a' + byte(index%26)}
	}
	if err := readFiles(t, 1000, small[:maxAttachments]...); err != nil {
		t.Fatal("attachments at the exact count:", err)
	}
	if err := readFiles(t, 1000, small...); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatal("one attachment too many:", err)
	}
}

// TestPipedMediaCountsAgainstTheTotal protects piped input: an image on stdin shares the total of the attached images.
func TestPipedMediaCountsAgainstTheTotal(t *testing.T) {
	folder := t.TempDir()
	whole := paddedPNG(t, mediafile.MaxOriginalBytes)
	options := cli.Options{Prompt: "go"}
	for index := range 3 {
		path := filepath.Join(folder, string(rune('a'+index)))
		if err := os.WriteFile(path, whole, 0o600); err != nil {
			t.Fatal(err)
		}
		options.Files = append(options.Files, path)
	}
	piped := filepath.Join(folder, "piped")
	if err := os.WriteFile(piped, paddedPNG(t, maxMediaBytes-3*mediafile.MaxOriginalBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(piped)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	saved := os.Stdin
	os.Stdin = stdin
	defer func() { os.Stdin = saved }()
	var settings config.Settings
	settings.Limits.InputBytes = 100
	if _, err := readInput(context.Background(), &options, settings, output.NewPresentation("plain", os.Stderr, os.Stderr, false)); err == nil || !strings.Contains(err.Error(), "images and PDFs together") {
		t.Fatal(err)
	}
}

// TestReadPipedTextOversizedAndBounded protects Plan 2 item 2: 5 MiB of piped text reaches the model as head, omission marker and tail within the 1 MiB budget, keeps valid UTF-8 across chunk splits, rejects binary data, and keeps memory near the budget.
func TestReadPipedTextOversizedAndBounded(t *testing.T) {
	const budget = 1 << 20
	// Build a deterministic 5 MiB stream on the fly without holding 5 MiB in memory at once.
	line := []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde\n")
	headLine := "HEAD-START-LINE\n"
	tailLine := "TAIL-END-LINE\n"
	middleLines := (5 << 20) / len(line)
	reader := io.MultiReader(
		strings.NewReader(headLine),
		&repeatReader{chunk: line, remaining: middleLines},
		strings.NewReader(tailLine),
	)
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	prefix := make([]byte, 12)
	count, err := io.ReadFull(reader, prefix)
	if err != nil {
		t.Fatal(err)
	}
	data, omitted, err := readPipedText(context.Background(), reader, prefix[:count], budget)
	if err != nil {
		t.Fatal(err)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if len(data) > budget {
		t.Fatalf("truncated output %d exceeds budget %d", len(data), budget)
	}
	if omitted <= 3<<20 {
		t.Fatalf("expected more than 3 MiB omitted, got %d", omitted)
	}
	text := string(data)
	if !strings.HasPrefix(text, headLine) || !strings.HasSuffix(text, tailLine) {
		t.Fatalf("expected head and tail preserved: prefix=%q suffix=%q", text[:min(40, len(text))], text[max(0, len(text)-40):])
	}
	marker := "\n[" + textutil.Size(omitted) + " omitted]\n"
	if !strings.Contains(text, marker) {
		t.Fatalf("expected omission marker %q in output", marker)
	}
	if !utf8.ValidString(text) {
		t.Fatal("truncated output is not valid UTF-8")
	}
	// Total allocations during streaming should stay well below the 5 MiB stream size.
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4<<20 {
		t.Fatalf("streaming 5 MiB allocated %d bytes, expected near %d budget", allocated, budget)
	}

	// Multi-byte UTF-8 runes split across tiny reads must pass validation, while invalid UTF-8 or NUL bytes must fail.
	multi := strings.Repeat("héllo🚀\n", 40)
	got, omittedSmall, err := readPipedText(context.Background(), &chunkedReader{data: []byte(multi[5:]), step: 2}, []byte(multi[:5]), 120)
	if err != nil || omittedSmall <= 0 || len(got) > 120 || !utf8.Valid(got) {
		t.Fatalf("multi-byte split failed: len=%d omitted=%d valid=%v err=%v", len(got), omittedSmall, utf8.Valid(got), err)
	}
	if _, _, err := readPipedText(context.Background(), strings.NewReader("abc\x00def"), []byte("ok"), 100); !errors.Is(err, errBinaryInput) {
		t.Fatalf("expected errBinaryInput for NUL byte, got %v", err)
	}
	if _, _, err := readPipedText(context.Background(), strings.NewReader("bad\xffutf8"), []byte("ok"), 100); !errors.Is(err, errBinaryInput) {
		t.Fatalf("expected errBinaryInput for invalid UTF-8, got %v", err)
	}
	// A tiny remaining budget where even the omission marker cannot fit must fail cleanly instead of looping.
	if _, _, err := readPipedText(context.Background(), strings.NewReader(strings.Repeat("z", 8)), []byte(strings.Repeat("z", 12)), 19); err == nil || !strings.Contains(err.Error(), "input exceeds") {
		t.Fatalf("expected input exceeds for tiny budget, got %v", err)
	}
}

// TestReadInputJoinedPictures protects the note about a JPEG with a second picture after it: phones store files like this, but a user who joined two pictures must learn that only the first one is sent.
func TestReadInputJoinedPictures(t *testing.T) {
	var picture bytes.Buffer
	if err := jpeg.Encode(&picture, image.NewGray(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(path, bytes.Repeat(picture.Bytes(), 2), 0o600); err != nil {
		t.Fatal(err)
	}
	stderrFile, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stderrFile.Close() }()
	options := cli.Options{Prompt: "look", Files: []string{path}, NoStdin: true}
	attachments, err := readInput(context.Background(), &options, config.Defaults(), output.NewPresentation("plain", os.Stdout, stderrFile, false))
	if err != nil || len(attachments) != 1 || attachments[0].Media.Bytes != picture.Len() {
		t.Fatalf("%+v %v", attachments, err)
	}
	if text, err := os.ReadFile(stderrFile.Name()); err != nil || !strings.Contains(string(text), "only the first picture is sent") {
		t.Fatalf("%q %v", text, err)
	}
}

// TestReadInputSlowPipeAndCancel protects Plan 2 item 1: piped stdin waits for the pipe to close without a fixed timeout, names --no-stdin in the waiting notice, and stops promptly when its context is cancelled.
func TestReadInputSlowPipeAndCancel(t *testing.T) {
	pipeReader, pipeWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pipeReader.Close() }()
	stderrFile, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stderrFile.Close() }()

	saved := os.Stdin
	os.Stdin = pipeReader
	defer func() { os.Stdin = saved }()

	go func() {
		time.Sleep(1150 * time.Millisecond)
		_, _ = pipeWriter.WriteString("slow-output\n")
		_ = pipeWriter.Close()
	}()
	options := cli.Options{Prompt: "explain"}
	settings := config.Defaults()
	attachments, err := readInput(context.Background(), &options, settings, output.NewPresentation("plain", os.Stdout, stderrFile, false))
	if err != nil {
		t.Fatal(err)
	}
	if len(attachments) != 1 || attachments[0].Text != "slow-output\n" {
		t.Fatalf("unexpected attachments: %+v", attachments)
	}
	stderrBytes, err := os.ReadFile(stderrFile.Name())
	if err != nil {
		t.Fatal(err)
	}
	if text := string(stderrBytes); !strings.Contains(text, "reading stdin...") || !strings.Contains(text, "--no-stdin") {
		t.Fatalf("expected reading stdin notice naming --no-stdin, got %q", text)
	}

	// Cancellation must abort an open pipe immediately.
	openReader, openWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = openReader.Close(); _ = openWriter.Close() }()
	os.Stdin = openReader
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	if _, err := readInput(ctx, &options, settings, output.NewPresentation("plain", os.Stdout, stderrFile, false)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

// repeatReader emits chunk remaining times without allocating the whole stream in memory.
type repeatReader struct {
	chunk     []byte
	offset    int
	remaining int
}

// Read copies bytes from the current repetition of chunk until remaining reaches zero.
func (reader *repeatReader) Read(target []byte) (int, error) {
	if reader.remaining <= 0 {
		return 0, io.EOF
	}
	written := 0
	for written < len(target) && reader.remaining > 0 {
		copied := copy(target[written:], reader.chunk[reader.offset:])
		written += copied
		reader.offset += copied
		if reader.offset == len(reader.chunk) {
			reader.offset = 0
			reader.remaining--
		}
	}
	return written, nil
}

// chunkedReader delivers at most step bytes per Read call so multi-byte UTF-8 sequences are split across reads.
type chunkedReader struct {
	data []byte
	step int
}

// Read returns up to step bytes from data.
func (reader *chunkedReader) Read(target []byte) (int, error) {
	if len(reader.data) == 0 {
		return 0, io.EOF
	}
	count := min(reader.step, len(target), len(reader.data))
	copy(target, reader.data[:count])
	reader.data = reader.data[count:]
	return count, nil
}
