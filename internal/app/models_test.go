package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/models/listing"
)

// TestAnthropicModelListPaginationAndHeaders protects the Anthropic model list download: it authenticates with the x-api-key header rather than a bearer token, and it follows the cursor until the last page.
func TestAnthropicModelListPaginationAndHeaders(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls++
		if request.Header.Get("x-api-key") != "test-key" || request.Header.Get("anthropic-version") != "2023-06-01" || request.Header.Get("Authorization") != "" {
			t.Error("incorrect model-list authentication")
		}
		if calls == 1 {
			if _, err := writer.Write([]byte(`{"data":[{"id":"first/model"}],"has_more":true,"last_id":"first/model"}`)); err != nil {
				t.Fatal(err)
			}
			return
		}
		if request.URL.Query().Get("after_id") != "first/model" {
			t.Error("cursor was lost")
		}
		if _, err := writer.Write([]byte(`{"data":[{"id":"second"}],"has_more":false}`)); err != nil {
			t.Fatal(err)
		}
	}))
	defer server.Close()
	generation, err := listing.Fetch(context.Background(), models.ProviderSource("anthropic", config.Endpoint{URL: server.URL, Protocol: core.ProtocolAnthropic}), "test-key", nil)
	if err != nil || len(generation.Models) != 2 || calls != 2 {
		t.Fatal(generation, err, calls)
	}
}
