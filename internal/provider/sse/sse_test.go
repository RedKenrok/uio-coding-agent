package sse

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// chunkReader returns at most size bytes per Read, so a test can place a chunk boundary at every possible position of a stream.
type chunkReader struct {
	source io.Reader
	size   int
}

// Read passes through at most one chunk of the underlying data.
func (reader chunkReader) Read(buffer []byte) (int, error) {
	return reader.source.Read(buffer[:min(len(buffer), reader.size)])
}

// TestEveryBoundary protects that events are the same wherever the transport splits the stream, including inside multi-byte characters and line endings.
func TestEveryBoundary(t *testing.T) {
	fixture := []byte("event: hello\r\ndata: {\"text\":\"α<>&\"}\r\n\r\n: keepalive\ndata: one\ndata: two\n\n")
	for chunkSize := 1; chunkSize <= len(fixture); chunkSize++ {
		var got []string
		err := Read(chunkReader{bytes.NewReader(fixture), chunkSize}, 1024, func(event []byte) error { got = append(got, string(event)); return nil })
		if err != nil || len(got) != 2 || got[0] != `{"text":"α<>&"}` || got[1] != "one\ntwo" {
			t.Fatalf("chunk %d: %q %v", chunkSize, got, err)
		}
	}
}

// TestBounds protects the size limit: a stream larger than the limit is refused instead of buffered.
func TestBounds(t *testing.T) {
	if err := Read(strings.NewReader("data: "+strings.Repeat("x", 10000)), 100, func([]byte) error { return nil }); err == nil {
		t.Fatal("accepted oversized stream")
	}
}

// TestLineLongerThanTheBuffer protects a Responses completed event, which holds the whole output in one line: a line of several megabytes within the response limit is one event.
func TestLineLongerThanTheBuffer(t *testing.T) {
	text := strings.Repeat("x", 3<<20)
	var got []string
	err := Read(strings.NewReader("data: "+text+"\n\ndata: next\n\n"), 8<<20, func(event []byte) error { got = append(got, string(event)); return nil })
	if err != nil || len(got) != 2 || got[0] != text || got[1] != "next" {
		t.Fatal(len(got), err)
	}
}

// FuzzRead checks that the parser never panics or hangs on arbitrary bytes, including invalid input.
func FuzzRead(f *testing.F) {
	f.Add([]byte("data: {}\n\n"))
	f.Add([]byte("\x00\r\ndata:\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = Read(bytes.NewReader(data), 4096, func([]byte) error { return nil })
	})
}
