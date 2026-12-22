package core

import (
	"strings"
	"testing"
)

// TestImageTokens protects the estimate against the examples of the Anthropic vision guide, which the estimate follows because it costs the most.
func TestImageTokens(t *testing.T) {
	for _, testCase := range []struct {
		width, height int
		tokens        int64
	}{{200, 200, 64}, {1000, 1000, 1296}, {1920, 1080, 2691}, {3840, 2160, 4784}, {0, 10, 0}} {
		if got := ImageTokens(testCase.width, testCase.height); got != testCase.tokens {
			t.Errorf("%dx%d: %d want %d", testCase.width, testCase.height, got, testCase.tokens)
		}
	}
}

// TestContextEstimateCountsMediaReferences protects the estimate of a segment that refers to a file: its recorded tokens count, or an estimate from its size, not the reference's bytes, and a reference inside text does not count.
func TestContextEstimateCountsMediaReferences(t *testing.T) {
	image := Media{Hash: strings.Repeat("a", 64), MediaType: "image/png", Width: 1000, Height: 1000}
	document := Media{Hash: strings.Repeat("b", 64), MediaType: PDF, Pages: 3}
	recorded := Media{Hash: strings.Repeat("c", 64), MediaType: "image/png", Width: 1000, Height: 1000, Tokens: 1229}
	segment := Segment{JSON: []byte(`[{"type":"input_image","image_url":"` + image.Reference() + `"},{"type":"input_file","file_data":"` + document.Reference() + `"},{"type":"input_image","image_url":"` + recorded.Reference() + `"}]`)}
	if got := ContextEstimate(ContextBase{}, []Segment{segment}, O200kTokens); got != O200kTokens.Tokens(int64(len(segment.JSON)))+1296+3*documentPageTokens+1229 {
		t.Fatal(got)
	}
	quoted := Segment{JSON: []byte(`["see \"` + image.Reference() + `\""]`)}
	if got := ContextEstimate(ContextBase{}, []Segment{quoted}, O200kTokens); got != O200kTokens.Tokens(int64(len(quoted.JSON))) {
		t.Fatal(got)
	}
	if hash, ok := ReferencedHash(document.Reference()); !ok || hash != document.Hash {
		t.Fatal(hash, ok)
	}
	if document.Describe() != "3 pages, 0 bytes" || document.Kind() != "pdf" || image.Kind() != "image" {
		t.Fatal(document.Describe())
	}
}
