package main

import "testing"

// TestSemanticHashesKeepGenerationControlsAndSeparateCacheIdentity protects the two hashes of a request: the semantic hash ignores the per-conversation cache key but still changes when a generation control such as the output limit changes, and the cache key hash identifies the cache key alone.
func TestSemanticHashesKeepGenerationControlsAndSeparateCacheIdentity(t *testing.T) {
	firstHash, keyA, err := requestHashes([]byte(`{"model":"fixture","prompt_cache_key":"conversation-a","input":[{"role":"user","content":"hello"}],"max_output_tokens":20}`))
	if err != nil {
		t.Fatal(err)
	}
	secondHash, keyB, err := requestHashes([]byte(`{"model":"fixture","prompt_cache_key":"conversation-b","input":[{"role":"user","content":"hello"}],"max_output_tokens":20}`))
	if err != nil || firstHash != secondHash || keyA == keyB || keyA == "" {
		t.Fatal(firstHash, secondHash, keyA, keyB, err)
	}
	changed, _, err := requestHashes([]byte(`{"model":"fixture","prompt_cache_key":"conversation-a","input":[{"role":"user","content":"hello"}],"max_output_tokens":21}`))
	if err != nil || changed == firstHash {
		t.Fatal("generation control ignored", err)
	}
	changed, _, err = requestHashes([]byte(`{"model":"fixture","prompt_cache_key":"conversation-a","input":[{"role":"user","content":"different"}],"max_output_tokens":20}`))
	if err != nil || changed == firstHash {
		t.Fatal("input ignored", err)
	}
}
