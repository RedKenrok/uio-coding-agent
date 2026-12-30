package bash

import (
	"testing"
	"time"
)

// TestCommandTimeout protects the deadline choice: the configured default, a per-call override in either direction, and refusal of zero, negative and overflowing values.
func TestCommandTimeout(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		fallback time.Duration
		seconds  *int
		want     time.Duration
		invalid  bool
	}{
		{name: "default", want: 300 * time.Second},
		{name: "configured default", fallback: 5 * time.Second, want: 5 * time.Second},
		{name: "shorter override", seconds: new(1), want: time.Second},
		{name: "longer override", fallback: time.Second, seconds: new(120), want: 120 * time.Second},
		{name: "zero", seconds: new(0), invalid: true},
		{name: "negative", seconds: new(-1), invalid: true},
		{name: "overflow", seconds: new(int((1<<63-1)/time.Second) + 1), invalid: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := commandTimeout(testCase.fallback, testCase.seconds)
			if (err != nil) != testCase.invalid || got != testCase.want {
				t.Fatalf("commandTimeout = %v, %v; want %v, invalid=%v", got, err, testCase.want, testCase.invalid)
			}
		})
	}
}
