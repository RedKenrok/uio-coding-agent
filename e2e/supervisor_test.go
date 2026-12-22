package e2e

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestSupervisorReportsStartFailure protects the result of a command whose shell cannot start: the supervisor names the cause in the output and reports 127, as a shell does for a missing program, instead of exiting without a word.
func TestSupervisorReportsStartFailure(t *testing.T) {
	proceedRead, proceedWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	livenessRead, livenessWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	reportRead, reportWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, "__supervise", "uio-test-missing-shell", "-c", "true")
	command.ExtraFiles = []*os.File{proceedRead, livenessRead, reportWrite}
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	for _, childEnd := range []*os.File{proceedRead, livenessRead, reportWrite} {
		_ = childEnd.Close()
	}
	defer func() { _ = livenessWrite.Close() }()
	if _, err = proceedWrite.Write([]byte{0, 0, 0, 0, 1}); err != nil {
		t.Fatal(err)
	}
	report := bufio.NewReader(reportRead)
	started, err := report.ReadByte()
	if err != nil || started != 1 {
		t.Fatal("the supervisor sent no start signal", err)
	}
	code, err := report.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	_ = livenessWrite.Close()
	_ = command.Wait()
	if strings.TrimSpace(code) != "127" || !strings.Contains(output.String(), "uio-test-missing-shell") {
		t.Fatalf("exit status %q, output %q", code, output.String())
	}
}
