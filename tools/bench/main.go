// Command bench measures new processes against restored synthetic histories.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/measure"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	_ "github.com/mattn/go-sqlite3"
)

// binaryInfo identifies one measured binary in the report: where it came from, its content hash and the build metadata it reports, so results can be traced back to an exact build.
type binaryInfo struct {
	Path   string               `json:"path"`
	Digest string               `json:"sha256"`
	Build  *buildinfo.BuildInfo `json:"build"`
}

// sample is one measured (or warm-up) invocation. It is written as one JSON line per invocation, so the field set is the contract between the benchmark and the tools that read its output.
type sample struct {
	CacheResidency   *cacheResidency          `json:"database_cache_residency,omitempty"`
	StorageBefore    *storageInfo             `json:"storage_before,omitempty"`
	StorageAfter     *storageInfo             `json:"storage_after,omitempty"`
	Failure          string                   `json:"failure,omitempty"`
	Metrics          *measure.Report          `json:"metrics,omitempty"`
	ChildRSS         *int64                   `json:"launcher_child_maxrss_bytes,omitempty"`
	Operation        string                   `json:"operation"`
	PathSelection    *float64                 `json:"launcher_path_selection_ms"`
	CatalogRead      *float64                 `json:"launcher_catalog_read_ms"`
	Case             string                   `json:"case"`
	Binary           int                      `json:"binary"`
	Ordinal          int                      `json:"ordinal"`
	Warmup           bool                     `json:"warmup"`
	ExpectedExit     int                      `json:"expected_exit_code"`
	RequestHash      string                   `json:"request_sha256,omitempty"`
	SemanticHash     string                   `json:"semantic_request_sha256,omitempty"`
	CacheKeyHash     string                   `json:"cache_key_sha256,omitempty"`
	NormalizedHash   string                   `json:"normalized_request_sha256,omitempty"`
	PostBytes        []int64                  `json:"request_bytes_per_post,omitempty"`
	Prefix           []prefixStep             `json:"prefix_per_post,omitempty"`
	ToolMS           *float64                 `json:"tool_ms,omitempty"`
	ToolCalls        *int                     `json:"tool_calls,omitempty"`
	ProxyRequests    int                      `json:"proxy_requests"`
	ProxyConnections int                      `json:"proxy_connections"`
	Exit             int                      `json:"exit_code"`
	Preparation      *float64                 `json:"preparation_ms"`
	Process          float64                  `json:"process_ms"`
	WaitRSS          int64                    `json:"wait_maxrss_bytes"`
	Requests         int                      `json:"requests"`
	Connections      int                      `json:"connections"`
	RequestBytes     int64                    `json:"request_bytes"`
	Seed             string                   `json:"seed_sha256"`
	Trace            []transport.TraceAttempt `json:"transport_trace"`
	// StartupMS runs from the launcher's clock before exec to the recorder's creation in Main: exec, dynamic loading, runtime startup and package initialization. ExitMS runs from invocation_complete to the end of the launcher's wait: report encoding, exit and process teardown. Both need --instrument.
	StartupMS *float64 `json:"startup_ms,omitempty"`
	ExitMS    *float64 `json:"exit_ms,omitempty"`
	// InitMS sums the package initialization clock that --godebug inittrace=1 reports, and InitEndMS is when the last package finished, counted from runtime start.
	InitMS    *float64 `json:"init_ms,omitempty"`
	InitEndMS *float64 `json:"init_end_ms,omitempty"`
	Profile   string   `json:"profile,omitempty"`
	// UserMS and SystemMS are the child's CPU time from its wait status. Compared with process_ms they show how much of an invocation computes and how much waits.
	UserMS   float64 `json:"user_ms"`
	SystemMS float64 `json:"system_ms"`
	// DiskWrites needs --write-trace. Times of such a sample include the work of the trace.
	DiskWrites []diskWrites `json:"disk_writes,omitempty"`
}

// storageInfo describes the size and content of a closed conversation database. Comparing the value before and after an invocation shows how much storage that invocation added.
type storageInfo struct {
	WALBeforeVerification int64  `json:"wal_bytes_before_verification"`
	SHMBeforeVerification int64  `json:"shm_bytes_before_verification"`
	Runs                  int64  `json:"runs"`
	Epochs                int64  `json:"epochs"`
	ToolCalls             int64  `json:"tool_calls"`
	PromptBytes           int64  `json:"prompt_contract_bytes"`
	ToolOutputBytes       int64  `json:"tool_output_bytes"`
	DiagnosticEventBytes  int64  `json:"diagnostic_event_json_bytes"`
	WALBytes              int64  `json:"wal_bytes_at_verification"`
	SHMBytes              int64  `json:"shm_bytes_at_verification"`
	Pages                 int64  `json:"pages"`
	FreePages             int64  `json:"free_pages"`
	ReplayHash            string `json:"replay_sha256"`
	Events                int64  `json:"events"`
	EventBytes            int64  `json:"event_bytes"`
	Segments              int64  `json:"segments"`
	SegmentBytes          int64  `json:"segment_bytes"`
	DatabaseBytes         int    `json:"database_bytes"`
}

// summary condenses all samples of one case and binary into the medians and 95th percentiles printed at the end of a run.
type summary struct {
	Case              string         `json:"case"`
	Binary            int            `json:"binary"`
	Samples           int            `json:"samples"`
	Failures          int            `json:"failures"`
	PreparationMedian *float64       `json:"preparation_median_ms"`
	PreparationP95    *float64       `json:"preparation_p95_ms"`
	ProcessMedian     float64        `json:"process_median_ms"`
	ProcessP95        float64        `json:"process_p95_ms"`
	Task              *taskSummary   `json:"task,omitempty"`
	Prefix            *prefixSummary `json:"prefix,omitempty"`
	DiskWrites        []diskWrites   `json:"disk_writes,omitempty"`
}

