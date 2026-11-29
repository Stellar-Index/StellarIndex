package chops

import (
	"context"
	"errors"
	"fmt"
	"os"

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
// call rows. A refusal for a gap, a skipped prefix or a census mismatch leaves the watermark and is reported, not
// failed: the rows written are correct, the coverage claim waits for the missing windows.
func advanceInvocationsAfterWalk(ctx context.Context, chAddr string, scope backfillScope, plan backfillPlan) error {
	if scope == scopeChanges || plan.keep != nil {
		return nil
	}
	err := advanceInvocationsWatermark(ctx, chAddr, plan.lo, plan.hi)
	switch {
	case err == nil:
		fmt.Fprintf(os.Stderr, "ch-backfill: %s watermark at or above %d\n", clickhouse.InvocationsWatermarkName, plan.hi)
		return nil
	case errors.Is(err, clickhouse.ErrEntryHistoryHole), errors.Is(err, clickhouse.ErrEntryHistorySkippedPrefix),
		errors.Is(err, clickhouse.ErrInvocationCensusShortfall):
		fmt.Fprintf(os.Stderr, "ch-backfill: %s watermark NOT advanced: %v\n", clickhouse.InvocationsWatermarkName, err)
		return nil
	}
	return fmt.Errorf("ch-backfill: %s watermark: %w", clickhouse.InvocationsWatermarkName, err)
}
