package openaichat

import (
	"runtime"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
)

// longStream returns a Chat stream of the given number of events, each with a word of text, of OpenRouter reasoning and of a streamed string replay field, about one token each.
func longStream(deltas int) string {
	var stream strings.Builder
	event := "data: {\"id\":\"long\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"word \",\"reasoning\":\"word \",\"reasoning_details\":[{\"type\":\"reasoning.text\",\"text\":\"word \",\"index\":0}]},\"finish_reason\":null}]}\n\n"
	for range deltas {
		stream.WriteString(event)
	}
	stream.WriteString("data: {\"id\":\"long\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	return stream.String()
}

// allocated returns the bytes that parsing the stream allocates.
func allocated(t testing.TB, stream string) uint64 {
	provider := Provider{Options: transport.Options{ResponseBytes: 1 << 30}, ReplayFields: []string{"reasoning", "reasoning_details"}}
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

// BenchmarkLongStream measures a 30,000-token answer, as text, reasoning and reasoning details.
func BenchmarkLongStream(b *testing.B) {
	stream := longStream(10000)
	provider := Provider{Options: transport.Options{ResponseBytes: 1 << 30}, ReplayFields: []string{"reasoning", "reasoning_details"}}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := provider.Stream(strings.NewReader(stream), func(string) {}); err != nil {
			b.Fatal(err)
		}
	}
}
