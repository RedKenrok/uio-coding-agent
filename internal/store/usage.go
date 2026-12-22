package store

import (
	"database/sql"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// usageAssignments sets the usage columns of a provider_attempts row, in the order usageValues returns them.
const usageAssignments = `input_tokens=?,output_tokens=?,cache_read_tokens=?,cache_write_tokens=?,cache_write_5m_tokens=?,cache_write_1h_tokens=?,uncached_input_tokens=?,reasoning_tokens=?`

// usageSelection reads the usage columns of the provider_attempts row aliased a, in the order usageRow scans them.
const usageSelection = `a.input_tokens,a.output_tokens,a.cache_read_tokens,a.cache_write_tokens,a.cache_write_5m_tokens,a.cache_write_1h_tokens,a.uncached_input_tokens,a.reasoning_tokens`

// usageValues returns the column values for usage. An unreported counter is NULL, so it stays different from a reported zero.
func usageValues(usage core.Usage) []any {
	var input, output any
	if !usage.InputUnknown {
		input = usage.Input
	}
	if !usage.OutputUnknown {
		output = usage.Output
	}
	return []any{input, output, usage.Cached, usage.CacheWrite, usage.CacheWrite5m, usage.CacheWrite1h, usage.Uncached, usage.Reasoning}
}

// usageRow scans the columns usageSelection reads.
type usageRow [8]sql.NullInt64

// targets returns scan destinations for the eight usage columns, in selection order.
func (row *usageRow) targets() []any {
	targets := make([]any, len(row))
	for i := range row {
		targets[i] = &row[i]
	}
	return targets
}

// usage converts the scanned columns to core.Usage. A NULL column becomes an unreported counter, not zero.
func (row usageRow) usage() core.Usage {
	counter := func(value sql.NullInt64) *int64 {
		if !value.Valid {
			return nil
		}
		return &value.Int64
	}
	usage := core.ReportedUsage(counter(row[0]), counter(row[1]))
	usage.Cached, usage.CacheWrite, usage.CacheWrite5m, usage.CacheWrite1h = counter(row[2]), counter(row[3]), counter(row[4]), counter(row[5])
	usage.Uncached, usage.Reasoning = counter(row[6]), counter(row[7])
	return usage
}
