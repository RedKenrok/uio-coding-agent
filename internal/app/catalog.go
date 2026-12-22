package app

import (
	"errors"
	"fmt"
	"sort"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
)

// providerRefreshResult is one provider's row in the JSON result of "uio models refresh". Reason is a stable code for scripts and Message the text for people; both are null unless the refresh failed.
type providerRefreshResult struct {
	Provider string  `json:"provider"`
	Status   string  `json:"status"`
	Reason   *string `json:"reason"`
	Message  *string `json:"message"`
}

// refreshError is a failed model list refresh with the stable code that names its kind.
type refreshError struct {
	code string
	err  error
}

// Error is the message for people.
func (failure *refreshError) Error() string { return failure.err.Error() }

// Unwrap exposes the cause, so callers can still match it.
func (failure *refreshError) Unwrap() error { return failure.err }

// Codes of a failed model list refresh.
const (
	// refreshCredentials: the key or the subscription sign-in the listing needs is not available.
	refreshCredentials = "credentials_missing"
	// refreshRequest: the provider could not be reached or answered with an error or an unreadable list.
	refreshRequest = "request_failed"
	// refreshConflict: the listed limits contradict the embedded capability records.
	refreshConflict = "metadata_conflict"
	// refreshWrite: the list could not be saved beside the settings file.
	refreshWrite = "write_failed"
)

// refreshCode is the stable code of a refresh failure.
func refreshCode(err error) string {
	var failure *refreshError
	if errors.As(err, &failure) {
		return failure.code
	}
	return refreshRequest
}

// refreshModels downloads the model list of every enabled provider, or of the one provider named, into the catalog cache.
func refreshModels(invocation *invocation) error {
	ctx := invocation.ctx
	// Refresh refuses settings a prompt would refuse, including invalid model tables.
	catalog, err := withCatalog(config.Load())
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	names := make([]string, 0, len(catalog.Providers))
	for provider := range catalog.Providers {
		names = append(names, provider)
	}
	sort.Strings(names)
	if named := invocation.options.Provider; named != "" {
		if catalog.Providers[named].Protocol == "" {
			return exitcode.With(core.ExitUsage, unknownProvider(catalog.Loaded, named))
		}
		names = []string{named}
	}
	result := struct {
		Status    string                  `json:"status"`
		Providers []providerRefreshResult `json:"providers"`
	}{Status: "installed", Providers: []providerRefreshResult{}}
	failures, successes := 0, 0
	for _, provider := range names {
		item := providerRefreshResult{Provider: provider, Status: "installed"}
		if catalog.Providers[provider].ModelListing == "disabled" {
			item.Status = "embedded"
		} else if err := refreshProvider(ctx, catalog.Loaded, provider, "", nil, invocation.presentation); err != nil {
			code, message := refreshCode(err), err.Error()
			item.Status, item.Reason, item.Message = "failed", &code, &message
			failures++
		} else {
			successes++
		}
		result.Providers = append(result.Providers, item)
	}
	if failures > 0 {
		result.Status = "partial"
		if successes == 0 {
			result.Status = "failed"
		}
	}
	err = invocation.reporter().Write(result, func() error {
		for _, item := range result.Providers {
			text := fmt.Sprintf("%s: %s", item.Provider, item.Status)
			if item.Message != nil {
				text += ": " + *item.Message
			}
			invocation.presentation.Println(text)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if failures > 0 {
		return exitcode.With(core.ExitFailure, nil)
	}
	return nil
}