// main reports any benchmark failure on standard error and exits non-zero so scripts notice it.
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// run parses the flags, validates the combination of controls and then measures every case with every binary, alternating the binaries so machine drift affects both equally.
func run() error {
	binaryFlag := flag.String("binary", "", "binary to measure; a positional binary is also accepted")
	compare := flag.String("compare", "", "optional second binary, alternated against identical restored seeds")
	storageGrowth := flag.Bool("storage-growth", false, "verify closed post-invocation storage outside measured process duration")
	filesystem := flag.String("filesystem", "warm", "warm or cold-sqlite; cold-sqlite requires verified eviction and nonempty seeds")
	filesystemHelper := flag.String("filesystem-helper", "", "matching tools/fs-control executable for verified eviction")
	seedRoot := flag.String("seed-data-root", "", "optional fast private storage for seed generation; work directory and configuration remain in the measured filesystem")
	network := flag.String("network", "loopback", "loopback, hostname, h2, delay, tls-failure or proxy-failure")
	protocol := flag.String("protocol", "fake", "fake, doctor, openai-chat, openai-responses, anthropic or gemini")
	casesFlag := flag.String("turns", "0,1,100", "comma-separated prior turns; empty selects an initialized empty conversation")
	samples := flag.Int("samples", 100, "measured invocations per case and binary")
	warmups := flag.Int("warmups", 10, "warmup invocations per case and binary")
	outFlag := flag.String("out", "temp/performance", "parent directory for a unique private artifact directory")
	operation := flag.String("operation", "prompt", "prompt, skill, compact, fork, epoch, tools, tool-large, tool-flood, tool-repeat, near-limit, refusal, retry, cancel, task, fork-prompt, setting or summary-prompt")
	catalog := flag.String("catalog", "none", "none, empty, global, combined, duplicates, maximum or deep; requires fresh turns")
	launcher := flag.String("memory-launcher", "", "optional compiled tools/bench-launcher executable")
	instrument := flag.Bool("instrument", false, "collect bounded child timing spans on a private descriptor")
	instrumentBinary := flag.Int("instrument-binary", -1, "instrument only binary index 0 or 1; -1 instruments all arms")
	providerCache := flag.String("provider-cache", "none", "none, typical, maximum, stale or overrides synthetic provider metadata")
	toolLatency := flag.Int("tool-latency-ms", 0, "scripted sleep before each task command, 0 through 1000 ms")
	modelTokens := flag.Int("tool-output-model-tokens", 0, "tools.output_tokens for real adapters, 1 through 1048576; 0 leaves the binary's default")
	modelBytes := flag.Int("tool-output-model-bytes", 0, "limits.tool_output_model_bytes for binaries from before the token limit, 1 through 1048576; 0 leaves the binary's default")
	taskCommands := flag.Int("task-commands", 0, "task: independent commands in the first step, 1 through 5; 0 keeps the default three calls")
	taskList := flag.Bool("task-list", false, "task: send the first step as one Bash command list instead of separate calls")
	parallelResults := flag.String("parallel-results", "", "task: tools.parallel_results for the measured binary, early or all; empty leaves it unset")
	minifyOutput := flag.String("minify-output", "", "task: tools.minify_output for the measured binary, on or off; empty leaves it unset")
	sandboxSetting := flag.String("sandbox", "", "task: sandbox.enabled for the measured binary, on or off; empty leaves it unset")
	seedAccess := flag.String("seed-access", "off", "comma-separated tool access of the seed turns, on or off, repeated over the turns; on trusts the directory")
	autoCleanupHours := flag.Int("auto-cleanup-hours", 0, "retention.auto_cleanup_hours for every invocation; 0 runs automatic maintenance after each one, 24 is the default setting")
	profileDirectory := flag.String("profile", "", "directory for UIO_PROFILE prefixes of measured samples; only uio_profile builds write profiles")
	godebug := flag.String("godebug", "", "GODEBUG for measured samples; inittrace=1 adds init_ms and init_end_ms")
	seedAllArms := flag.Bool("seed-all-arms", false, "rotate seed turns through the compared binaries; needs --compare and at least one seed turn per binary")
	writeTrace := flag.String("write-trace", "", "compiled library of tools/write-trace; counts the disk writes of each sample and keeps the last database")
	flag.Parse()
	if *writeTrace != "" {
		absolute, err := filepath.Abs(*writeTrace)
		if err != nil {
			return err
		}
		// The loader skips a missing library without an error, and the counts would then be empty.
		if _, err = os.Stat(absolute); err != nil {
			return err
		}
		*writeTrace = absolute
	}
	if *storageGrowth && *protocol == "doctor" {
		return fmt.Errorf("doctor creates no storage; omit storage-growth")
	}
	if *launcher != "" {
		absolute, err := filepath.Abs(*launcher)
		if err != nil {
			return err
		}
		*launcher = absolute
	}
	if *binaryFlag == "" && flag.NArg() == 1 {
		*binaryFlag = flag.Arg(0)
	} else if flag.NArg() != 0 {
		return fmt.Errorf("use --binary PATH or one positional binary")
	}
	if *binaryFlag == "" || *samples < 1 || *samples > 10000 || *warmups < 0 || *warmups > 1000 {
		return fmt.Errorf("invalid binary or sample counts")
	}
	if *instrumentBinary < -1 || *instrumentBinary > 1 || *instrumentBinary == 1 && *compare == "" {
		return fmt.Errorf("instrument-binary must select an existing arm or -1")
	}
	if *protocol != "fake" && *protocol != "doctor" && *protocol != "openai-chat" && *protocol != "openai-responses" && *protocol != "anthropic" && *protocol != "gemini" {
		return fmt.Errorf("unsupported protocol")
	}
	if !validOperation(*operation) {
		return fmt.Errorf("unsupported operation")
	}
	if *operation == "skill" && (*catalog != "global" || *protocol == "doctor" || *network != "loopback") {
		return fmt.Errorf("skill requires the global catalog fixture and a loopback prompt adapter")
	}
	if *operation != "prompt" && *operation != "skill" && *operation != "compact" && (*protocol == "fake" || *protocol == "doctor" || *network != "loopback" || *catalog != "none") {
		return fmt.Errorf("extended operations require a real adapter, loopback and no catalog fixture")
	}
	if (strings.HasPrefix(*operation, "tool") || *operation == "task") && *compare != "" {
		return fmt.Errorf("tool output includes measured duration; use one arm to retain exact semantic hashes without claiming matched input")
	}
	if *operation == "compact" && (*protocol != "openai-chat" || *catalog != "none") {
		return fmt.Errorf("compact requires openai-chat and no discovery catalog fixture")
	}
	// Only the Chat recorder answers summary generation.
	if *operation == "summary-prompt" && *protocol != "openai-chat" {
		return fmt.Errorf("summary-prompt requires openai-chat")
	}
	if *modelTokens < 0 || *modelTokens > 1<<20 || *modelBytes < 0 || *modelBytes > 1<<20 || *modelTokens > 0 && *modelBytes > 0 {
		return fmt.Errorf("give at most one of tool-output-model-tokens and tool-output-model-bytes, 1 through 1048576")
	}
	if *toolLatency < 0 || *toolLatency > 1000 || *toolLatency > 0 && *operation != "task" {
		return fmt.Errorf("tool-latency-ms requires task and 0 through 1000 ms")
	}
	if *taskCommands < 0 || *taskCommands > len(taskPool) || (*taskCommands > 0 || *taskList || *parallelResults != "" || *minifyOutput != "" || *sandboxSetting != "") && *operation != "task" {
		return fmt.Errorf("task-commands, task-list, parallel-results, minify-output and sandbox require task, with 0 through %d commands", len(taskPool))
	}
	if *taskList && *taskCommands == 0 {
		return fmt.Errorf("task-list requires task-commands")
	}
	if *parallelResults != "" && *parallelResults != "early" && *parallelResults != "all" {
		return fmt.Errorf("parallel-results must be early or all")
	}
	if *sandboxSetting != "" && *sandboxSetting != "on" && *sandboxSetting != "off" {
		return fmt.Errorf("sandbox must be on or off")
	}
	if *minifyOutput != "" && *minifyOutput != "on" && *minifyOutput != "off" {
		return fmt.Errorf("minify-output must be on or off")
	}
	if *seedAllArms && *compare == "" {
		return fmt.Errorf("seed-all-arms requires --compare")
	}
	access := strings.Split(*seedAccess, ",")
	for _, accessMode := range access {
		if accessMode != "on" && accessMode != "off" {
			return fmt.Errorf("seed-access lists on or off")
		}
	}
	// Tool time comes from the private spans, so a task without them could not report it.
	if *operation == "task" && !*instrument {
		return fmt.Errorf("task reports tool time from measurement spans; add --instrument")
	}
	switch *network {
	case "loopback", "hostname", "h2", "delay", "tls-failure", "proxy-failure":
	default:
		return fmt.Errorf("unsupported network mode")
	}
	if *network != "loopback" && (*protocol == "fake" || *protocol == "doctor") {
		return fmt.Errorf("network modes require a real adapter fixture")
	}
	if (*network == "tls-failure" || *network == "proxy-failure") && (*casesFlag != "0" || *operation != "prompt") {
		return fmt.Errorf("network failure measurements require fresh prompt --turns 0")
	}
	cases := strings.Split(*casesFlag, ",")
	turns := make([]int, len(cases))
	for caseIndex, caseName := range cases {
		if caseName == "empty" {
			turns[caseIndex] = -1
			continue
		}
		turnCount, err := strconv.Atoi(caseName)
		if err != nil || turnCount < 0 || turnCount > 1000 {
			return fmt.Errorf("turns must be 0 through 1000 or empty")
		}
		turns[caseIndex] = turnCount
	}
	if *filesystem != "warm" && *filesystem != "cold-sqlite" {
		return fmt.Errorf("unsupported filesystem mode")
	}
	if *filesystem == "cold-sqlite" {
		if *filesystemHelper == "" || *protocol == "doctor" {
			return fmt.Errorf("cold-sqlite requires a helper and database workload")
		}
		for _, turnCount := range turns {
			if turnCount <= 0 {
				return fmt.Errorf("cold-sqlite requires nonempty seeds")
			}
		}
	}
	if *operation == "compact" {
		for _, turnCount := range turns {
			if turnCount <= 0 {
				return fmt.Errorf("compact requires at least one prior turn")
			}
		}
	}
	if *operation == "fork" || *operation == "epoch" || *operation == "fork-prompt" || *operation == "setting" || *operation == "summary-prompt" {
		for _, turnCount := range turns {
			if turnCount <= 0 {
				return fmt.Errorf("fork, epoch, fork-prompt, setting and summary-prompt require a nonempty seed")
			}
		}
	}
	if *protocol == "doctor" {
		for _, caseName := range cases {
			if caseName != "0" && caseName != "empty" {
				return fmt.Errorf("doctor uses --turns 0,empty for missing/existing global folders")
			}
		}
	}
	if *catalog != "none" {
		if *protocol == "doctor" || *operation != "skill" && *casesFlag != "0" {
			return fmt.Errorf("catalog measurements require --turns 0 and a prompt protocol")
		}
	}
	paths := []string{*binaryFlag}
	if *compare != "" {
		paths = append(paths, *compare)
	}
	var binaries []binaryInfo
	for _, path := range paths {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(absolute)
		if err != nil {
			return err
		}
		build, err := buildinfo.ReadFile(absolute)
		if err != nil {
			return err
		}
		for _, setting := range build.Settings {
			if setting.Key == "GOOS" && setting.Value != runtime.GOOS || setting.Key == "GOARCH" && setting.Value != runtime.GOARCH {
				return fmt.Errorf("binary target does not match launcher")
			}
		}
		binaries = append(binaries, binaryInfo{absolute, fmt.Sprintf("%x", sha256.Sum256(content)), build})
	}
	if err := os.MkdirAll(*outFlag, 0700); err != nil {
		return err
	}
	outputDirectory, err := os.MkdirTemp(*outFlag, "run-")
	if err != nil {
		return err
	}
	outputDirectory, err = filepath.Abs(outputDirectory)
	if err != nil {
		return err
	}
	// Profiles of one run share a directory named after its artifact directory, so runs never collide and a profile can be matched with its raw sample row.
	profile := ""
	if *profileDirectory != "" {
		if profile, err = filepath.Abs(filepath.Join(*profileDirectory, filepath.Base(outputDirectory))); err != nil {
			return err
		}
		if err = os.MkdirAll(profile, 0700); err != nil {
			return err
		}
	}
	manifest := map[string]any{"schema_version": 2, "protocol": *protocol, "binaries": binaries, "cases": cases, "samples": *samples, "warmups": *warmups, "platform": runtime.GOOS + "/" + runtime.GOARCH, "launcher_go": runtime.Version(), "filesystem_state": "warm/restored; no cache eviction", "quantiles": "ordinary median and nearest-rank p95", "network": "loopback TLS; DNS not observed", "limitations": []string{"Direct recorder wait RSS is diagnostic; launcher attribution requires platform controls and no larger reaped descendants", "No exact first HTTP byte or execve timestamp", "Preparation is rounded verbose request-ready timing; private spans are explicitly nested", "No tool, fork, epoch, cold or slow-filesystem workloads", "HTTP/1.1 recorder; inference unmeasured"}}
	manifest["operation"] = *operation
	manifest["limitations"] = []string{"No exact first HTTP byte or execve timestamp", "Warm restored filesystem, no cold or slow-filesystem fixture", "Inference unmeasured; synthetic responses and tool results", "Optional HTTP trace callbacks may be absent at response closure"}
	manifest["storage_growth"] = *storageGrowth
	manifest["filesystem_state"] = *filesystem
	manifest["filesystem_scope"] = "cold-sqlite verifies zero resident SQLite database pages immediately before launch; binary/configuration/metadata caches are not evicted; helper and verification are outside child timing"
	manifest["seed_data_root"] = *seedRoot
	manifest["storage_scope"] = "Verification and optional before/after accounting run outside child timing; diagnostic event JSON and raw subtrees are named subsets, not disjoint totals"
	manifest["network"] = *network
	manifest["network_scope"] = "Synthetic loopback TLS; hostname uses localhost resolution; delay adds 20ms before accepted-connection TLS service; no cold cache eviction"
	manifest["instrumented"] = *instrument
	manifest["instrument_binary"] = *instrumentBinary
	manifest["memory_launcher"] = *launcher
	manifest["provider_cache"] = *providerCache
	latency := time.Duration(*toolLatency) * time.Millisecond
	manifest["tool_latency_ms"] = *toolLatency
	manifest["tool_output_model_tokens"] = *modelTokens
	manifest["tool_output_model_bytes"] = *modelBytes
	manifest["parallel_results"] = *parallelResults
	manifest["minify_output"] = *minifyOutput
	manifest["sandbox"] = *sandboxSetting
	manifest["auto_cleanup_hours"] = *autoCleanupHours
	manifest["profile"] = *profileDirectory != ""
	manifest["godebug"] = *godebug
	manifest["seed_all_arms"] = *seedAllArms
	if *operation == "task" {
		if manifest["task"], err = taskManifest(latency, taskVariant{*taskCommands, *taskList}); err != nil {
			return err
		}
	}
	manifest["memory_scope"] = "private self_maxrss_bytes excludes reaped descendants at teardown before report encoding; tiny-launcher controls exclude inherited recorder peaks; launcher wait RSS may include larger descendants"
	manifest["catalog"] = *catalog
	manifest["catalog_attribution"] = "launcher path-only selection then metadata/body read; separately measured, not child spans"
	if *protocol == "fake" || *protocol == "doctor" {
		manifest["network"] = "none; fake provider"
	}
	if err := writeJSON(filepath.Join(outputDirectory, "manifest.json"), manifest); err != nil {
		return err
	}
	raw, err := os.OpenFile(filepath.Join(outputDirectory, "samples.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = raw.Close() }()
	encoder := json.NewEncoder(raw)
	var summaries []summary
	failed := false
	for caseIndex, count := range turns {
		databaseCopy := ""
		if *writeTrace != "" {
			databaseCopy = filepath.Join(outputDirectory, "database-"+cases[caseIndex]+".db")
		}
		rows, stats, err := measureCase(binaries, *protocol, cases[caseIndex], count, *warmups, *samples, *catalog, *operation, *launcher, *providerCache, *instrument, *instrumentBinary, *network, *storageGrowth, measurementControls{*filesystem, *filesystemHelper, *seedRoot, latency, *modelTokens, *modelBytes, taskVariant{*taskCommands, *taskList}, *parallelResults, *minifyOutput, *sandboxSetting, access, *autoCleanupHours, profile, *godebug, *seedAllArms, *writeTrace, databaseCopy}, encoder)
		if err != nil {
			return err
		}
		if err = writeJSON(filepath.Join(outputDirectory, "storage-"+cases[caseIndex]+".json"), stats); err != nil {
			return err
		}
		for binaryIndex := range binaries {
			var preparation, wall []float64
			result := summary{Case: cases[caseIndex], Binary: binaryIndex}
			for _, sample := range rows {
				if sample.Binary != binaryIndex || sample.Warmup {
					continue
				}
				result.Samples++
				wall = append(wall, sample.Process)
				if sample.Exit != sample.ExpectedExit {
					result.Failures++
					failed = true
				} else if sample.Preparation != nil {
					preparation = append(preparation, *sample.Preparation)
				}
			}
			result.ProcessMedian, result.ProcessP95 = quantiles(wall)
			if len(preparation) > 0 {
				median, p95 := quantiles(preparation)
				result.PreparationMedian = &median
				result.PreparationP95 = &p95
			}
			if *operation == "task" {
				result.Task = summarizeTask(rows, binaryIndex)
			}
			if *protocol != "fake" && *protocol != "doctor" {
				result.Prefix = summarizePrefix(rows, binaryIndex)
			}
			result.DiskWrites = summarizeWrites(rows, binaryIndex)
			summaries = append(summaries, result)
			fmt.Printf("case=%s binary=%d samples=%d failures=%d process_median_ms=%.3f process_p95_ms=%.3f", result.Case, binaryIndex, result.Samples, result.Failures, result.ProcessMedian, result.ProcessP95)
			if result.PreparationMedian != nil {
				fmt.Printf(" preparation_median_ms=%.3f preparation_p95_ms=%.3f", *result.PreparationMedian, *result.PreparationP95)
			}
			fmt.Println()
			if result.Task != nil {
				printTaskSummary(os.Stdout, result.Task)
			}
			if result.Prefix != nil {
				printPrefixSummary(os.Stdout, result.Prefix)
			}
			printWrites(os.Stdout, result.DiskWrites)
		}
	}
	if err = writeJSON(filepath.Join(outputDirectory, "summary.json"), summaries); err != nil {
		return err
	}
	fmt.Println("Artifacts:", outputDirectory)
	if failed {
		return fmt.Errorf("one or more samples failed; outcomes retained in samples.jsonl")
	}
	return nil
}

// measureCase builds an isolated environment (data, project and configuration directories, optional recording provider), seeds the conversation, then runs the warm-up and measured invocations for one case. Every sample is checked against the expected exit code, request count and request semantics, and a sample that fails a check is marked with a negative exit code so it is excluded from the statistics.
func measureCase(binaries []binaryInfo, protocol, caseName string, turns, warmups, samples int, catalog, operation, launcher, providerCache string, instrument bool, instrumentBinary int, network string, storageGrowth bool, controls measurementControls, encoder *json.Encoder) ([]sample, storageInfo, error) {
	root, err := os.MkdirTemp("", "uio-bench-")
	if err != nil {
		return nil, storageInfo{}, err
	}
	defer func() { _ = os.RemoveAll(root) }()
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, storageInfo{}, err
	}
	data := filepath.Join(root, "data")
	workingDirectory := filepath.Join(root, "project")
	folder := filepath.Join(root, "config", "uio")
	for _, directory := range []string{data, workingDirectory, folder} {
		if err = os.MkdirAll(directory, 0700); err != nil {
			return nil, storageInfo{}, err
		}
	}
	workingDirectory, err = catalogFixture(workingDirectory, folder, catalog)
	if err != nil {
		return nil, storageInfo{}, err
	}
	if operation == "task" {
		if err = restoreTaskRepository(workingDirectory); err != nil {
			return nil, storageInfo{}, err
		}
	}
	environment := cleanEnvironment(root)
	configuration := fmt.Sprintf("model = 'fake/echo'\neffort = ''\n[retention]\nauto_cleanup_hours = %d\n", controls.autoCleanupHours)
	var recorder *recorder
	if protocol != "fake" && protocol != "doctor" {
		recorder, err = newRecorderWithMode(protocol, root, network)
		if err != nil {
			return nil, storageInfo{}, err
		}
		recorder.latency = controls.toolLatency
		recorder.task = controls.task
		defer recorder.close()
		environment = append(environment, "UIO_BENCH_KEY=synthetic-benchmark", "SSL_CERT_DIR="+filepath.Join(root, "certs-empty"))
		if network != "tls-failure" {
			environment = append(environment, "SSL_CERT_FILE="+recorder.caPath)
		}
		if recorder.proxy != nil {
			environment = append(environment, "HTTPS_PROXY="+recorder.proxy.URL, "HTTP_PROXY="+recorder.proxy.URL)
		}

		configuration = fmt.Sprintf("model = 'bench/fixture'\neffort = ''\n[retention]\nauto_cleanup_hours = %d\n[providers.bench]\nprotocol = %q\nbase_url = %q\napi_key_env = 'UIO_BENCH_KEY'\n[models.\"bench/fixture\"]\ncontext_window = 1000000000\nmax_output_tokens = 4096\nefforts = []\n", controls.autoCleanupHours, protocol, recorder.endpoint())
		if operation == "near-limit" || operation == "refusal" {
			window := 6000
			if operation == "refusal" {
				window = 512
			}
			configuration = strings.Replace(configuration, "context_window = 1000000000", fmt.Sprintf("context_window = %d", window), 1)
			configuration = strings.Replace(configuration, "max_output_tokens = 4096", "max_output_tokens = 128", 1)
		}
		configuration += "[limits]\nmax_tokens = 20000000\n"
		if controls.modelBytes > 0 {
			configuration += fmt.Sprintf("tool_output_model_bytes = %d\n", controls.modelBytes)
		}
		if controls.parallelResults != "" || controls.minifyOutput != "" || controls.modelTokens > 0 {
			configuration += "[tools]\n"
		}
		if controls.modelTokens > 0 {
			configuration += fmt.Sprintf("output_tokens = %d\n", controls.modelTokens)
		}
		if controls.parallelResults != "" {
			configuration += fmt.Sprintf("parallel_results = %q\n", controls.parallelResults)
		}
		if controls.minifyOutput != "" {
			configuration += fmt.Sprintf("minify_output = %t\n", controls.minifyOutput == "on")
		}
		if controls.sandbox != "" {
			configuration += fmt.Sprintf("[sandbox]\nenabled = %t\n", controls.sandbox == "on")
		}
	}
	cacheOverrides, err := providerCacheFixture(folder, providerCache)
	if err != nil {
		return nil, storageInfo{}, err
	}
	configuration += cacheOverrides
	if err = os.WriteFile(filepath.Join(folder, "config.toml"), []byte(configuration), 0600); err != nil {
		return nil, storageInfo{}, err
	}
	var metrics *measure.Report
	activeInstrumentation := instrument && (instrumentBinary < 0 || instrumentBinary == 0)
	// seedStdout captures the output of a seeding command that later seeding steps read.
	var seedStdout *bytes.Buffer
	// sampleEnvironment adds per-sample variables to measured invocations only, and launchedAt is the launcher's wall clock just before the last exec.
	var sampleEnvironment []string
	var launchedAt time.Time
	invoke := func(binary string, arguments []string) (*exec.Cmd, []byte, float64, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if launcher != "" {
			arguments = append([]string{binary}, arguments...)
			binary = launcher
		}
		command := exec.CommandContext(ctx, binary, arguments...)
		if launcher != "" {
			command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGTERM) }
			command.WaitDelay = 2 * time.Second
		}
		command.Dir = workingDirectory
		command.Env = append(append([]string(nil), environment...), sampleEnvironment...)
		if seedStdout != nil {
			command.Stdout = seedStdout
		}
		metrics = nil
		var metricRead, metricWrite *os.File
		var metricData chan []byte
		if activeInstrumentation {
			var pipeErr error
			metricRead, metricWrite, pipeErr = os.Pipe()
			if pipeErr != nil {
				return command, nil, 0, pipeErr
			}
			command.ExtraFiles = []*os.File{metricWrite}
			command.Env = append(command.Env, "UIO_MEASURE_FD=3")
			metricData = make(chan []byte, 1)
			go func() { content, _ := io.ReadAll(io.LimitReader(metricRead, 65536)); metricData <- content }()
		}
		var stderr bytes.Buffer
		command.Stderr = &stderr
		launchedAt = time.Now()
		start := launchedAt
		err := command.Run()
		elapsed := float64(time.Since(start).Nanoseconds()) / 1e6
		if activeInstrumentation {
			_ = metricWrite.Close()
			data := <-metricData
			_ = metricRead.Close()
			var report measure.Report
			if json.Unmarshal(data, &report) == nil && report.Version == 1 {
				metrics = &report
			} else if err == nil {
				err = fmt.Errorf("missing child measurement report")
			}
		}
		return command, stderr.Bytes(), elapsed, err
	}
	if protocol == "doctor" {
		turns = 0
		if caseName == "0" {
			if err = os.RemoveAll(folder); err != nil {
				return nil, storageInfo{}, err
			}
		}
	}
	seedArguments := []string{"--set=tools.enabled=false", "hello"}
	if operation == "skill" {
		seedArguments = []string{"--trust", "hello"}
	}
	finalEnvironment := environment
	seedPath := filepath.Join(data, "uio.db")
	if controls.seedRoot != "" && turns != 0 {
		seedData, err := os.MkdirTemp(controls.seedRoot, "uio-seed-")
		if err != nil {
			return nil, storageInfo{}, err
		}
		defer func() { _ = os.RemoveAll(seedData) }()
		environment = append(append([]string(nil), environment...), "UIO_DATA_DIR="+seedData)
		seedPath = filepath.Join(seedData, "uio.db")
	}
	if turns < 0 {
		seedArguments = []string{"clear"}
		turns = 1
	}
	if controls.seedAllArms && turns < len(binaries) {
		return nil, storageInfo{}, fmt.Errorf("seed-all-arms needs at least %d seed turns", len(binaries))
	}
	for seedIndex := 0; seedIndex < turns; seedIndex++ {
		arguments := seedArguments
		// Tool access only changes the default seed, so the other seeds keep their meaning.
		if len(arguments) == 2 && arguments[0] == "--set=tools.enabled=false" && controls.seedAccess[seedIndex%len(controls.seedAccess)] == "on" {
			arguments = []string{"--trust", arguments[1]}
		}
		seeder := binaries[0].Path
		if controls.seedAllArms {
			seeder = binaries[seedIndex%len(binaries)].Path
		}
		if _, _, _, err = invoke(seeder, arguments); err != nil {
			return nil, storageInfo{}, fmt.Errorf("seed failed: %w", err)
		}
	}
	// These operations measure the turn after a conversation change, so the change belongs to the seed and every sample starts from the changed conversation.
	switch operation {
	case "fork-prompt":
		_, _, _, err = invoke(binaries[0].Path, []string{"fork"})
	case "summary-prompt":
		err = seedSummary(func(arguments ...string) ([]byte, error) {
			var output bytes.Buffer
			seedStdout = &output
			defer func() { seedStdout = nil }()
			_, stderr, _, runErr := invoke(binaries[0].Path, arguments)
			if runErr != nil {
				runErr = fmt.Errorf("%s: %w: %s", strings.Join(arguments, " "), runErr, stderr)
			}
			return output.Bytes(), runErr
		})
	}
	if err != nil {
		return nil, storageInfo{}, fmt.Errorf("seed change failed: %w", err)
	}
	environment = finalEnvironment
	databasePath := filepath.Join(data, "uio.db")
	var snapshot []byte
	var stats storageInfo
	if turns > 0 {
		stats, err = inspectClosedSeed(seedPath)
		if err != nil {
			return nil, stats, err
		}
		snapshot, err = os.ReadFile(seedPath)
		if err != nil {
			return nil, stats, err
		}
		stats.DatabaseBytes = len(snapshot)
	}
	seedHash := fmt.Sprintf("%x", sha256.Sum256(snapshot))
	var rows []sample
	// Every successful task sample must send the same normalized request chain.
	var taskChain string
	for ordinal := 0; ordinal < warmups+samples; ordinal++ {
		var reference *sample
		for offset := range binaries {
			binaryIndex := (offset + ordinal) % len(binaries)
			activeInstrumentation = instrument && (instrumentBinary < 0 || instrumentBinary == binaryIndex)
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if err = os.Remove(databasePath + suffix); err != nil && !os.IsNotExist(err) {
					return rows, stats, err
				}
			}
			if turns > 0 {
				if err = os.WriteFile(databasePath, snapshot, 0600); err != nil {
					return rows, stats, err
				}
			}
			var pathMS, catalogMS *float64
			if catalog != "none" {
				start := time.Now()
				paths, selectionErr := discovery.Locate(workingDirectory)
				value := float64(time.Since(start).Nanoseconds()) / 1e6
				pathMS = &value
				if selectionErr != nil {
					return rows, stats, selectionErr
				}
				start = time.Now()
				_, selectionErr = session.DiscoverSelected(workingDirectory, paths, folder, true, 65536, 100, nil, sandbox.Hidden{Builtin: true})
				readValue := float64(time.Since(start).Nanoseconds()) / 1e6
				catalogMS = &readValue
				if selectionErr != nil {
					return rows, stats, selectionErr
				}
			}
			if operation == "task" {
				if err = restoreTaskRepository(workingDirectory); err != nil {
					return rows, stats, err
				}
			}
			before := recorder.snapshot()
			if recorder != nil {
				recorder.begin(operation)
			}
			arguments := []string{"-v", "--set=tools.enabled=false", "hello"}
			if catalog != "none" {
				arguments = []string{"-v", "--trust", "hello"}
			}
			if protocol == "doctor" {
				arguments = []string{"doctor", "--json"}
			}
			if operation == "compact" {
				arguments = []string{"compact", "--json"}
			}
			arguments = operationArguments(operation, arguments)
			var residency *cacheResidency
			if controls.helper != "" && turns > 0 {
				residency, err = prepareDatabase(controls.helper, databasePath, controls.filesystem == "cold-sqlite")
				if err != nil {
					return rows, stats, err
				}
			}
			sampleEnvironment = nil
			if controls.godebug != "" {
				sampleEnvironment = append(sampleEnvironment, "GODEBUG="+controls.godebug)
			}
			profilePrefix := ""
			if controls.profileDirectory != "" && ordinal >= warmups {
				profilePrefix = filepath.Join(controls.profileDirectory, fmt.Sprintf("%s-%d-%d", caseName, binaryIndex, ordinal))
				sampleEnvironment = append(sampleEnvironment, "UIO_PROFILE="+profilePrefix)
			}
			tracePath := filepath.Join(root, "write-trace.log")
			if controls.writeTrace != "" {
				if err = os.Remove(tracePath); err != nil && !os.IsNotExist(err) {
					return rows, stats, err
				}
				sampleEnvironment = append(sampleEnvironment, "DYLD_INSERT_LIBRARIES="+controls.writeTrace, "WRITE_TRACE="+tracePath)
			}
			command, stderr, wall, runErr := invoke(binaries[binaryIndex].Path, arguments)
			sampleEnvironment = nil
			after := recorder.snapshot()
			row := sample{Operation: operation, PathSelection: pathMS, CatalogRead: catalogMS, Case: caseName, Binary: binaryIndex, Ordinal: ordinal, Warmup: ordinal < warmups, Process: wall, Seed: seedHash, Requests: after.requests - before.requests, Connections: after.connections - before.connections, RequestBytes: after.bytes - before.bytes}
			if controls.writeTrace != "" {
				if row.DiskWrites, err = readWriteTrace(tracePath, root); err != nil {
					return rows, stats, err
				}
			}
			row.Metrics = metrics
			row.Profile = profilePrefix
			row.StartupMS, row.ExitMS = processEdges(metrics, launchedAt, wall)
			row.InitMS, row.InitEndMS = packageInit(stderr)
			if metrics != nil {
				row.ToolMS, row.ToolCalls = toolTime(*metrics)
			}
			row.CacheResidency = residency
			if operation == "refusal" || operation == "cancel" {
				row.ExpectedExit = 4
			}
			if network == "tls-failure" || network == "proxy-failure" {
				row.ExpectedExit = 1
			}
			row.ProxyRequests = after.proxyRequests - before.proxyRequests
			row.ProxyConnections = after.proxyConnections - before.proxyConnections
			if row.Requests > 0 {
				row.RequestHash = after.requestHash
				row.SemanticHash, row.CacheKeyHash = after.semanticHash, after.cacheKeyHash
				row.NormalizedHash, row.PostBytes, row.Prefix = after.normalizedHash, after.postBytes, after.prefix
			}
			if runErr != nil {
				row.Failure = runErr.Error() + ": " + string(stderr[:min(len(stderr), 4096)])
				row.Exit = -1
				if exit := (*exec.ExitError)(nil); errors.As(runErr, &exit) {
					row.Exit = exit.ExitCode()
				}
			}
			if command.ProcessState != nil {
				row.UserMS = float64(command.ProcessState.UserTime().Nanoseconds()) / 1e6
				row.SystemMS = float64(command.ProcessState.SystemTime().Nanoseconds()) / 1e6
				if usage, ok := command.ProcessState.SysUsage().(*syscall.Rusage); ok {
					row.WaitRSS = usage.Maxrss
				}
			}
			for _, line := range strings.Split(string(stderr), "\n") {
				if value, ok := strings.CutPrefix(line, "uio: launcher child maxrss: "); ok {
					if rss, parseErr := strconv.ParseInt(value, 10, 64); parseErr == nil {
						row.ChildRSS = &rss
					}
				}
				if value, ok := preparationTime(line); ok {
					row.Preparation = &value
				}
				if text, ok := strings.CutPrefix(line, "uio: transport trace: "); ok {
					if err = json.Unmarshal([]byte(text), &row.Trace); err != nil {
						return rows, stats, err
					}
				}
			}
			if after.failures > before.failures {
				row.Exit = -3
			}
			if (network == "tls-failure" || network == "proxy-failure") && (row.Requests != 0 || network == "tls-failure" && row.Connections != 1 || network == "proxy-failure" && row.ProxyRequests != 1 || !strings.Contains(row.Failure, "provider transport failed")) {
				row.Exit = -4
			}
			if row.Exit == row.ExpectedExit && protocol != "doctor" && (operation == "prompt" && row.Preparation == nil || protocol != "fake" && row.Requests != expectedRequests(operation, network)) {
				row.Exit = -2
			}
			if row.Requests > 0 && row.Exit == row.ExpectedExit {
				if reference == nil {
					firstSample := row
					reference = &firstSample
				} else if row.SemanticHash != reference.SemanticHash || row.SemanticHash == "" {
					row.Exit = -6
					row.Failure = "matched request semantics differed"
				} else if protocol == "openai-responses" && row.CacheKeyHash != reference.CacheKeyHash {
					// Every sample starts in the same directory with the same settings and files, so fresh and restored conversations alike send the project cache key.
					row.Exit = -7
					row.Failure = "cache key differed for the same project context"
				}
			}
			if row.Exit == row.ExpectedExit && row.Metrics != nil && row.Metrics.Dropped > 0 {
				row.Exit, row.Failure = -9, "measurement events dropped"
			}
			if operation == "task" && row.Exit == row.ExpectedExit {
				switch {
				case row.ToolCalls == nil || *row.ToolCalls != controls.task.calls():
					row.Exit, row.Failure = -2, "task tool calls differ from the script"
				case taskChain == "":
					taskChain = row.NormalizedHash
				case row.NormalizedHash != taskChain:
					row.Exit, row.Failure = -10, "task request chain changed between samples"
				}
			}
			if storageGrowth {
				row.StorageBefore = &stats
				afterStats, inspectionErr := inspectClosedSeed(databasePath)
				if inspectionErr != nil {
					row.Exit = -5
					row.Failure += ": " + inspectionErr.Error()
				} else {
					row.StorageAfter = &afterStats
					if operation == "epoch" && afterStats.Epochs != stats.Epochs {
						row.Exit, row.Failure = -8, "tool access change created an epoch"
					}
				}
			}
			if err = encoder.Encode(row); err != nil {
				return rows, stats, err
			}
			rows = append(rows, row)
		}
	}
	if controls.databaseCopy != "" {
		// uio leaves its last changes in the write-ahead log. Closing the last connection copies them into the file that is kept.
		if err := mergeLog(databasePath); err != nil && !os.IsNotExist(err) {
			return rows, stats, err
		}
		content, err := os.ReadFile(databasePath)
		if err == nil {
			err = os.WriteFile(controls.databaseCopy, content, 0600)
		}
		// The doctor protocol creates no database.
		if err != nil && !os.IsNotExist(err) {
			return rows, stats, err
		}
	}
	return rows, stats, nil
}

