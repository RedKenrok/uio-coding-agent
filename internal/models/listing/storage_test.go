package listing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cacheSource is the source every cache test publishes under.
var cacheSource = Source{Provider: "test", URL: "https://example.invalid/v1", Protocol: "openai-chat", Profile: "custom"}

// cacheGeneration covers identities with separators, a list-only entry and the longest identity a listing may hold.
func cacheGeneration() Generation {
	generation := Generation{Version: 1, Source: cacheSource, Observed: time.Now().UTC().Truncate(time.Second), Models: []Model{}}
	for _, id := range []string{"alpha", "beta/with-slash", "gamma:tag", "list-only", strings.Repeat("x", MaxIDBytes)} {
		model := Model{ID: id}
		if id != "list-only" {
			model.Fields = map[string]json.RawMessage{"context_window": json.RawMessage(`8192`), "max_output_tokens": json.RawMessage(`1024`), "input_price": json.RawMessage(`1.5000`)}
		}
		generation.Models = append(generation.Models, model)
	}
	return generation
}

// writeCache publishes generation in a new private folder and returns the folder and the file.
func writeCache(t *testing.T, generation Generation) (string, string) {
	t.Helper()
	folder := filepath.Join(t.TempDir(), "private")
	if err := Write(context.Background(), folder, generation, "test-key"); err != nil {
		t.Fatal(err)
	}
	return folder, Path(folder, generation.Source)
}

// rewrite replaces a published cache file with changed bytes, keeping it private.
func rewrite(t *testing.T, path string, change func([]byte) []byte) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, change(bytes.Clone(raw)), 0600); err != nil {
		t.Fatal(err)
	}
}

// A written cache must read back as the same generation with working lookups, or every prompt after a refresh would resolve models differently from what was downloaded.
func TestCacheRoundTripsGeneration(t *testing.T) {
	generation := cacheGeneration()
	folder, _ := writeCache(t, generation)
	catalog, err := Read(folder, cacheSource)
	if err != nil || catalog == nil {
		t.Fatal(catalog, err)
	}
	expected, _ := json.Marshal(generation)
	if actual, _ := json.Marshal(catalog.Generation); !bytes.Equal(actual, expected) {
		t.Fatal(string(actual))
	}
	if catalog.Key != "test-key" || catalog.SuppliesEfforts() || !catalog.Observed.Equal(generation.Observed) {
		t.Fatal(catalog.Key, catalog.SuppliesEfforts(), catalog.Observed)
	}
	for _, model := range generation.Models {
		found, ok := catalog.Lookup(model.ID)
		raw, _ := json.Marshal(found)
		want, _ := json.Marshal(model)
		if !ok || !bytes.Equal(raw, want) {
			t.Fatal(model.ID, ok, string(raw))
		}
	}
	for _, id := range []string{"missing", "", "alpha ", strings.Repeat("x", MaxIDBytes+1)} {
		if _, ok := catalog.Lookup(id); ok {
			t.Fatal(id)
		}
	}
	if missing, err := Read(t.TempDir(), cacheSource); missing != nil || err != nil {
		t.Fatal("a folder without a cache returned one", missing, err)
	}
	empty := Generation{Version: 1, Source: cacheSource, Observed: time.Now().UTC(), Models: []Model{}}
	folder, _ = writeCache(t, empty)
	if read, err := Read(folder, cacheSource); err != nil || len(read.Models) != 0 {
		t.Fatal(read, err)
	}
	efforts := cacheGeneration()
	efforts.Models[0].Fields["efforts"] = json.RawMessage(`["low"]`)
	efforts.Models[1].Fields["efforts"] = json.RawMessage(`[]`)
	folder, _ = writeCache(t, efforts)
	if catalog, err := Read(folder, cacheSource); err != nil || !catalog.SuppliesEfforts() {
		t.Fatal("effort lists were not reported", err)
	}
}

// A refresh validates before it writes, so a bad download can never replace a good cache.
func TestCacheRefusesInvalidPublication(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "private")
	for name, change := range map[string]func(*Generation){
		"duplicate identity": func(generation *Generation) { generation.Models[1].ID = generation.Models[0].ID },
		"long identity":      func(generation *Generation) { generation.Models[0].ID = strings.Repeat("y", MaxIDBytes+1) },
		"space in identity":  func(generation *Generation) { generation.Models[0].ID = "a b" },
		"invalid field":      func(generation *Generation) { generation.Models[0].Fields["context_window"] = json.RawMessage(`-1`) },
	} {
		generation := cacheGeneration()
		change(&generation)
		if err := Write(context.Background(), folder, generation, ""); err == nil {
			t.Fatal("published", name)
		}
	}
	if _, err := os.Stat(Path(folder, cacheSource)); !os.IsNotExist(err) {
		t.Fatal("refused generation left a cache", err)
	}
}

