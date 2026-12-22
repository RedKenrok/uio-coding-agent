//go:build uio_profile

package measure

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"os"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"syscall"
	"time"
)

// StartProfile starts a CPU profile and an execution trace when UIO_PROFILE names a path prefix, and returns the function that finishes them. It writes PREFIX.cpu.pprof, PREFIX.trace and PREFIX.process.json. The variable is removed at once, so Bash tools and subagents started by this invocation do not profile themselves over the same files.
//
// Only builds with the uio_profile tag contain this file: profiling adds the pprof and trace packages and a timer signal to every invocation, which a release must not carry.
func StartProfile() func() {
	prefix := os.Getenv("UIO_PROFILE")
	if prefix == "" {
		return func() {}
	}
	_ = os.Unsetenv("UIO_PROFILE")
	create := func(suffix string) *os.File {
		// O_EXCL keeps a reused prefix from silently mixing two invocations.
		outputFile, err := os.OpenFile(prefix+suffix, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return nil
		}
		return outputFile
	}
	cpuFile, traceFile := create(".cpu.pprof"), create(".trace")
	if cpuFile != nil {
		// pprof fixes 100 Hz, which yields one or two samples in a 20 ms invocation. Setting the runtime rate first makes StartCPUProfile keep 1000 Hz (the runtime prints a warning about it on stderr), and the profile header records the real rate.
		runtime.SetCPUProfileRate(profileHz)
	}
	if cpuFile != nil && pprof.StartCPUProfile(cpuFile) != nil {
		_ = cpuFile.Close()
		cpuFile = nil
	}
	if traceFile != nil && trace.Start(traceFile) != nil {
		_ = traceFile.Close()
		traceFile = nil
	}
	if cpuFile != nil {
		desynchronize()
	}
	return func() {
		if cpuFile != nil {
			pprof.StopCPUProfile()
			_ = cpuFile.Close()
		}
		if traceFile != nil {
			trace.Stop()
			_ = traceFile.Close()
		}
		writeProcess(prefix + ".process.json")
	}
}

// profileHz is the CPU sampling rate of profiling builds.
const profileHz = 1000

// desynchronize burns a random fraction of one sampling period. The profiling timer counts process CPU time from the moment profiling starts, and every invocation runs the same code, so without a random offset each invocation would be sampled at the same points and the merged profile would overweight whatever runs at those points.
func desynchronize() {
	deadline := time.Now().Add(time.Duration(rand.Int64N(int64(time.Second / profileHz))))
	for time.Now().Before(deadline) {
	}
}

// processReport holds the kernel's own accounting for the whole invocation. Page faults and block input show whether data came from the page cache.
type processReport struct {
	UserNS          int64            `json:"user_ns"`
	SystemNS        int64            `json:"system_ns"`
	MinorFaults     int64            `json:"minor_faults"`
	MajorFaults     int64            `json:"major_faults"`
	BlockInput      int64            `json:"block_input"`
	BlockOutput     int64            `json:"block_output"`
	VoluntarySwitch int64            `json:"voluntary_switches"`
	ForcedSwitch    int64            `json:"involuntary_switches"`
	IO              map[string]int64 `json:"proc_self_io,omitempty"`
}

// writeProcess saves the kernel accounting next to the profiles. Failures are ignored because a missing process report must not fail the invocation being measured.
func writeProcess(path string) {
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) != nil {
		return
	}
	report := processReport{
		UserNS: usage.Utime.Nano(), SystemNS: usage.Stime.Nano(),
		MinorFaults: int64(usage.Minflt), MajorFaults: int64(usage.Majflt),
		BlockInput: int64(usage.Inblock), BlockOutput: int64(usage.Oublock),
		VoluntarySwitch: int64(usage.Nvcsw), ForcedSwitch: int64(usage.Nivcsw),
	}
	reportFile, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return
	}
	_ = json.NewEncoder(reportFile).Encode(report)
	_ = reportFile.Close()
}

// profilePhase labels CPU samples taken during a span with its stage, so `go tool pprof -tags` splits CPU time by span, and logs the span edges into the trace. Restoring the labels of ctx ends the label; spans that nest therefore lose the outer label after the inner one ends, which the current spans avoid by not nesting on one goroutine.
func profilePhase(ctx context.Context, stage string) func() {
	pprof.SetGoroutineLabels(pprof.WithLabels(ctx, pprof.Labels("phase", stage)))
	trace.Log(ctx, "begin", stage)
	return func() {
		trace.Log(ctx, "end", stage)
		pprof.SetGoroutineLabels(ctx)
	}
}

// profileMark logs a point in time into the execution trace.
func profileMark(ctx context.Context, stage string) {
	trace.Log(ctx, "mark", stage)
}
