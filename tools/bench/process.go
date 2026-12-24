package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/measure"
)

// processEdges splits the time outside Main from a sample's wall time. The recorder's wall clock start and the launcher's wall clock before exec come from the same machine clock, so their difference is the exec and startup time no in-process timer can see.
func processEdges(report *measure.Report, launched time.Time, wall float64) (*float64, *float64) {
	if report == nil || report.StartUnixNS == 0 {
		return nil, nil
	}
	startup := float64(report.StartUnixNS-launched.UnixNano()) / 1e6
	for _, event := range report.Events {
		if event.Stage == "invocation_complete" {
			exit := wall - startup - float64(event.StartNS)/1e6
			return &startup, &exit
		}
	}
	return &startup, nil
}

// preparationTime reads the milliseconds from the line that -v prints before the first request, such as "local preparation: 7.758ms (request ready)". The presentation layer removes the "uio: " prefix, so the line is matched with or without it. Releases up to v0.1.0 write a space before the unit, and a comparison can run one of them.
func preparationTime(line string) (float64, bool) {
	text, found := strings.CutPrefix(strings.TrimPrefix(line, "uio: "), "local preparation: ")
	if !found {
		return 0, false
	}
	number, _, _ := strings.Cut(text, "ms")
	value, err := strconv.ParseFloat(strings.TrimSpace(number), 64)
	return value, err == nil
}

// packageInit reads the lines GODEBUG=inittrace=1 writes to stderr, such as "init github.com/RedKenrok/uio-coding-agent/internal/output @1.2 ms, 0.30 ms clock, 1024 bytes, 12 allocs", and returns the summed init clock and the latest finish since runtime start.
func packageInit(stderr []byte) (*float64, *float64) {
	var total, end float64
	found := false
	for _, line := range strings.Split(string(stderr), "\n") {
		var name string
		var at, clock float64
		if matched, _ := fmt.Sscanf(line, "init %s @%f ms, %f ms clock", &name, &at, &clock); matched != 3 {
			continue
		}
		found = true
		total += clock
		end = max(end, at+clock)
	}
	if !found {
		return nil, nil
	}
	return &total, &end
}
