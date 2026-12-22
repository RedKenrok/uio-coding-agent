package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/models/listing"
)

// TestProviderOverlayCanonicalDigestAndPresence protects the record digest, which hashes the supplied fields in their original spelling, and the distinction between a field the provider supplied as empty or zero and a field it left out.
func TestProviderOverlayCanonicalDigestAndPresence(t *testing.T) {
	base := baseGeneration(embeddedRecords())
	generation := listing.Generation{Version: 1, Source: ProviderSource("openrouter", config.Defaults().Providers["openrouter"]), Observed: time.Now(), Models: []listing.Model{{ID: "synthetic", Fields: map[string]json.RawMessage{
		"context_window": json.RawMessage(`1000`), "input_price": json.RawMessage(`0`), "output_price": json.RawMessage(`1.2500`), "tool_support": json.RawMessage(`"unsupported"`), "efforts": json.RawMessage(`[]`), "effort_map": json.RawMessage(`{}`),
	}}}}
	if err := generation.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := overlayProviderData(&base, generation); err != nil {
		t.Fatal(err)
	}
	record := base.Models["openrouter/synthetic"]
	if record.Context != 1000 || record.Output != 1000 || record.InputPrice == nil || *record.InputPrice != 0 || record.CachePrice != nil || record.Efforts == nil || record.EffortMap == nil {
		t.Fatal(record)
	}
	// Evidence hashes the supplied envelope before inferred output clamping and retains numeric spelling.
	canonical := `{"cache_breakpoints":false,"cache_lifetime_seconds":null,"cache_min_tokens":null,"cache_read_price":null,"cache_write_1h_price":null,"cache_write_price":null,"compaction":"","context_window":1000,"edit_format":"","effort_map":{},"efforts":[],"image_input":"","image_resize":"","input_price":0,"long_context_cap":false,"long_context_input_factor":null,"long_context_output_factor":null,"long_context_threshold":0,"max_output_tokens":4096,"output_price":1.2500,"pdf_input":"","structured_output":"","thinking":"","tokenizer":"","tool_choice":"","tool_support":"unsupported"}`
	digest := sha256.Sum256([]byte(canonical))
	evidence := base.Evidence["openrouter/synthetic"]
	if evidence.Digest != hex.EncodeToString(digest[:]) || evidence.Fields["max_output_tokens"] != "fallback" || evidence.Fields["input_price"] != "provider" {
		t.Fatal(evidence)
	}
}

// TestProviderOverlayDoesNotMutateInheritedRecords protects the embedded records from edits made through a downloaded overlay, since sibling records share the same seed.
func TestProviderOverlayDoesNotMutateInheritedRecords(t *testing.T) {
	base := baseGeneration(embeddedRecords())
	inherited := base.Models["openai/gpt-6-sol"]
	original, err := json.Marshal(inherited)
	if err != nil {
		t.Fatal(err)
	}
	generation := listing.Generation{Version: 1, Source: ProviderSource("openai", config.Defaults().Providers["openai"]), Observed: time.Now(), Models: []listing.Model{{ID: "gpt-6-sol", Fields: map[string]json.RawMessage{
		"input_price": json.RawMessage(`0`), "efforts": json.RawMessage(`["low"]`),
	}}}}
	if err := overlayProviderData(&base, generation); err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(inherited)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) || *base.Models["openrouter/openai/gpt-6-sol"].InputPrice != 2 {
		t.Fatal("metadata changed a shared inherited record")
	}
	if *base.Models["openai/gpt-6-sol"].InputPrice != 0 || len(base.Models["openai/gpt-6-sol"].Efforts) != 1 {
		t.Fatal("override lost")
	}
}

// TestProviderOverlayValidatesUnselectedRecords protects the rule that one invalid record refuses a whole listing, even when no run selects that record.
func TestProviderOverlayValidatesUnselectedRecords(t *testing.T) {
	base := baseGeneration(embeddedRecords())
	generation := listing.Generation{Version: 1, Source: ProviderSource("openai", config.Defaults().Providers["openai"]), Observed: time.Now(), Models: []listing.Model{
		{ID: "valid", Fields: map[string]json.RawMessage{"context_window": json.RawMessage(`8000`)}},
		{ID: "invalid", Fields: map[string]json.RawMessage{"context_window": json.RawMessage(`2147483649`), "max_output_tokens": json.RawMessage(`2147483648`)}},
	}}
	if err := overlayProviderData(&base, generation); err == nil {
		t.Fatal("unselected invalid capability accepted")
	}
}

// BenchmarkProviderDataResolution measures the allocations of resolving a catalog that has a downloaded listing of zero, a hundred and ten thousand models.
func BenchmarkProviderDataResolution(b *testing.B) {
	for _, modelCount := range []int{0, 100, 10000} {
		b.Run(fmt.Sprint(modelCount), func(b *testing.B) {
			generation := listing.Generation{Version: 1, Source: ProviderSource("openrouter", config.Defaults().Providers["openrouter"]), Observed: time.Now(), Models: []listing.Model{}}
			for i := 0; i < modelCount; i++ {
				generation.Models = append(generation.Models, listing.Model{ID: fmt.Sprintf("synthetic-%05d", i), Fields: map[string]json.RawMessage{"context_window": json.RawMessage(`32768`), "max_output_tokens": json.RawMessage(`4096`), "input_price": json.RawMessage(`0`), "output_price": json.RawMessage(`0`)}})
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				base := baseGeneration(embeddedRecords())
				if modelCount > 0 {
					if err := overlayProviderData(&base, generation); err != nil {
						b.Fatal(err)
					}
				}
				settings := embeddedCatalog(b)
				if err := settings.apply(base); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
