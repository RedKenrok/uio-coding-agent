package models

import (
	"path/filepath"
	"testing"
)

// TestReplayFingerprintFollowsEndpointNotPrices protects the rule that prices and limits do not change replayed bytes, so changing them keeps the projection epoch, while a different endpoint must start a new one.
func TestReplayFingerprintFollowsEndpointNotPrices(t *testing.T) {
	catalog, err := loadPaths(filepath.Join(t.TempDir(), "config.toml"), "")
	if err != nil {
		t.Fatal(err)
	}
	model := "openai/gpt-6.1-sol"
	capability := catalog.Models[model]
	first := catalog.ReplayFingerprint(model, capability)
	changedPrice := 99.0
	capability.InputPrice = &changedPrice
	capability.Context /= 2
	if catalog.ReplayFingerprint(model, capability) != first {
		t.Fatal("price/limit change reset semantic replay")
	}
	endpoint := catalog.Providers["openai"]
	endpoint.URL = "https://other.invalid/v1"
	catalog.Providers["openai"] = endpoint
	if catalog.ReplayFingerprint(model, capability) == first {
		t.Fatal("endpoint change retained semantic replay")
	}
}
