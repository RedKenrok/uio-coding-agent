package main

import (
	"testing"
	"time"
)

// TestCacheReadsAndExpires protects the cache rules the prices rest on: a live prefix is read and renewed by the read, new tokens are written at the lifetime of their breakpoint, and an expired prefix is written again in full.
func TestCacheReadsAndExpires(t *testing.T) {
	stored := cache{}
	short := func(input int64) []breakpoint { return []breakpoint{{position: input, lifetime: 5 * time.Minute}} }
	if usage := stored.request(1000, short(1000)); *usage.Cached != 0 || *usage.CacheWrite5m != 1000 {
		t.Fatalf("cold request: read %d, wrote %d", *usage.Cached, *usage.CacheWrite5m)
	}
	stored.now += 4 * time.Minute
	if usage := stored.request(1200, short(1200)); *usage.Cached != 1000 || *usage.CacheWrite5m != 200 {
		t.Fatalf("warm request: read %d, wrote %d", *usage.Cached, *usage.CacheWrite5m)
	}
	// The read at four minutes renewed the first prefix, so it is alive at eight minutes, while the second one expired.
	stored.now += 6 * time.Minute
	if usage := stored.request(1500, short(1500)); *usage.Cached != 0 || *usage.CacheWrite5m != 1500 {
		t.Fatalf("expired request: read %d, wrote %d", *usage.Cached, *usage.CacheWrite5m)
	}
	mixed := []breakpoint{{position: 1600, lifetime: time.Hour}, {position: 1800, lifetime: 5 * time.Minute}}
	// The one-hour breakpoint misses, so the hit on the five-minute entry does not count and the whole prefix up to it is written at the one-hour price.
	if usage := stored.request(1800, mixed); *usage.Cached != 0 || *usage.CacheWrite1h != 1600 || *usage.CacheWrite5m != 200 {
		t.Fatalf("mixed request: read %d, wrote %d long and %d short", *usage.Cached, *usage.CacheWrite1h, *usage.CacheWrite5m)
	}
}

// TestReadRenewsShorterEntries protects the renewal rule the live check found: reading a long prefix also keeps the shorter entries inside it alive, so the shorter prefix is still read after its own lifetime has passed.
func TestReadRenewsShorterEntries(t *testing.T) {
	stored := cache{}
	both := []breakpoint{{position: 600, lifetime: 5 * time.Minute}, {position: 1000, lifetime: 5 * time.Minute}}
	stored.request(1000, both)
	stored.now += 4 * time.Minute
	if usage := stored.request(1000, both[1:]); *usage.Cached != 1000 {
		t.Fatalf("read of the long prefix: read %d", *usage.Cached)
	}
	stored.now += 4 * time.Minute
	if usage := stored.request(700, []breakpoint{{position: 700, lifetime: 5 * time.Minute}}); *usage.Cached != 600 {
		t.Fatalf("read of the short prefix after eight minutes: read %d", *usage.Cached)
	}
}

// TestLongBreakpointDiscountsShortHit protects the rule for mixed lifetimes: when the one-hour breakpoint of a request misses, a hit on a five-minute entry does not count, so the request reads only up to the last one-hour entry and writes the rest again.
func TestLongBreakpointDiscountsShortHit(t *testing.T) {
	stored := cache{}
	stored.request(160, []breakpoint{{position: 100, lifetime: time.Hour}, {position: 160, lifetime: 5 * time.Minute}})
	stored.now += time.Minute
	usage := stored.request(260, []breakpoint{{position: 200, lifetime: time.Hour}, {position: 260, lifetime: 5 * time.Minute}})
	if *usage.Cached != 100 || *usage.CacheWrite1h != 100 || *usage.CacheWrite5m != 60 {
		t.Fatalf("read %d, wrote %d long and %d short", *usage.Cached, *usage.CacheWrite1h, *usage.CacheWrite5m)
	}
}
