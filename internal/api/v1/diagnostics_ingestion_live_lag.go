package v1

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// Live-lag cursor kinds served as BackfillCoverageRow.LiveLagFrom.
const (
	liveLagFromProjector = "projector"
	liveLagFromIngest    = "ingest"
)

// ingestPassSources have no projector: the dispatcher writes them in the same pass that advances the
// ledgerstream cursor, so that cursor is their processing position. Every other on-chain source
// needs its own ("projector", source) cursor, and without one its lag is unmeasured, not the
// pipeline's.
var ingestPassSources = map[string]bool{"sdex": true, "band": true, "soroswap-router": true}

// liveLagLookupTimeout bounds the close-time lookups so a slow lake cannot hold the snapshot.
const liveLagLookupTimeout = 3 * time.Second

// ledgerCloseLookup resolves a ledger's close time from the lake; *clickhouse.ExplorerReader satisfies it.
type ledgerCloseLookup interface {
	LatestLedgerAtOrBefore(ctx context.Context, maxSeq uint32) (uint32, time.Time, bool, error)
}

// overlayLiveLag fills ProcessedLedger, LiveLagSeconds and LiveLagFrom from the cursor rows. Lag is
// now minus the close time of the newest lake ledger at or before the processed ledger: exact when
// the lake holds that ledger, an over-statement when it trails, never an under-statement. A nil
// cursor list (failed read), an unwired lake or a failed lookup leaves the fields absent.
func (s *Server) overlayLiveLag(ctx context.Context, rows []BackfillCoverageRow, cursors []timescale.Cursor) {
	lake, ok := s.Explorer.(ledgerCloseLookup)
	if !ok || lake == nil || len(cursors) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, liveLagLookupTimeout)
	defer cancel()
	if err := applyLiveLag(ctx, rows, cursors, lake, time.Now()); err != nil {
		s.logger.Warn("diagnostics/ingestion: ledger close-time lookup failed (live lag absent)", "err", err)
	}
}

// applyLiveLag is overlayLiveLag with the clock and lake injected; each distinct ledger is looked up
// once. It returns the first lookup error; rows it could not resolve keep their fields absent.
func applyLiveLag(ctx context.Context, rows []BackfillCoverageRow, cursors []timescale.Cursor, lake ledgerCloseLookup, now time.Time) error {
	processedLedger := processedLedgers(cursors)
	closedAt := make(map[uint32]*time.Time)
	var firstErr error
	for i := range rows {
		if !rows[i].Applies {
			continue
		}
		seq, from := processedLedger(rows[i].Source)
		if seq == 0 {
			continue
		}
		at, seen := closedAt[seq]
		if !seen {
			var err error
			at, err = lookupCloseTime(ctx, lake, seq)
			if err != nil && !errors.Is(err, errNoLakeLedger) && firstErr == nil {
				firstErr = err
			}
			closedAt[seq] = at
		}
		if at == nil {
			continue
		}
		processed := int64(seq)
		lag := max(int64(now.Sub(*at)/time.Second), 0)
		rows[i].ProcessedLedger = &processed
		rows[i].LiveLagSeconds = &lag
		rows[i].LiveLagFrom = from
	}
	return firstErr
}

// processedLedgers returns a resolver from source to its processing cursor's ledger and kind; 0 means none.
func processedLedgers(cursors []timescale.Cursor) func(source string) (uint32, string) {
	projector := make(map[string]uint32)
	var ingest uint32
	for _, c := range cursors {
		switch {
		case c.Source == "projector":
			projector[c.Sub] = c.LastLedger
		case c.Source == "ledgerstream" && c.Sub == "":
			ingest = c.LastLedger
		}
	}
	return func(source string) (uint32, string) {
		if seq := projector[source]; seq != 0 {
			return seq, liveLagFromProjector
		}
		if ingestPassSources[source] {
			return ingest, liveLagFromIngest
		}
		return 0, ""
	}
}

// lookupCloseTime returns nil when the lake has no ledger in the lookback window or the read fails.
func lookupCloseTime(ctx context.Context, lake ledgerCloseLookup, seq uint32) (*time.Time, error) {
	_, at, found, err := lake.LatestLedgerAtOrBefore(ctx, seq)
	switch {
	case err != nil:
		return nil, fmt.Errorf("close time at or before ledger %d: %w", seq, err)
	case !found:
		return nil, errNoLakeLedger
	}
	return &at, nil
}

// errNoLakeLedger marks a lake with no ledger in the lookback window; the row stays unmeasured, not logged.
var errNoLakeLedger = errors.New("no lake ledger in the lookback window")
