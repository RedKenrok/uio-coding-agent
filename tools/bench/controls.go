package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"time"
)

// measurementControls holds the knobs that change how one benchmark run is measured, so the results of runs with different controls are never mixed up.
type measurementControls struct {
	filesystem string
	helper     string
	seedRoot   string
	// toolLatency is the scripted sleep inside each task command.
	toolLatency time.Duration
	// modelTokens is the configured tools.output_tokens, which bounds the excerpt every later request resends; zero leaves the binary's default.
	modelTokens int
	// modelBytes is limits.tool_output_model_bytes, the same bound for binaries from before it was counted in tokens; zero leaves the binary's default.
	modelBytes int
	// task selects the first step of the task workload.
	task taskVariant
	// parallelResults is tools.parallel_results, or empty to leave the setting unset.
	parallelResults string
	// minifyOutput is "on" or "off" for tools.minify_output, or empty to leave it unset.
	minifyOutput string
	// sandbox is "on" or "off" for sandbox.enabled, or empty to leave it unset.
	sandbox string
	// seedAccess lists the tool access of the default seed turns, repeated over the turns.
	seedAccess []string
	// autoCleanupHours is retention.auto_cleanup_hours. Zero runs automatic maintenance after every invocation; the default of 24 measures the usual invocation, which only checks the claim.
	autoCleanupHours int
	// profileDirectory receives one UIO_PROFILE prefix per measured sample. Only a binary built with the uio_profile tag writes anything there; a release binary ignores it, so the same directory can be passed to a release comparison arm.
	profileDirectory string
	// godebug is passed as GODEBUG to measured samples, for example inittrace=1, which reports package initialization on stderr.
	godebug string
	// seedAllArms rotates seed turns through the compared binaries, so state a build writes on its first invocation against a database is already present when its samples run, as it is after any earlier invocation of that build.
	seedAllArms bool
	// writeTrace is the compiled library of tools/write-trace, or empty to count no disk writes.
	writeTrace string
	// databaseCopy is the file that receives the database after the last sample, or empty to keep none. It holds synthetic content only.
	databaseCopy string
}

// cacheResidency is the helper's report of how many database pages were resident in the operating system page cache before and after the control step. It lets the benchmark prove that a cold run really started cold.
type cacheResidency struct {
	Pages    int64 `json:"pages"`
	Before   int64 `json:"resident_before"`
	After    int64 `json:"resident_after"`
	PageSize int64 `json:"page_size"`
	Error    int   `json:"control_error"`
}

// prepareDatabase either flushes (warm) or evicts (cold) the database file from the page cache through the helper binary and returns the verified residency. A run is refused when the helper cannot verify the state, because an unverified cold run would be misleading.
func prepareDatabase(helper, path string, cold bool) (*cacheResidency, error) {
	mode := "--sync"
	if cold {
		mode = "--evict"
	}
	content, err := exec.Command(helper, mode, path).Output()
	if err != nil {
		return nil, fmt.Errorf("verified database eviction unavailable: %w; %s", err, content)
	}
	var state cacheResidency
	if err := json.Unmarshal(content, &state); err != nil {
		return nil, err
	}
	if state.Pages <= 0 || state.Before < 0 || state.Before > state.Pages || cold && state.After != 0 || !cold && state.After != state.Pages || state.PageSize <= 0 || state.Error != 0 {
		return nil, fmt.Errorf("database eviction did not establish zero resident pages: %s", content)
	}
	return &state, nil
}
