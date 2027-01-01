package models

import (
	"path/filepath"
	"testing"
)

// TestAssumedLimitsFollowTheService protects the limits of a model without a record: they follow the address and sign-in of the provider, not its name, and the plan marks the window as assumed unless something states or caps it.
func TestAssumedLimitsFollowTheService(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, `[limits]
max_context_tokens = 2000000
[providers.proxy]
protocol = "anthropic"
base_url = "https://api.anthropic.com/v1"
[providers.local]
protocol = "openai-chat"
base_url = "http://127.0.0.1:8080/v1"
[models."local/stated"]
context_window = 100000
`)
	catalog, err := loadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		model   string
		context int64
		output  int
		assumed bool
	}{
		{"chatgpt/unlisted", 272000, 128000, true},
		{"openai/unlisted", 272000, 16384, true},
		{"anthropic/unlisted", 400000, 32000, true},
		{"proxy/unlisted", 400000, 32000, true},
		{"gemini/unlisted", 1048576, 65536, true},
		{"openrouter/vendor/unlisted", 65536, 4096, true},
		{"local/unlisted", 65536, 4096, true},
		{"local/stated", 100000, 4096, false},
		{"chatgpt/gpt-6.3-astra", 1050000, 128000, false},
		{FakeModel, 2000000, 0, false},
	} {
		plan, err := catalog.Plan(testCase.model, "")
		if err != nil {
			t.Fatal(testCase.model, err)
		}
		if plan.Capability.Context != testCase.context || testCase.output != 0 && plan.Capability.Output != testCase.output || plan.WindowAssumed != testCase.assumed {
			t.Errorf("%s: context %d, output %d, assumed %t", testCase.model, plan.Capability.Context, plan.Capability.Output, plan.WindowAssumed)
		}
	}
	// Only a server whose limits uio guesses without knowing the service is worth asking.
	for model, want := range map[string]bool{"local/unlisted": true, "openrouter/vendor/unlisted": true, "local/stated": false, "anthropic/unlisted": false, "proxy/unlisted": false, "chatgpt/unlisted": false, FakeModel: false} {
		if got := catalog.LacksLimits(model); got != want {
			t.Errorf("%s: lacks limits %t", model, got)
		}
	}
	catalog.Limits.MaxContext = 200000
	if plan, err := catalog.Plan("chatgpt/unlisted", ""); err != nil || plan.Capability.Context != 200000 || plan.WindowAssumed {
		t.Fatal("a window capped by the settings is not an assumption", plan, err)
	}
}
