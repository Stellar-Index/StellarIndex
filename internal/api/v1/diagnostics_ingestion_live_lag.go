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

// liveLagLookupTimeout bounds the close-time lookups so a slow store cannot hold the snapshot.
const liveLagLookupTimeout = 3 * time.Second

// ledgerCloseLookup resolves a ledger's close time from the lake; *clickhouse.ExplorerReader satisfies it.
type ledgerCloseLookup interface {
	LatestLedgerAtOrBefore(ctx context.Context, maxSeq uint32) (uint32, time.Time, bool, error)
}

// ingestCloseTimes resolves ledgers to the close times the indexer recorded at ingest; *timescale.Store satisfies it.
type ingestCloseTimes interface {
	LedgerCloseTimesAtOrBefore(ctx context.Context, seqs []uint32) (map[uint32]timescale.LedgerClose, error)
}

// overlayLiveLag fills ProcessedLedger, LiveLagSeconds and LiveLagFrom from the cursor rows. Lag is
// asOf (the instant the response publishes as as_of) minus the close time of the processed ledger,
// read from the ingest log in one query. When the log lacks that exact ledger the lake is asked too
// and the later of the two close times wins; both are at or before the processed ledger, so a
// fallback only over-states the lag, never under-states it. A nil cursor list (failed read), no wired source or a
// failed lookup leaves the fields absent.
func (s *Server) overlayLiveLag(ctx context.Context, rows []BackfillCoverageRow, cursors []timescale.Cursor, asOf time.Time) {
	if len(cursors) == 0 {
		return
	}
	exact, _ := s.Cursors.(ingestCloseTimes)
	lake, _ := s.Explorer.(ledgerCloseLookup)
	if exact == nil && lake == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, liveLagLookupTimeout)
	defer cancel()
	if err := applyLiveLag(ctx, rows, cursors, exact, lake, asOf); err != nil {
		s.logger.Warn("diagnostics/ingestion: ledger close-time lookup failed (live lag absent)", "err", err)
	}
}

// applyLiveLag is overlayLiveLag with the clock and readers injected; either reader may be nil. It
// returns the first lookup error; rows it could not resolve keep their fields absent.
func applyLiveLag(ctx context.Context, rows []BackfillCoverageRow, cursors []timescale.Cursor, exact ingestCloseTimes, lake ledgerCloseLookup, now time.Time) error {
	processedLedger := processedLedgers(cursors)
	type target struct {
		row  *BackfillCoverageRow
		seq  uint32
		from string
	}
	var targets []target
	var wanted []uint32
	seen := make(map[uint32]bool)
	for i := range rows {
		row := &rows[i]
		if !row.Applies {
			continue
		}
		seq, from := processedLedger(row.Source)
		if seq == 0 {
			continue
		}
		targets = append(targets, target{row, seq, from})
		if !seen[seq] {
			seen[seq] = true
			wanted = append(wanted, seq)
		}
	}
	closedAt, firstErr := resolveCloseTimes(ctx, wanted, exact, lake)
	for _, t := range targets {
		at := closedAt[t.seq]
		if at == nil {
			continue
		}
		processed := int64(t.seq)
		lag := max(int64(now.Sub(*at)/time.Second), 0)
		t.row.ProcessedLedger = &processed
		t.row.LiveLagSeconds = &lag
		t.row.LiveLagFrom = t.from
	}
	return firstErr
}

// resolveCloseTimes maps each wanted ledger to a close time at or before its own ledger, so the lag
// it yields is exact or an over-statement. Ledgers neither reader resolves are absent; the first
// reader error is returned alongside whatever resolved.
func resolveCloseTimes(ctx context.Context, wanted []uint32, exact ingestCloseTimes, lake ledgerCloseLookup) (map[uint32]*time.Time, error) {
	out, exactRow, firstErr := readIngestCloseTimes(ctx, wanted, exact)
	if lake == nil {
		return out, firstErr
	}
	for _, seq := range wanted {
		if exactRow[seq] {
			continue
		}
		at, err := lookupCloseTime(ctx, lake, seq)
		if err != nil && !errors.Is(err, errNoLakeLedger) && firstErr == nil {
			firstErr = err
		}
		// Both candidates are at or before seq, so the later one is the closer and still never an under-statement.
		if at != nil && (out[seq] == nil || at.After(*out[seq])) {
			out[seq] = at
		}
	}
	return out, firstErr
}

// readIngestCloseTimes resolves wanted through the ingest log; exactRow marks ledgers whose own row was found.
func readIngestCloseTimes(ctx context.Context, wanted []uint32, exact ingestCloseTimes) (out map[uint32]*time.Time, exactRow map[uint32]bool, err error) {
	out = make(map[uint32]*time.Time, len(wanted))
	exactRow = make(map[uint32]bool, len(wanted))
	if exact == nil || len(wanted) == 0 {
		return out, exactRow, nil
	}
	found, err := exact.LedgerCloseTimesAtOrBefore(ctx, wanted)
	for _, seq := range wanted {
		// A row above the requested ledger would under-state the lag.
		if c, ok := found[seq]; ok && c.Seq <= seq && !c.ClosedAt.IsZero() {
			at := c.ClosedAt
			out[seq] = &at
			exactRow[seq] = c.Seq == seq
		}
	}
	return out, exactRow, err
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
