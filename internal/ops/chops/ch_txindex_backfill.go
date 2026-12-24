package chops

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/Stellar-Index/StellarIndex/internal/ops/opsutil"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// chTxIndexBackfill fills stellar.tx_hash_lookup (GET /v1/tx/{hash} lookup) from stellar.transactions history in windowed, resumable
// INSERT…SELECT chunks (the tx_hash_lookup_mv MV covers later rows). Run the full backfill alone, under the root-<2G watchdog: heavy CH load
// can wedge the CH log channel on the small root partition. A bare invocation is refused (needs -from, -to or -full); each window prints a
// resume point.
type txIndexBackfillPlan struct {
	chAddr string
	from   uint32
	to     uint32 // 0 = resolve to the contiguous lake tip at run time
	window uint32
	write  bool // -write; without it the run previews the range and fills nothing
}

// coversHistory reports whether a completed run spans genesis→tip, which is
// what the reader's coverage marker asserts.
func (p txIndexBackfillPlan) coversHistory() bool {
	return p.from <= genesisLedger && p.to == 0
}

// parseTxIndexBackfillFlags parses the flags and enforces the safe default of chTxIndexBackfill (no implicit
// full-history run) without touching ClickHouse, so the guard is unit-testable without a lake.
func parseTxIndexBackfillFlags(args []string) (txIndexBackfillPlan, error) {
	fs, gate := opsutil.NewMutatingFlagSet("ch-txindex-backfill")
	chAddr := fs.String("ch-addr", "127.0.0.1:9300", "ClickHouse native address")
	from := fs.Uint("from", 2, "first ledger (inclusive; resume point from a previous run's output)")
	to := fs.Uint("to", 0, "last ledger (inclusive; 0 = the contiguous lake tip from -from)")
	window := fs.Uint("window", 5_000_000, "ledgers per INSERT…SELECT window")
	full := fs.Bool("full", false, "run the ENTIRE history (ledger 2 .. current lake tip, ~10.2B rows). Required to run without an explicit -from/-to, so a bare invocation never starts the full backfill by accident.")
	if err := fs.Parse(args); err != nil {
		return txIndexBackfillPlan{}, err
	}
	if *from == 0 || *window == 0 {
		return txIndexBackfillPlan{}, fmt.Errorf("-from and -window must be > 0")
	}

	if err := opsutil.RequireExplicitRange(fs, *full, "ch-txindex-backfill", "10.2B"); err != nil {
		return txIndexBackfillPlan{}, err
	}
	if err := gate.RequireStatedMode(); err != nil {
		return txIndexBackfillPlan{}, fmt.Errorf("ch-txindex-backfill: %w", err)
	}

	return txIndexBackfillPlan{
		chAddr: *chAddr,
		from:   uint32(*from),
		to:     uint32(*to),
		window: uint32(*window),
		write:  gate.Enabled(),
	}, nil
}

func chTxIndexBackfill(args []string) error {
	plan, err := parseTxIndexBackfillFlags(args)
	if err != nil {
		return err
	}

	ctx, cancel := opsutil.SignalContext()
	defer cancel()

	return runTxIndexBackfill(ctx, plan, func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, "ch-txindex-backfill: "+format+"\n", a...)
	})
}

// Seams so the marker decision is testable without a live lake.
var (
	readTxIndexViews = clickhouse.ReadTxHashLookupViews
	fillTxIndex      = clickhouse.BackfillTxHashIndex
	markTxIndex      = clickhouse.MarkTxHashIndexCovered
)

// runTxIndexBackfill fills the range and, for a full run, writes the marker that makes a lookup miss an authoritative 404. That holds
// only when the same settled views fed the table throughout, so a full run is refused without them.
func runTxIndexBackfill(ctx context.Context, plan txIndexBackfillPlan, logf func(string, ...any)) error {
	resolve := resolveBackfillTop
	var views clickhouse.TxHashLookupViews
	if plan.coversHistory() {
		resolve = resolveHistoryTop
		var err error
		if views, err = readTxIndexViews(ctx, plan.chAddr); err != nil {
			return err
		}
		if !views.Complete {
			return errors.New("a view feeding stellar.tx_hash_lookup is missing, so later transactions would be marked but missing: apply deploy/clickhouse/tx_hash_lookup.sql first")
		}
		if views.Age < viewSettle {
			return fmt.Errorf("the views feeding stellar.tx_hash_lookup are %s old: a ledger written while they were created could be missed, so start %s after creating them", views.Age, viewSettle)
		}
	}
	last, err := resolve(ctx, plan.chAddr, plan.from, plan.to)
	if err != nil {
		return err
	}
	if last < plan.from {
		return fmt.Errorf("-to (%d) is below -from (%d)", last, plan.from)
	}

	verb := "would fill"
	if opsutil.PrintWriteBanner(plan.write) {
		verb = "filling"
	}
	logf("%s stellar.tx_hash_lookup for ledgers %d..%d (window %d) on %s", verb, plan.from, last, plan.window, plan.chAddr)
	if !plan.write {
		return nil
	}
	if err := fillTxIndex(ctx, plan.chAddr, plan.from, last, plan.window, logf); err != nil {
		if plan.coversHistory() {
			return fmt.Errorf("%w; a run resumed with -from writes no coverage marker, so finish with a new -full run", err)
		}
		return err
	}
	if !plan.coversHistory() {
		logf("partial range; coverage marker NOT written: only one uninterrupted run from ledger 2 to the tip writes it")
		return nil
	}
	after, err := readTxIndexViews(ctx, plan.chAddr)
	if err != nil {
		return err
	}
	if !after.Complete || after.Identity != views.Identity {
		return errors.New("a view feeding stellar.tx_hash_lookup was dropped or recreated during the run; coverage marker NOT written, re-run with -full")
	}
	if err := markTxIndex(ctx, plan.chAddr, plan.from, last); err != nil {
		return err
	}
	logf("coverage marker written for ledgers %d..%d", plan.from, last)
	return nil
}
