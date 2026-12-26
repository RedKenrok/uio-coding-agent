package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/measure"
)

// measureCLI runs the real CLI binary against the loopback deployment through a recording proxy, in interleaved batches of two settings profiles, and stores one JSON row per run. The proxy is identical for both profiles so only the configuration differs between the arms.
func measureCLI(endpoint, model, out, binary, launcher string) error {
	binary, err := filepath.Abs(binary)
	if err != nil {
		return err
	}
	if launcher != "" {
		launcher, err = filepath.Abs(launcher)
		if err != nil {
			return err
		}
	}
	folder := filepath.Join(out, "cli")
	if err := os.MkdirAll(folder, 0700); err != nil {
		return err
	}
	image, err := os.ReadFile(binary)
	if err != nil {
		return err
	}
	build, err := buildinfo.ReadFile(binary)
	if err != nil {
		return err
	}
	manifest, err := json.MarshalIndent(map[string]any{"binary_sha256": fmt.Sprintf("%x", sha256.Sum256(image)), "build": build, "endpoint": endpoint, "model": model, "request_bound_bytes": 1 << 20, "response_bound_bytes": 8 << 20, "history": "fresh empty seed per invocation", "network": "numeric loopback HTTP via an identical recording proxy in both arms", "server_state": "warm; retained across interleaved batches", "memory_scope": "validated launcher child peak for no-descendant CLI; separate server container peak", "quantiles": "ordinary median and nearest-rank p95; retain three warmups and ten samples per arm per batch"}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(folder, "manifest.json"), manifest, 0600); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(folder, "samples.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	encoder := json.NewEncoder(file)
	var requests atomic.Int64
	var stripUsage atomic.Bool
	var semantic atomic.Value
	semantic.Store("")
	proxy := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, httpRequest *http.Request) {
		requests.Add(1)
		payload, err := io.ReadAll(io.LimitReader(httpRequest.Body, (1<<20)+1))
		if err != nil || len(payload) > 1<<20 {
			http.Error(writer, "request bound", http.StatusBadRequest)
			return
		}
		var request map[string]json.RawMessage
		if json.Unmarshal(payload, &request) != nil {
			http.Error(writer, "request JSON", http.StatusBadRequest)
			return
		}
		// Only the model and messages are hashed: the hash proves that both arms sent the same conversation even when other request fields differ by setting.
		input, err := json.Marshal(map[string]json.RawMessage{"model": request["model"], "messages": request["messages"]})
		if err != nil {
			http.Error(writer, "request JSON", http.StatusBadRequest)
			return
		}
		semantic.Store(fmt.Sprintf("%x", sha256.Sum256(input)))
		upstream, err := http.NewRequestWithContext(httpRequest.Context(), http.MethodPost, endpoint+httpRequest.URL.Path, bytes.NewReader(payload))
		if err != nil {
			http.Error(writer, "upstream request", http.StatusInternalServerError)
			return
		}
		upstream.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(upstream)
		if err != nil {
			http.Error(writer, "upstream unavailable", http.StatusBadGateway)
			return
		}
		defer func() { _ = response.Body.Close() }()
		writer.Header().Set("Content-Type", response.Header.Get("Content-Type"))
		writer.WriteHeader(response.StatusCode)
		// Only the explicit missing-counter variant is transformed; ordinary measurement preserves the streamed bytes.
		scanner := bufio.NewScanner(io.LimitReader(response.Body, (8<<20)+1))
		scanner.Buffer(make([]byte, 4096), 1<<20)
		for scanner.Scan() {
			line := scanner.Text()
			if stripUsage.Load() && strings.HasPrefix(line, "data: ") && line != "data: [DONE]" {
				var event map[string]json.RawMessage
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event) == nil {
					delete(event, "usage")
					encoded, err := json.Marshal(event)
					if err != nil {
						return
					}
					line = "data: " + string(encoded)
				}
			}
			if _, err := fmt.Fprintln(writer, line); err != nil {
				return
			}
			writer.(http.Flusher).Flush()
		}
	}))
	defer proxy.Close()
	root, err := os.MkdirTemp(folder, "workspace-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(root) }()
	expectedInput := ""
	// runSample starts one CLI invocation with a fresh data directory and checks it against the expectations of its profile and usage variant.
	runSample := func(batch, ordinal int, profile string, missing bool) error {
		if err := os.RemoveAll(filepath.Join(root, "data")); err != nil {
			return err
		}
		configFolder := filepath.Join(root, "config", "uio")
		if err := os.MkdirAll(configFolder, 0700); err != nil {
			return err
		}
		settings := fmt.Sprintf("model=%q\neffort=''\n[limits]\nmax_output_tokens=32\n[retention]\nauto_cleanup_hours=0\n[providers.local]\nprotocol='openai-chat'\nbase_url=%q\napi_key_env=''\n[models.%q]\ncontext_window=4096\nmax_output_tokens=512\nefforts=[]\n", "local/"+model, proxy.URL, "local/"+model)
		if profile == "recipe" {
			settings += "[providers.local.chat]\neffort_parameter='disabled'\nparallel_tool_calls=true\ninclude_usage=true\n"
		}
		if profile == "unknown-allowed" {
			settings += "[providers.local.chat]\ninclude_usage=false\n"
		}
		if err := os.WriteFile(filepath.Join(configFolder, "config.toml"), []byte(settings), 0600); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		arguments := []string{"-v", "--json", "--set=tools.enabled=false", "Reply with the single word hello. /no_think"}
		path := binary
		if launcher != "" {
			path = launcher
			arguments = append([]string{binary}, arguments...)
		}
		command := exec.CommandContext(ctx, path, arguments...)
		if launcher != "" {
			command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGTERM) }
			command.WaitDelay = 2 * time.Second
		}
		command.Dir = root
		for _, value := range os.Environ() {
			key, _, _ := strings.Cut(value, "=")
			if key == "HOME" || strings.HasPrefix(key, "XDG_") || strings.HasPrefix(key, "UIO_") || strings.HasSuffix(strings.ToUpper(key), "_PROXY") {
				continue
			}
			command.Env = append(command.Env, value)
		}
		command.Env = append(command.Env, "HOME="+root, "XDG_CONFIG_HOME="+filepath.Join(root, "config"), "UIO_DATA_DIR="+filepath.Join(root, "data"), "UIO_SHELL_KEY=local-cli", "UIO_MEASURE_FD=3")
		read, write, err := os.Pipe()
		if err != nil {
			return err
		}
		command.ExtraFiles = []*os.File{write}
		data := make(chan []byte, 1)
		go func() { measured, _ := io.ReadAll(io.LimitReader(read, 65536)); data <- measured }()
		var stdout, stderr bytes.Buffer
		command.Stdout = &stdout
		command.Stderr = &stderr
		stripUsage.Store(missing)
		before := requests.Load()
		start := time.Now()
		runErr := command.Run()
		elapsed := time.Since(start).Nanoseconds()
		_ = write.Close()
		reportBytes := <-data
		_ = read.Close()
		var report measure.Report
		if err := json.Unmarshal(reportBytes, &report); err != nil {
			return fmt.Errorf("CLI measurement missing: %w", err)
		}
		var response struct {
			Usage    core.Usage `json:"usage"`
			Response string     `json:"response"`
		}
		_ = json.Unmarshal(stdout.Bytes(), &response)
		var residentSetBytes *int64
		for _, line := range strings.Split(stderr.String(), "\n") {
			if value, ok := strings.CutPrefix(line, "uio: launcher child maxrss: "); ok {
				parsed, err := strconv.ParseInt(value, 10, 64)
				if err == nil {
					residentSetBytes = &parsed
				}
			}
		}
		inputHash := semantic.Load().(string)
		row := map[string]any{"batch": batch, "ordinal": ordinal, "profile": profile, "warmup": ordinal < 3, "missing_usage_variant": missing, "process_ns": elapsed, "requests": requests.Load() - before, "metrics": report, "launcher_child_maxrss_bytes": residentSetBytes, "usage": response.Usage, "semantic_input_sha256": inputHash}
		if runErr != nil {
			row["failure"] = runErr.Error() + ": " + stderr.String()
		}
		if err := encoder.Encode(row); err != nil {
			return err
		}
		if expectedInput == "" {
			expectedInput = inputHash
		}
		if inputHash == "" || inputHash != expectedInput {
			return fmt.Errorf("live measurement semantic input changed between restored seeds")
		}
		if missing && profile == "generic" {
			if runErr == nil || requests.Load()-before != 1 {
				return fmt.Errorf("missing usage did not refuse after exactly one live POST: %s", stderr.String())
			}
			return nil
		}
		if runErr != nil {
			return fmt.Errorf("live CLI failed: %w: %s %s", runErr, stderr.String(), stdout.String())
		}
		if requests.Load()-before != 1 || !strings.Contains(strings.ToLower(response.Response), "hello") {
			return fmt.Errorf("live CLI failed: %s %s", stderr.String(), stdout.String())
		}
		if missing == response.Usage.Known() {
			return fmt.Errorf("live usage presence mismatch")
		}
		return nil
	}
	for batch := 1; batch <= 3; batch++ {
		for ordinal := 0; ordinal < 13; ordinal++ {
			profiles := []string{"generic", "recipe"}
			if ordinal%2 == 1 {
				profiles[0], profiles[1] = profiles[1], profiles[0]
			}
			for _, profile := range profiles {
				if err := runSample(batch, ordinal, profile, false); err != nil {
					return err
				}
			}
		}
	}
	if err := runSample(0, 0, "generic", true); err != nil {
		return err
	}
	return runSample(0, 0, "unknown-allowed", true)
}
