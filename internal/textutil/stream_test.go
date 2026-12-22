package textutil

import (
	"testing"
)

// TestStreamingEscapeAndUTF8 feeds one input in every chunk size, because deltas arrive split at arbitrary bytes. An escape sequence or a multi-byte character cut by a chunk boundary must still be removed or decoded whole.
func TestStreamingEscapeAndUTF8(t *testing.T) {
	source := "a\x1b]0;evil title\x1b\\b\x1b[31mc\x1b[0mδ"
	for chunk := 1; chunk <= len(source); chunk++ {
		filter := Filter{}
		filtered := ""
		for start := 0; start < len(source); start += chunk {
			filtered += filter.Text(source[start:min(start+chunk, len(source))])
		}
		if filtered != "abcδ" {
			t.Fatal(chunk, filtered)
		}
	}
}
