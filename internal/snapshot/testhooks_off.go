//go:build !uio_test

package snapshot

// effectiveMaximumGitFiles returns MaximumGitFiles in release builds without reading any test environment variable.
func effectiveMaximumGitFiles() int { return MaximumGitFiles }
