package models

import (
	"bytes"
	_ "embed"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/pelletier/go-toml/v2"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// The scripted network-free model stays in release binaries because the smoke test, the upgrade fixture generator, the benchmark and the Homebrew formula test run the shipped executable without credentials. It is an ordinary provider that speaks openai-chat, so runs with it store and replay requests exactly as a real chat endpoint would.
const (
	FakeModel    = "fake/echo"
	FakeProvider = "fake"
	fakeProtocol = core.ProtocolChat
)

// fakeCapability has no real window or output limit, so configured limits alone bound a run. It accepts every effort level because the scripted turns ignore effort. Its cache minimum and lifetime are fixed so that scripted cache counters can exercise every cache miss reason.
var fakeCapability = config.Capability{ImageInput: "supported", Tokenizer: "o200k", Context: 1 << 40, Output: math.MaxInt32, Efforts: config.EffortLevels, CacheMinTokens: count(1024), CacheLifetime: count(300)}

// embeddedRecords returns a fresh copy of every embedded record by model name.
func embeddedRecords() map[string]config.Capability {
	records := map[string]config.Capability{}
	for name, record := range embeddedModels() {
		records[name] = cloneRecord(record)
	}
	return records
}

// price makes an optional record field from a literal, where a missing value stays unknown rather than zero.
func price(value float64) *float64 { return &value }

// count is price for whole numbers such as token counts and seconds.
func count(value int64) *int64 { return &value }

// recordsFile holds the capability records uio ships with, in the shape of the [models] table of a settings file, so a record reads the same in both places.
//
//go:embed records.toml
var recordsFile []byte

// embeddedModels decodes recordsFile once. The file is part of the binary and TestEmbeddedRecordsDecode reads it on every test run, so a decoding error is a broken build, not a condition a user can meet.
var embeddedModels = sync.OnceValue(func() map[string]config.Capability {
	var file struct {
		Models map[string]config.Capability `toml:"models"`
	}
	if err := toml.NewDecoder(bytes.NewReader(recordsFile)).DisallowUnknownFields().Decode(&file); err != nil {
		panic("embedded model records: " + err.Error())
	}
	return file.Models
})

// cloneRecord copies everything a record refers to, so changing one record's price or effort list can never change another record or the embedded table.
func cloneRecord(record config.Capability) config.Capability {
	record.Efforts = slices.Clone(record.Efforts)
	record.EffortMap = maps.Clone(record.EffortMap)
	for _, priceField := range []**float64{&record.InputPrice, &record.OutputPrice, &record.CachePrice, &record.CacheWritePrice, &record.CacheWrite1hPrice} {
		if *priceField != nil {
			*priceField = price(**priceField)
		}
	}
	for _, countField := range []**int64{&record.CacheMinTokens, &record.CacheLifetime} {
		if *countField != nil {
			*countField = count(**countField)
		}
	}
	return record
}

// DeclaresTools reports whether requests to a model carry the tool definitions. Only a profile known to lack tool support leaves them out; an unknown profile still declares them, because the endpoint has not been shown to reject them.
func DeclaresTools(record config.Capability) bool { return record.ToolSupport != "unsupported" }

// validateRecords checks model records in the context of settings, whose providers decide which models can exist and which effort fields their requests can carry.
func validateRecords(settings config.Settings, records map[string]config.Capability) error {
	for name, capability := range records {
		// The scripted model has no provider record; only its window can be configured.
		if name == FakeModel {
			if capability.Context <= 0 || capability.Context > config.MaxLimit {
				return fmt.Errorf("model %s: context_window must be positive", name)
			}
			continue
		}
		provider, model, ok := strings.Cut(name, "/")
		if !ok || model == "" || settings.Providers[provider].Protocol == "" {
			return fmt.Errorf("invalid capability model %q: use a configured provider/model", name)
		}
		if err := checkRecordChoices(name, capability); err != nil {
			return err
		}
		if capability.Compaction == "native" && settings.Providers[provider].Protocol != core.ProtocolResponses && settings.Providers[provider].Protocol != core.ProtocolAnthropic {
			return fmt.Errorf("model %s: native compaction requires the openai-responses or anthropic protocol", name)
		}
		if capability.Context <= 0 || capability.Output <= 0 || int64(capability.Output) > capability.Context || capability.Output > config.MaxLimit || capability.LongContextThreshold < 0 || capability.LongContextThreshold > config.MaxLimit {
			return fmt.Errorf("model %s: invalid context or output limits", name)
		}
		if len(capability.Efforts) > 0 && settings.Providers[provider].Protocol == core.ProtocolChat && settings.Providers[provider].Chat.EffortField() == "disabled" {
			return fmt.Errorf("model %s: explicit efforts require an enabled chat effort_parameter", name)
		}
		if err := checkRecordEfforts(name, capability); err != nil {
			return err
		}
		for _, recordPrice := range []*float64{capability.InputPrice, capability.OutputPrice, capability.CachePrice, capability.CacheWritePrice, capability.CacheWrite1hPrice} {
			if recordPrice != nil && (*recordPrice < 0 || math.IsNaN(*recordPrice) || math.IsInf(*recordPrice, 0)) {
				return fmt.Errorf("model %s: prices must be finite and nonnegative", name)
			}
		}
		if capability.CacheMinTokens != nil && *capability.CacheMinTokens <= 0 || capability.CacheLifetime != nil && *capability.CacheLifetime <= 0 {
			return fmt.Errorf("model %s: cache_min_tokens and cache_lifetime_seconds must be positive", name)
		}
		if err := checkRecordModes(name, capability); err != nil {
			return err
		}
	}
	return nil
}

// checkRecordChoices rejects a capability field whose value is not one of the values uio knows for it.
func checkRecordChoices(name string, capability config.Capability) error {
	for _, field := range []struct {
		value, allowed string
		choices        []string
	}{
		{capability.ToolSupport, "tool_support must be unknown, supported or unsupported", config.ToolSupports},
		{capability.ImageInput, "image_input must be unknown, supported or unsupported", config.ImageInputs},
		{capability.PDFInput, "pdf_input must be unknown, supported or unsupported", config.PDFInputs},
		{capability.ImageResize, "image_resize must be claude-high, claude-standard, openai-high or openai-patches", config.ImageResizes},
		{capability.Tokenizer, "tokenizer must be o200k, claude or generic", config.Tokenizers},
		{capability.EditFormat, "edit_format must be apply_patch or search_replace", config.EditFormats},
		{capability.StructuredOutput, "structured_output must be native or prompt", config.StructuredOutputs},
		{capability.Compaction, "compaction must be native or empty", config.Compactions},
	} {
		if !slices.Contains(field.choices, field.value) {
			return fmt.Errorf("model %s: %s", name, field.allowed)
		}
	}
	return nil
}

// checkRecordEfforts rejects unknown or repeated efforts, and an effort_map entry for an effort the record does not list.
func checkRecordEfforts(name string, capability config.Capability) error {
	seen := map[string]bool{}
	for _, effort := range capability.Efforts {
		if !slices.Contains(config.EffortLevels, effort) || seen[effort] {
			return fmt.Errorf("model %s: invalid or duplicate effort %q", name, effort)
		}
		seen[effort] = true
	}
	for effort, value := range capability.EffortMap {
		if !seen[effort] || value == "" {
			return fmt.Errorf("model %s: effort_map must map a supported effort to a nonempty value", name)
		}
	}
	return nil
}

// checkRecordModes rejects thinking modes and tool choices no adapter implements. Records are checked when loaded and again when resolved, so a record that reaches resolution by any path is checked before a request depends on it.
func checkRecordModes(model string, capability config.Capability) error {
	if !slices.Contains(config.ThinkingModes, capability.Thinking) {
		return fmt.Errorf("unsupported thinking mode in capability record for %s; use empty, adaptive or disabled", model)
	}
	if !slices.Contains(config.ToolChoices, capability.ToolChoice) {
		return fmt.Errorf("unsupported tool choice in capability record for %s; use empty or auto", model)
	}
	return nil
}