// cleanEnvironment keeps the parent environment but removes every variable that could change where uio stores data, which proxy it uses or how it prints, then points all of those at the private benchmark root. Without this a developer's own settings would leak into the measurement.
func cleanEnvironment(root string) []string {
	var environment []string
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		if strings.HasPrefix(key, "UIO_") || strings.HasPrefix(key, "XDG_") || key == "HOME" || key == "GODEBUG" || key == "SSL_CERT_FILE" || key == "SSL_CERT_DIR" || key == "NO_COLOR" || strings.HasSuffix(strings.ToUpper(key), "_PROXY") {
			continue
		}
		environment = append(environment, value)
	}
	return append(environment, "HOME="+root, "XDG_CONFIG_HOME="+filepath.Join(root, "config"), "UIO_DATA_DIR="+filepath.Join(root, "data"), "UIO_SHELL_KEY=benchmark", "NO_COLOR=1")
}

// inspectSeed checkpoints the write-ahead log of a closed database, verifies its integrity and returns its size and a hash of the replayed request segments. The hash proves that restored seeds are byte-for-byte equivalent across samples.
func inspectSeed(path string) (storageInfo, error) {
	var info storageInfo
	database, err := sql.Open("sqlite3", path)
	if err != nil {
		return info, err
	}
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)
	var busy, logFrames, checkpoint int
	if err = database.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpoint); err != nil {
		return info, err
	}
	if busy != 0 {
		return info, fmt.Errorf("seed checkpoint busy")
	}
	var integrity string
	if err = database.QueryRow(`PRAGMA quick_check`).Scan(&integrity); err != nil {
		return info, fmt.Errorf("seed integrity check: %w", err)
	}
	if integrity != "ok" {
		return info, fmt.Errorf("seed integrity failed: %s", integrity)
	}
	if err = database.QueryRow(`SELECT count(*),coalesce(sum(length(CAST(payload_json AS BLOB))),0) FROM events`).Scan(&info.Events, &info.EventBytes); err != nil {
		return info, err
	}
	if err = database.QueryRow(`SELECT count(*),coalesce(sum(length(CAST(replay_json AS BLOB))),0) FROM request_segments`).Scan(&info.Segments, &info.SegmentBytes); err != nil {
		return info, err
	}
	if err = database.QueryRow(`PRAGMA page_count`).Scan(&info.Pages); err != nil {
		return info, err
	}
	if err = database.QueryRow(`PRAGMA freelist_count`).Scan(&info.FreePages); err != nil {
		return info, err
	}
	// An empty segment stands for the replay in its event, so the hash covers that text and stays comparable with a build that stores it twice.
	rows, err := database.Query(`SELECT s.epoch_id,s.ordinal,s.role,s.replay_json,CASE s.replay_json WHEN '' THEN e.payload_json ELSE '{}' END FROM request_segments s LEFT JOIN events e ON e.id=s.source_event_id ORDER BY s.epoch_id,s.ordinal`)
	if err != nil {
		return info, err
	}
	defer func() { _ = rows.Close() }()
	hash := sha256.New()
	for rows.Next() {
		var epoch, ordinal int64
		var role, replay, payload string
		if err := rows.Scan(&epoch, &ordinal, &role, &replay, &payload); err != nil {
			return info, err
		}
		if replay == "" {
			var turn struct {
				Replay json.RawMessage `json:"replay"`
			}
			if err := json.Unmarshal([]byte(payload), &turn); err != nil {
				return info, err
			}
			replay = string(turn.Replay)
		}
		if err := json.NewEncoder(hash).Encode([]any{epoch, ordinal, role, replay}); err != nil {
			return info, err
		}
	}
	info.ReplayHash = fmt.Sprintf("%x", hash.Sum(nil))
	return info, rows.Err()
}

// quantiles returns the median and the 95th percentile (nearest rank) of values without changing the input. Empty input gives zeros so a case with no successful sample still prints.
func quantiles(values []float64) (float64, float64) {
	if len(values) == 0 {
		return 0, 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	count := len(sorted)
	median := sorted[count/2]
	if count%2 == 0 {
		median = (sorted[count/2-1] + median) / 2
	}
	return median, sorted[int(math.Ceil(.95*float64(count)))-1]
}

// writeJSON stores value as indented JSON with a trailing newline in a file that only the current user can read.
func writeJSON(path string, value any) error {
	content, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(content, '\n'), 0600)
}
