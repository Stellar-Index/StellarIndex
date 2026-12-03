package timescale

import "time"

// Live writes land inside the recent window, so only a backfill or re-derive can fill [since, recent) after a miss; the TTL bounds how
// long that stays unseen (the pair reads as having no last trade). A miss there plans every trades chunk in range (45-140ms a walk
// on r1) and a 100-id batch of dormant pairs runs a score of them, so the TTL spans the explorer build that starts minutes after the
// restart warm asked its batches; the cap holds that build's pairs.
const (
	olderTradesEmptyTTL        = 15 * time.Minute
	olderTradesEmptyMaxEntries = 16384
)

func (s *Store) olderTradesKnownEmpty(key string) bool {
	s.olderTradesMu.Lock()
	defer s.olderTradesMu.Unlock()
	at, ok := s.olderTradesEmpty[key]
	return ok && time.Since(at) < olderTradesEmptyTTL
}

func (s *Store) markOlderTradesEmpty(key string) {
	s.olderTradesMu.Lock()
	defer s.olderTradesMu.Unlock()
	if s.olderTradesEmpty == nil || len(s.olderTradesEmpty) >= olderTradesEmptyMaxEntries {
		s.olderTradesEmpty = map[string]time.Time{}
	}
	s.olderTradesEmpty[key] = time.Now()
}
