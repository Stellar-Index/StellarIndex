package timescale

import (
	"fmt"
	"testing"
	"time"
)

// A pair read empty stays known-empty for the TTL and no longer, and a full cache starts over rather than grow.
func TestOlderTradesEmpty_HoldsForTheTTLAndIsBounded(t *testing.T) {
	// Long enough to span the explorer build that follows the restart warm, short enough to bound how long a backfill stays unseen.
	if olderTradesEmptyTTL < 10*time.Minute || olderTradesEmptyTTL > 15*time.Minute {
		t.Errorf("older-range emptiness is kept for %v; want 10 to 15 minutes", olderTradesEmptyTTL)
	}
	s := &Store{}
	if s.olderTradesKnownEmpty("a") {
		t.Fatal("an unread pair is known empty")
	}
	s.markOlderTradesEmpty("a")
	s.olderTradesEmpty["a"] = time.Now().Add(-olderTradesEmptyTTL + time.Minute)
	if !s.olderTradesKnownEmpty("a") {
		t.Error("a pair read empty inside the TTL is walked again")
	}
	s.olderTradesEmpty["a"] = time.Now().Add(-olderTradesEmptyTTL - time.Second)
	if s.olderTradesKnownEmpty("a") {
		t.Error("a pair read empty longer ago than the TTL is still trusted")
	}
	for i := range olderTradesEmptyMaxEntries + 1 {
		s.markOlderTradesEmpty(fmt.Sprintf("k%d", i))
	}
	if n := len(s.olderTradesEmpty); n > olderTradesEmptyMaxEntries {
		t.Errorf("cache holds %d entries, over its cap of %d", n, olderTradesEmptyMaxEntries)
	}
}
