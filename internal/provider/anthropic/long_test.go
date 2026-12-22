package anthropic

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
)

// longStream returns a Messages stream with a thinking block and a text block of the given number of deltas each, about one token per delta.
func longStream(deltas int) string {
	var stream strings.Builder
	stream.WriteString("data: {\"type\":\"message_start\",\"message\":{\"id\":\"long\",\"usage\":{\"input_tokens\":10}}}\n\n")
	for index, kind := range []string{"thinking", "text"} {
		fmt.Fprintf(&stream, "data: {\"type\":\"content_block_start\",\"index\":%d,\"content_block\":{\"type\":%q,%q:\"\"}}\n\n", index, kind, kind)
		for range deltas {
			fmt.Fprintf(&stream, "data: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":{\"type\":\"%s_delta\",%q:\"word \"}}\n\n", index, kind, kind)
		}
		if kind == "thinking" {
			stream.WriteString("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"signed\"}}\n\n")
		}
		fmt.Fprintf(&stream, "data: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", index)
	}
	stream.WriteString("data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":10}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
	return stream.String()
}

// allocated returns the bytes that parsing the stream allocates.
func allocated(t testing.TB, stream string) uint64 {
	provider := Provider{Options: transport.Options{ResponseBytes: 1 << 30}}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	turn, err := provider.Stream(strings.NewReader(stream), func(string) {})
	runtime.ReadMemStats(&after)
	if err != nil || !strings.HasPrefix(turn.Text, "word word") {
		t.Fatal(err, turn.Text)
	}
	return after.TotalAlloc - before.TotalAlloc
}

// TestLongStreamGrowsLinearly protects long answers from parsing work that grows with the square of their length: ten times the deltas may cost at most about ten times the memory.
func TestLongStreamGrowsLinearly(t *testing.T) {
	short, long := allocated(t, longStream(3000)), allocated(t, longStream(30000))
	if long > 15*short {
		t.Fatalf("3,000 deltas allocated %d bytes and 30,000 deltas %d", short, long)
	}
}

// BenchmarkLongStream measures a 30,000-token answer, as thinking and text.
func BenchmarkLongStream(b *testing.B) {
	stream := longStream(15000)
	provider := Provider{Options: transport.Options{ResponseBytes: 1 << 30}}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := provider.Stream(strings.NewReader(stream), func(string) {}); err != nil {
			b.Fatal(err)
		}
	}
}
