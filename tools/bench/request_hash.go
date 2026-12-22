package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

// requestHashes returns the hash of a request body without its prompt cache key, and the hash of the key itself. Cache routing identity varies for fresh conversations without changing model-visible input, so only the body hash says whether two requests match.
func requestHashes(body []byte) (string, string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return "", "", err
	}
	cacheHash := ""
	if key, ok := fields["prompt_cache_key"]; ok {
		digest := sha256.Sum256(key)
		cacheHash = fmt.Sprintf("%x", digest)
		delete(fields, "prompt_cache_key")
	}
	canonical, err := json.Marshal(fields)
	if err != nil {
		return "", "", err
	}
	digest := sha256.Sum256(canonical)
	return fmt.Sprintf("%x", digest), cacheHash, nil
}
