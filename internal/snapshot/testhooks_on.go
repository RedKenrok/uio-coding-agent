//go:build uio_test

package snapshot

import (
	"os"
	"strconv"
)

// effectiveMaximumGitFiles returns MaximumGitFiles, or a lower bound set via UIO_TEST_MAX_GIT_FILES in test builds so end-to-end tests can exercise the Git file limit without creating 100,000 files.
func effectiveMaximumGitFiles() int {
	if raw := os.Getenv("UIO_TEST_MAX_GIT_FILES"); raw != "" {
		if value, err := strconv.Atoi(raw); err == nil && value > 0 {
			return value
		}
	}
	return MaximumGitFiles
}
