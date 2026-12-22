//go:build !uio_test

package config

// Release builds carry no test hooks. See testhooks_on.go.

// overrideTestModel keeps the configured model without the uio_test build tag.
func overrideTestModel(*Loaded) {}

// lowerTestLimits keeps the fixed safety bounds without the uio_test build tag.
func lowerTestLimits(*Limits) {}

// oiuTestDiscoveryPath uses the real home directory path without the uio_test build tag.
func oiuTestDiscoveryPath() (string, bool) { return "", false }
