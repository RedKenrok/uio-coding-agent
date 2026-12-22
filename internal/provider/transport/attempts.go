package transport

import (
	"encoding/json"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// UsageFields names the counters a protocol reports in the usage object of an error response.
type UsageFields struct {
	Input, Output string
	// Excluded lists counters that a protocol does not include in Input. An error envelope carries no cache subdivision, so its usage is known only when each of these counters is present and zero; otherwise Input would undercount the metered work.
	Excluded []string
}

// errorUsage reads the usage an error response reports, because a failed request may still have been metered. Absent or inconsistent counters stay unknown instead of being guessed.
func errorUsage(body []byte, fields UsageFields) core.Usage {
	unknown := core.ReportedUsage(nil, nil)
	if fields.Input == "" || fields.Output == "" {
		return unknown
	}
	var envelope struct {
		Usage map[string]json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.Usage == nil {
		return unknown
	}
	var input, output *int64
	if json.Unmarshal(envelope.Usage[fields.Input], &input) != nil || json.Unmarshal(envelope.Usage[fields.Output], &output) != nil || input == nil || output == nil || *input < 0 || *output < 0 || *input > 1<<50 || *output > 1<<50 {
		return unknown
	}
	for _, field := range fields.Excluded {
		raw, present := envelope.Usage[field]
		if !present {
			return unknown
		}
		var tokens *int64
		if json.Unmarshal(raw, &tokens) != nil || tokens == nil || *tokens != 0 {
			return unknown
		}
	}
	// Cache subdivisions are not inferred from an error envelope, so dollar estimates can remain unknown.
	return core.ReportedUsage(input, output)
}
