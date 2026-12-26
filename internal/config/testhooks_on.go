//go:build uio_test

package config

import (
	"os"
	"strconv"
	"strings"
)

// Only builds with the uio_test build tag contain this file. A release build keeps its fixed bounds and its configured model whatever the environment says. See testhooks_off.go.

// overrideTestModel lets UIO_TEST_MODEL choose the model above the settings files, the way a --model flag would for every command. The end-to-end tests select the fake provider with it, because almost every test writes settings files of its own that do not name a model.
func overrideTestModel(loaded *Loaded) {
	if model, ok := os.LookupEnv("UIO_TEST_MODEL"); ok {
		loaded.Model = model
		loaded.Mark("model", "environment", "UIO_TEST_MODEL")
	}
}

// oiuTestDiscoveryPath lets UIO_TEST_OIU_ENDPOINT isolate end-to-end tests from a developer's real ~/Library/Application Support/oiu/endpoint.json file.
func oiuTestDiscoveryPath() (string, bool) {
	return os.LookupEnv("UIO_TEST_OIU_ENDPOINT")
}

// lowerTestLimits lets UIO_TEST_LIMITS lower the fixed safety bounds, because tests cannot afford to send a mebibyte or wait thirty seconds to reach a bound.
func lowerTestLimits(limits *Limits) {
	limits.lowerLimits(os.Getenv("UIO_TEST_LIMITS"))
}

// lowerLimits lowers the fixed safety bounds from comma-separated name=value pairs, such as "input_bytes=128". Unknown names and values that are not numbers are skipped.
func (limits *Limits) lowerLimits(pairs string) {
	for _, pair := range strings.Split(pairs, ",") {
		name, text, _ := strings.Cut(pair, "=")
		value, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			continue
		}
		switch name {
		case "input_bytes":
			limits.InputBytes = int(value)
		case "tool_output_store_bytes":
			limits.ToolStore = int(value)
		case "tool_output_total_bytes":
			limits.ToolTotal = value
		case "output_files_bytes":
			limits.OutputFiles = value
		case "instructions_bytes":
			limits.Instructions = int(value)
		case "provider_response_bytes":
			limits.ResponseBytes = value
		}
	}
}