// Two refreshes can race; the one that observed the provider later must win whatever order they finish in.
func TestCacheRefusesOlderObservation(t *testing.T) {
	generation := cacheGeneration()
	folder, _ := writeCache(t, generation)
	older := cacheGeneration()
	older.Observed = generation.Observed.Add(-time.Hour)
	if err := Write(context.Background(), folder, older, "test-key"); err == nil {
		t.Fatal("an older observation replaced a newer one")
	}
}

// A cache file is read with the same strictness as a downloaded generation is validated, so any damage or hand edit makes the whole cache unavailable. A refresh replaces it, because the file only holds data the refresh downloads again.
func TestCacheRefusesDamagedFile(t *testing.T) {
	replace := func(old, next string) func([]byte) []byte {
		return func(raw []byte) []byte { return bytes.Replace(raw, []byte(old), []byte(next), 1) }
	}
	for name, change := range map[string]func([]byte) []byte{
		"truncated":           func(raw []byte) []byte { return raw[:len(raw)-1] },
		"empty":               func([]byte) []byte { return nil },
		"trailing data":       func(raw []byte) []byte { return append(raw, []byte(" {}")...) },
		"not an object":       func([]byte) []byte { return []byte(`[]`) },
		"unknown field":       replace(`{"schema_version"`, `{"extra":1,"schema_version"`),
		"duplicate key":       replace(`{"schema_version":1`, `{"schema_version":1,"schema_version":1`),
		"schema version":      replace(`"schema_version":1`, `"schema_version":2`),
		"source":              replace("example.invalid", "example.invalie"),
		"duplicate identity":  replace(`"id":"beta/with-slash"`, `"id":"alpha"`),
		"blank in identity":   replace(`"id":"alpha"`, `"id":"al pha"`),
		"invalid limit":       replace(`"context_window":8192`, `"context_window":0`),
		"unsupported field":   replace(`"context_window":8192`, `"color":"red"`),
		"output over context": replace(`"max_output_tokens":1024`, `"max_output_tokens":9000`),
		"nested too deep":     replace(`"context_window":8192`, `"efforts":`+strings.Repeat("[", 30)+strings.Repeat("]", 30)),
		"over size":           func(raw []byte) []byte { return append(raw, bytes.Repeat([]byte(" "), MaxBytes)...) },
	} {
		t.Run(name, func(t *testing.T) {
			folder, path := writeCache(t, cacheGeneration())
			rewrite(t, path, change)
			if catalog, err := Read(folder, cacheSource); err == nil || catalog != nil {
				t.Fatal("read damaged cache", catalog)
			}
			if err := Write(context.Background(), folder, cacheGeneration(), ""); err != nil {
				t.Fatal("refresh did not replace a damaged cache:", err)
			}
			if catalog, err := Read(folder, cacheSource); err != nil || catalog == nil {
				t.Fatal("replaced cache is unreadable", err)
			}
		})
	}
	folder, path := writeCache(t, cacheGeneration())
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(folder, cacheSource); err == nil {
		t.Fatal("read a cache other users can read")
	}
}

// BenchmarkRead measures what a prompt pays per provider cache: reading, decoding and validating the whole file and indexing it by identity, then resolving one record.
func BenchmarkRead(b *testing.B) {
	for _, modelCount := range []int{100, MaxModels} {
		generation := Generation{Version: 1, Source: cacheSource, Observed: time.Now().UTC(), Models: []Model{}}
		for i := 0; i < modelCount; i++ {
			id := fmt.Sprintf("synthetic/model-%05d", i)
			id += strings.Repeat("x", MaxIDBytes-len(id))
			generation.Models = append(generation.Models, Model{ID: id, Fields: map[string]json.RawMessage{"context_window": json.RawMessage(`32768`), "max_output_tokens": json.RawMessage(`4096`), "input_price": json.RawMessage(`0`), "output_price": json.RawMessage(`0`)}})
		}
		folder := filepath.Join(b.TempDir(), "private")
		if err := Write(context.Background(), folder, generation, "bench"); err != nil {
			b.Fatal(err)
		}
		target := generation.Models[modelCount/2].ID
		b.Run(fmt.Sprintf("read-and-lookup/%d", modelCount), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				catalog, err := Read(folder, cacheSource)
				if err != nil {
					b.Fatal(err)
				}
				if _, ok := catalog.Lookup(target); !ok {
					b.Fatal("record missing")
				}
			}
		})
	}
}

// TestSharedFolderErrorNamesTheFix protects the refusal of a cache folder other users can write to: the message names the folder and the chmod that fixes it, because uio only meets such a folder when the user created it by hand.
func TestSharedFolderErrorNamesTheFix(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "shared folder")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	// Mkdir applies the umask, so the wider mode is set afterwards.
	if err := os.Chmod(folder, 0755); err != nil {
		t.Fatal(err)
	}
	err := Write(context.Background(), folder, cacheGeneration(), "test-key")
	if err == nil || !strings.Contains(err.Error(), folder) || !strings.Contains(err.Error(), "chmod 700 '"+folder+"'") {
		t.Fatal(err)
	}
}
