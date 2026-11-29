package chops

import (
	"context"
	"errors"
	"fmt"

	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// backfillScope is which Tier-1 tables a ch-backfill run writes.
type backfillScope int

const (
	scopeAll backfillScope = iota
	scopeChanges
	scopeInvocations
)

func backfillScopeOf(changesOnly, invocationsOnly bool) (backfillScope, error) {
	switch {
	case changesOnly && invocationsOnly:
		return scopeAll, errors.New("-changes-only and -invocations-only each write a different single table; pass one")
	case changesOnly:
		return scopeChanges, nil
	case invocationsOnly:
		return scopeInvocations, nil
	}
	return scopeAll, nil
}

func (s backfillScope) desc() string {
	switch s {
	case scopeChanges:
		return " (ledgers + ledger_entry_changes only)"
	case scopeInvocations:
		return " (ledgers + contract_invocations only)"
	case scopeAll:
	}
	return ""
}

// trim drops the rows the scope does not write; the ledgers row always stays as the commit marker.
func (s backfillScope) trim(e clickhouse.LedgerExtract) clickhouse.LedgerExtract {
	switch s {
	case scopeChanges:
		return changesOnlyExtract(e)
	case scopeInvocations:
		return invocationsOnlyExtract(e)
	case scopeAll:
	}
	return e
}

// advanceInvocationsWatermark is clickhouse.AdvanceInvocationsWatermark, a var so the post-walk step is testable
// without a lake.
var advanceInvocationsWatermark = clickhouse.AdvanceInvocationsWatermark

// advanceInvocationsAfterWalk moves the contract_invocations watermark over a completed -from/-to walk that wrote the
// call rows. A refusal for a gap, a skipped prefix or a census mismatch leaves the watermark and exits 0 (the rows
// written are correct); the final stdout line `WATERMARK=advanced|not_advanced …` is what a driver script reads.
func advanceInvocationsAfterWalk(ctx context.Context, chAddr string, scope backfillScope, plan backfillPlan) error {
	if scope == scopeChanges || plan.keep != nil {
		return nil
	}
	truncated, err := advanceInvocationsWatermark(ctx, chAddr, plan.lo, plan.hi)
	switch {
	case err == nil:
		fmt.Printf("WATERMARK=advanced thru=%d truncated_txs=%d\n", plan.hi, truncated)
		return nil
	case errors.Is(err, clickhouse.ErrEntryHistoryHole), errors.Is(err, clickhouse.ErrEntryHistorySkippedPrefix),
		errors.Is(err, clickhouse.ErrInvocationCensusShortfall):
		fmt.Printf("WATERMARK=not_advanced reason=%q\n", err.Error())
		return nil
	}
	return fmt.Errorf("ch-backfill: %s watermark: %w", clickhouse.InvocationsWatermarkName, err)
}

// invocationsLedgersHeld is backfillLedgerCloseTimes's held-ledger answer, a var so the guard is testable.
var invocationsLedgersHeld = backfillLedgerCloseTimes

// requireDerivedLedgers refuses an -invocations-only write over ledgers the lake has no ledgers row for: that row is the
// commit marker, and writing it would claim txs, ops and events that were never derived.
func requireDerivedLedgers(ctx context.Context, chAddr string, scope backfillScope, plan backfillPlan, dryRun bool) error {
	if scope != scopeInvocations || dryRun {
		return nil
	}
	var seqs []uint32
	for seq := uint64(plan.lo); seq <= uint64(plan.hi); seq++ {
		if plan.writes(uint32(seq)) { //nolint:gosec // bounded by plan.hi
			seqs = append(seqs, uint32(seq)) //nolint:gosec // bounded by plan.hi
		}
	}
	held, err := invocationsLedgersHeld(ctx, chAddr, seqs)
	if err != nil {
		return fmt.Errorf("-invocations-only: read the lake's ledgers rows: %w", err)
	}
	var missing []uint32
	for _, s := range seqs {
		if _, ok := held[s]; !ok {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("-invocations-only: %d of %d ledger(s) have no stellar.ledgers row (first %d); run a full ch-backfill over them first",
			len(missing), len(seqs), missing[0])
	}
	return nil
}
