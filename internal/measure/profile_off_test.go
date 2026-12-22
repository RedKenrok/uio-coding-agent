//go:build !uio_profile

package measure

import (
	"os"
	"path/filepath"
	"testing"
)

// TestReleaseIgnoresProfileVariable protects the release promise: a release binary must not write profiles even when the variable is set, because only the uio_profile build links the profiler.
func TestReleaseIgnoresProfileVariable(t *testing.T) {
	prefix := filepath.Join(t.TempDir(), "run")
	t.Setenv("UIO_PROFILE", prefix)
	StartProfile()()
	matches, err := filepath.Glob(prefix + "*")
	if err != nil || len(matches) != 0 {
		t.Fatal(matches, err)
	}
	if _, err := os.Stat(prefix + ".cpu.pprof"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
