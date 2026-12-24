package chops

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/entryhistory"
	"github.com/Stellar-Index/StellarIndex/internal/ops/opsutil"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// ch-entry-history derives the sponsorship lifecycle (stellar.sponsorship_events) from the paired pre/post images of
// the entry changes that can carry a transition, windowed and resumable via its watermark and never written past the
// entry_index watermark; without -write it only counts. -lending-only derives lending_state_hourly instead.
func chEntryHistory(args []string) error {
	fs := flag.NewFlagSet("ch-entry-history", flag.ContinueOnError)
	chAddr := fs.String("ch-addr", "127.0.0.1:9300", "ClickHouse native address")
	from := fs.Uint("from", 0, "first ledger (0 = resume from the watermark, or -floor-ledger on first run)")
	to := fs.Uint("to", 0, "last ledger (inclusive; 0 = current contiguous lake tip). Always clamped down to the contiguous tip and, with -write, to the entry_index watermark.")
	window := fs.Uint("window", 10_000, "ledgers per derive window")
	floorLedger := fs.Uint("floor-ledger", 1, "first-run start when no watermark exists; clamped up to the lake's first ledger")
	maxDecodeErrs := registerDecodeBudget(fs)
	totalsOnly := fs.Bool("totals-only", false, "refresh only stellar.sponsorship_totals_buckets from the derived events, from its watermark (or -from) through the sponsorship_events watermark (or -to)")
	proof := fs.String("proof", "", "comma-separated accounts: print each one's sponsorship counters against the derived in-force reserves and exit (reads only)")
	lendingOnly := fs.Bool("lending-only", false, "derive only stellar.lending_state_hourly (Blend and BLNT pool and backstop storage, and the Comet pools the backstops hold LP shares of; last change per key per hour) from its lending_state watermark, or the Blend factory genesis on first run, to the contiguous tip in partition-aligned windows; -window does not apply")
	printPrefixes := fs.Bool("print-prefixes", false, "with -lending-only: print the lending registry and key prefixes and exit (reads only)")
	prove := fs.Bool("prove", false, "with -lending-only: check the history against the lake at the watermark (latest row per key, every registered contract's keys, one row per changed key and hour over [-from, -to]) and exit (reads only); a key it could not compare within its bounded lake read is listed and the run exits non-zero as INCOMPLETE")
	lockFile := fs.String("lock-file", "", "flock serialising concurrent -write runs. Empty = "+sponsorshipLockPath+", or "+lendingLockPath+" with -lending-only")
	heartbeat := fs.String("heartbeat", "", "ops-job heartbeat textfile path. Empty = "+opsutil.DefaultTextfileDir+"/ops_job_ch_entry_history.prom (ops_job_ch_entry_history_lending.prom with -lending-only) when that directory exists")
	contracts := fs.String("lending-contract", "", "with -lending-only -from: comma-separated registered contracts; re-derive only their keys over [-from, -to] (at most the watermark), never moving the watermark or the heartbeat, and arming the interest redo only if one is an interest pool")
	var interest interestFlags
	interest.register(fs)
	gate := opsutil.RegisterWriteGate(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *lendingOnly || *printPrefixes || *prove || *contracts != "" || interest != (interestFlags{}) {
		if *lockFile == "" {
			*lockFile = lendingLockPath
		}
		r := lendingRun{
			chAddr: *chAddr, from: uint32(*from), to: uint32(*to), floor: uint32(*floorLedger), dryRun: gate.DryRun(), //nolint:gosec // ledger numbers fit uint32
			lockFile: *lockFile, heartbeat: *heartbeat, printPrefixes: *printPrefixes, prove: *prove, interest: interest,
			contracts: parseCSVList(*contracts),
		}
		return r.start(*lendingOnly, gate)
	}
	if *window == 0 {
		return fmt.Errorf("-window must be > 0")
	}
	if *floorLedger == 0 {
		return fmt.Errorf("-floor-ledger must be > 0 (the genesis ledger is 1)")
	}
	if *proof != "" {
		ctx, cancel := opsutil.SignalContext()
		defer cancel()
		return runSponsorshipProof(ctx, *chAddr, strings.Split(*proof, ","), os.Stdout)
	}
	gate.Banner()
	run := sponsorshipRun{chAddr: *chAddr, from: uint32(*from), to: uint32(*to), window: uint32(*window), floor: uint32(*floorLedger), dryRun: gate.DryRun(), maxDecodeErrs: *maxDecodeErrs} //nolint:gosec // ledger numbers fit uint32
	if run.dryRun {
		return run.exec(*totalsOnly)
	}
	if *lockFile == "" {
		*lockFile = sponsorshipLockPath
	}
	unlock, err := acquireRollupLock(sponsorshipJob, *lockFile)
	if err != nil {
		return err
	}
	defer unlock()
	if *totalsOnly {
		return run.exec(true)
	}
	run.hb = opsutil.NewJobHeartbeat(sponsorshipJob, *heartbeat, nil)
	run.hb.Start()
	err = run.exec(false)
	run.hb.Stop(err == nil)
	return errors.Join(err, run.hb.FinalWriteErr())
}

// sponsorshipJob names the sponsorship derive's lock, heartbeat and log lines.
const sponsorshipJob = "ch-entry-history"

const sponsorshipLockPath = "/var/lib/stellarindex/ch-entry-history.lock"

type sponsorshipRun struct {
	chAddr                  string
	from, to, window, floor uint32
	dryRun                  bool
	maxDecodeErrs           uint64
	hb                      *opsutil.JobHeartbeat // nil in a dry or totals-only run
}

func (r sponsorshipRun) exec(totalsOnly bool) error {
	ctx, cancel := opsutil.SignalContext()
	defer cancel()
	if totalsOnly {
		return runTotalsOnly(ctx, r.chAddr, r.from, r.to, r.window, r.dryRun)
	}

	start, last, err := resolveDeriveRange(ctx, r.chAddr, "ch-entry-history", r.from, r.to, r.floor, clickhouse.SponsorshipWatermark, r.dryRun)
	if err != nil {
		return err
	}
	return r.derive(ctx, start, last)
}

// derive runs [start, last], a -write run clamped to the entry_index watermark.
func (r sponsorshipRun) derive(ctx context.Context, start, last uint32) error {
	st := newEntryHistoryStats()
	limit := "contiguous tip"
	progress := func(uint64, uint32) {}
	if !r.dryRun {
		thru, err := sponsorshipEventsWatermark(ctx, r.chAddr)
		if err != nil {
			return fmt.Errorf("read sponsorship_events watermark: %w", err)
		}
		progress = sponsorshipProgress(r.hb, thru, st)
		// The account route proves in-force sponsorships against the entry index, so the events never run ahead of it.
		idx, err := sponsorshipIndexWatermark(ctx, r.chAddr)
		if err != nil {
			return fmt.Errorf("read entry_index watermark: %w", err)
		}
		if idx < last {
			last, limit = idx, "entry_index watermark"
		}
	}
	if last < start {
		fmt.Fprintf(os.Stderr, "ch-entry-history: nothing to derive (start %d, %s %d)\n", start, limit, last)
		return nil
	}
	if err := runEntryHistory(ctx, r.chAddr, start, last, r.window, r.dryRun, st, progress); err != nil {
		return err
	}
	st.report(start, last)
	return enforceDecodeBudget("ch-entry-history", st.skipped, r.maxDecodeErrs)
}

// sponsorshipProgress reports the watermark thru at once, then each window as its events land. The cursor never reads below the watermark thru, since a re-derive
// under it leaves the table as current as it was; a landed window's skips are counted because no later run revisits them.
func sponsorshipProgress(hb *opsutil.JobHeartbeat, thru uint32, st *entryHistoryStats) func(windows uint64, cursor uint32) {
	const reason = "decode_failed"
	hb.Skipped(reason, 0)
	hb.Progress(0, uint64(thru))
	var reported uint64
	return func(windows uint64, cursor uint32) {
		hb.Progress(windows, uint64(max(cursor, thru)))
		hb.Skipped(reason, st.skipped-reported)
		reported = st.skipped
	}
}

// runEntryHistory derives [start, last] window by window, advancing the
// watermark after each written window, then reporting progress and refreshing its totals buckets.
func runEntryHistory(ctx context.Context, chAddr string, start, last, window uint32, dryRun bool, st *entryHistoryStats, progress func(windows uint64, cursor uint32)) error {
	runStart := time.Now()
	totals := sponsorshipTotalsFollower{addr: chAddr}
	var sweep *supersededSweep
	if !dryRun {
		var err error
		if sweep, err = newSupersededSweep(ctx, chAddr, start); err != nil {
			return err
		}
		if err := totals.start(ctx, start, window); err != nil {
			return err
		}
	}
	var windows uint64
	for lo := start; ; {
		hi := last
		if last-lo >= window {
			hi = lo + window - 1
		}
		n, err := deriveSponsorshipWindow(ctx, chAddr, lo, hi, dryRun, st)
		if err != nil {
			return fmt.Errorf("window [%d,%d]: %w — %s", lo, hi, err, sweep.resumeHint(lo))
		}
		windows++
		if !dryRun {
			if err := landSponsorshipWindow(ctx, chAddr, sweep, lo, hi); err != nil {
				return err
			}
			// Before the totals: the watermark has passed this window, so a totals failure must not hide its skips.
			progress(windows, hi)
			if err := totals.follow(ctx, lo, hi); err != nil {
				return fmt.Errorf("window [%d,%d] totals: %w", lo, hi, err)
			}
		}
		fmt.Fprintf(os.Stderr, "ch-entry-history: window [%d,%d] done — %d sponsorship events (elapsed %s)\n",
			lo, hi, n, time.Since(runStart).Round(time.Second))
		if hi >= last {
			return nil
		}
		lo = hi + 1
	}
}

// landSponsorshipWindow finishes a written window: sweep what it replaced, then advance the watermark.
func landSponsorshipWindow(ctx context.Context, chAddr string, sweep *supersededSweep, lo, hi uint32) error {
	if err := sweep.window(ctx, lo, hi); err != nil {
		return fmt.Errorf("window [%d,%d]: %w — %s", lo, hi, err, sweep.resumeHint(lo))
	}
	if err := setSponsorshipWatermark(ctx, chAddr, lo, hi); err != nil {
		return fmt.Errorf("advance watermark to %d: %w", hi, err)
	}
	return nil
}

// Seams so a window's derive is testable without a live lake.
var (
	streamSponsorshipCandidates = clickhouse.StreamSponsorshipCandidates
	insertSponsorshipEvents     = clickhouse.InsertSponsorshipEvents
	setSponsorshipWatermark     = clickhouse.SetSponsorshipWatermark
	sponsorshipTotalsWatermark  = clickhouse.SponsorshipTotalsWatermark
	sponsorshipEventsWatermark  = clickhouse.SponsorshipWatermark
	sponsorshipIndexWatermark   = clickhouse.EntryIndexWatermark
	sponsorshipServerNow        = clickhouse.ServerNow
	deleteSupersededSponsorship = clickhouse.DeleteSupersededSponsorshipEvents
	refreshSponsorshipTotals    = clickhouse.RefreshSponsorshipTotals
	setSponsorshipTotalsWM      = clickhouse.SetSponsorshipTotalsWatermark
	entryHistoryFlushRowCount   = 50_000
)

// supersededSweep makes a re-derive corrective. An event's row key holds the derived sponsor and a walk position, so
// a re-derive that attributes or numbers it differently leaves the earlier row served beside the new one. After each
// re-derived window is written, the earlier rows it replaced are deleted. A nil sweep is a run that starts above the
// watermark: it deletes nothing, rows a failed run left above the watermark included.
type supersededSweep struct {
	addr string
	// thru is the watermark when the run began: ledgers above it hold no earlier rows, and a tail run may be writing them.
	thru uint32
	// before is the server clock read before this run's first insert; every row this run writes is stamped at or after it.
	before time.Time
}

func newSupersededSweep(ctx context.Context, addr string, start uint32) (*supersededSweep, error) {
	wm, err := sponsorshipEventsWatermark(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("read sponsorship watermark: %w", err)
	}
	if start > wm {
		return nil, nil //nolint:nilnil // nil is the no-sweep run; every method accepts it
	}
	now, err := sponsorshipServerNow(ctx, addr)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(os.Stderr, "ch-entry-history: re-deriving at or below the watermark %d — each earlier row is deleted once this run has rewritten its event\n", wm)
	return &supersededSweep{addr: addr, thru: wm, before: now}, nil
}

// window deletes the earlier rows of [lo, hi] that this run rewrote, and reports the ones it did not.
func (s *supersededSweep) window(ctx context.Context, lo, hi uint32) error {
	if s == nil || lo > s.thru {
		return nil
	}
	kept, err := deleteSupersededSponsorship(ctx, s.addr, lo, min(hi, s.thru), s.before)
	if err != nil {
		return fmt.Errorf("delete superseded events: %w", err)
	}
	if kept > 0 {
		fmt.Fprintf(os.Stderr, "ch-entry-history: window [%d,%d]: %d earlier events have no rewritten counterpart and are KEPT — either this run read less of the lake than the earlier one, or the earlier one derived events that do not exist; check before deleting them by hand\n", lo, hi, kept)
	}
	return nil
}

// resumeHint says how to resume after a failed window. A re-derive's watermark is already past the window, so only
// -from re-runs it.
func (s *supersededSweep) resumeHint(lo uint32) string {
	if s == nil {
		return fmt.Sprintf("resume with -from %d (or no -from: the watermark holds)", lo)
	}
	return fmt.Sprintf("resume with -from %d (a run without -from starts above the watermark and leaves this window half rewritten)", lo)
}

// deriveSponsorshipWindow projects one window, returning the events written (or that would be).
func deriveSponsorshipWindow(ctx context.Context, addr string, lo, hi uint32, dryRun bool, st *entryHistoryStats) (int64, error) {
	p := entryhistory.NewProjector()
	var (
		events  []clickhouse.SponsorshipEvent
		written int64
		skipped uint64
	)
	flush := func() error {
		if !dryRun {
			if _, err := insertSponsorshipEvents(ctx, addr, events); err != nil {
				return err
			}
		}
		written += int64(len(events))
		events = events[:0]
		return nil
	}
	err := streamSponsorshipCandidates(ctx, addr, lo, hi, func(r clickhouse.EntryHistorySourceRow) error {
		evs, err := p.ProjectSponsorships(r)
		if err != nil {
			skipped++
			if skipped <= 3 {
				fmt.Fprintf(os.Stderr, "ch-entry-history: skip ledger %d tx %s op %d change %d: %v\n", r.Ledger, r.TxHash, r.OpIndex, r.ChangeIndex, err)
			}
			return nil
		}
		st.record(evs)
		events = append(events, evs...)
		if len(events) >= entryHistoryFlushRowCount {
			return flush()
		}
		return nil
	})
	if err != nil {
		return written, err
	}
	if err := flush(); err != nil {
		return written, err
	}
	st.preImageMissing += p.PreImageMissing
	if skipped > 0 {
		fmt.Fprintf(os.Stderr, "ch-entry-history: window [%d,%d]: %d changes skipped (decode)\n", lo, hi, skipped)
	}
	st.skipped += skipped
	return written, nil
}

// entryHistoryStats counts the derive's events and what it could not pair or decode.
type entryHistoryStats struct {
	events                   map[string]int64
	skipped, preImageMissing uint64
}

func newEntryHistoryStats() *entryHistoryStats {
	return &entryHistoryStats{events: map[string]int64{}}
}

func (s *entryHistoryStats) record(evs []clickhouse.SponsorshipEvent) {
	for _, e := range evs {
		s.events[e.Event]++
	}
}

func (s *entryHistoryStats) report(from, to uint32) {
	fmt.Fprintf(os.Stderr, "ch-entry-history: [%d,%d] sponsorship events started=%d revoked=%d ended=%d; removals without a pre-image=%d\n",
		from, to, s.events[entryhistory.SponsorshipStarted], s.events[entryhistory.SponsorshipRevoked], s.events[entryhistory.SponsorshipEnded], s.preImageMissing)
	if s.skipped > 0 {
		fmt.Fprintf(os.Stderr, "  skipped (undecodable)=%d\n", s.skipped)
	}
}

// runSponsorshipProof prints, per account, the entry's own sponsorship counters beside the in-force reserves
// derived through the watermark, and whether they agree.
func runSponsorshipProof(ctx context.Context, chAddr string, accounts []string, out io.Writer) error {
	rd, err := clickhouse.NewExplorerReader(ctx, chAddr)
	if err != nil {
		return err
	}
	defer func() { _ = rd.Close() }()
	wm, err := rd.EntryHistoryWatermark(ctx)
	if err != nil {
		return err
	}
	floor, err := rd.EntryHistoryFloor(ctx)
	if err != nil {
		return err
	}
	if floor == 0 || floor > entryhistory.GenesisDeriveFloor {
		// Not a per-account verdict: every account below reads "not comparable" for this reason.
		if _, err := fmt.Fprintf(out, "derive floor %d (0 = unrecorded) is above genesis: in-force reserves are a lower bound\n", floor); err != nil {
			return err
		}
	}
	for _, g := range accounts {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		p, err := sponsorshipProofFor(ctx, rd, g, floor, wm)
		if err != nil {
			return fmt.Errorf("%s: %w", g, err)
		}
		verdict := "not comparable"
		if p.Match != nil {
			verdict = map[bool]string{true: "match", false: "MISMATCH"}[*p.Match]
		}
		if _, err := fmt.Fprintf(out, "%s: entry@%d sponsoring=%d sponsored=%d derived@%d sponsoring=%d sponsored=%d %s\n",
			g, p.LastModifiedLedger, p.NumSponsoring, p.NumSponsored, wm, p.DerivedSponsoring, p.DerivedSponsored, verdict); err != nil {
			return err
		}
	}
	return nil
}

func sponsorshipProofFor(ctx context.Context, rd *clickhouse.ExplorerReader, g string, floor, wm uint32) (entryhistory.SponsorshipProof, error) {
	// Read before the scan, as the cache refresh does, so the stamp never names a ledger later than the entry.
	asOf, _, err := rd.LakeWatermark(ctx)
	if err != nil {
		return entryhistory.SponsorshipProof{}, err
	}
	st, err := rd.AccountState(ctx, g)
	if err != nil {
		return entryhistory.SponsorshipProof{}, err
	}
	st.AsOfLedger = asOf
	sponsoring, err := rd.SponsorshipTotals(ctx, g, clickhouse.SponsorshipSideSponsor, wm)
	if err != nil {
		return entryhistory.SponsorshipProof{}, err
	}
	sponsored, err := rd.SponsorshipTotals(ctx, g, clickhouse.SponsorshipSideSponsored, wm)
	if err != nil {
		return entryhistory.SponsorshipProof{}, err
	}
	return entryhistory.ProveSponsorships(st, floor, wm, sponsoring, sponsored), nil
}

// sponsorshipTotalsFollower keeps the totals buckets in step with the derive. On a host whose events predate the
// buckets the first advance is refused, and it turns off rather than claim buckets with history missing below them.
type sponsorshipTotalsFollower struct {
	addr string
	off  bool
}

// start closes any gap a stopped run left between the totals watermark and the events below the derive's start.
func (f *sponsorshipTotalsFollower) start(ctx context.Context, start, window uint32) error {
	wm, err := sponsorshipTotalsWatermark(ctx, f.addr)
	if err != nil {
		return fmt.Errorf("read sponsorship_totals watermark: %w", err)
	}
	ev, err := sponsorshipEventsWatermark(ctx, f.addr)
	if err != nil {
		return fmt.Errorf("read sponsorship_events watermark: %w", err)
	}
	if end := min(start-1, ev); wm > 0 && wm < end {
		return f.run(ctx, wm+1, end, window)
	}
	return nil
}

func (f *sponsorshipTotalsFollower) follow(ctx context.Context, lo, hi uint32) error {
	if f.off {
		return nil
	}
	err := f.run(ctx, lo, hi, hi-lo+1)
	if errors.Is(err, clickhouse.ErrSponsorshipTotalsUnfilled) {
		f.off = true
		fmt.Fprintf(os.Stderr, "ch-entry-history: sponsorship totals buckets unfilled (%v); fill them with -totals-only -write\n", err)
		return nil
	}
	return err
}

// run refreshes [lo, last] window by window, advancing the totals watermark after each.
func (f *sponsorshipTotalsFollower) run(ctx context.Context, lo, last, window uint32) error {
	for {
		hi := last
		if last-lo >= window {
			hi = lo + window - 1
		}
		if err := refreshSponsorshipTotals(ctx, f.addr, lo, hi); err != nil {
			return err
		}
		if err := setSponsorshipTotalsWM(ctx, f.addr, lo, hi); err != nil {
			return fmt.Errorf("advance sponsorship_totals watermark to %d: %w", hi, err)
		}
		fmt.Fprintf(os.Stderr, "ch-entry-history: totals [%d,%d] done\n", lo, hi)
		if hi >= last {
			return nil
		}
		lo = hi + 1
	}
}

// totalsRange is the ledger range a totals refresh covers: from its own watermark (see resolveStart for the first run) through the
// events watermark, with -from and a lower -to overriding either end.
func totalsRange(wm, ev, from, to, lakeMin uint32) (lo, last uint32) {
	lo, last = resolveStart(wm, 1, lakeMin), ev
	if from > 0 {
		lo = from
	}
	if to > 0 && to < last {
		last = to
	}
	return lo, last
}

// runTotalsOnly fills the totals buckets from already-derived events, resumable from their watermark.
func runTotalsOnly(ctx context.Context, addr string, from, to, window uint32, dryRun bool) error {
	ev, err := sponsorshipEventsWatermark(ctx, addr)
	if err != nil {
		return fmt.Errorf("read sponsorship_events watermark: %w", err)
	}
	wm, err := sponsorshipTotalsWatermark(ctx, addr)
	if err != nil {
		return fmt.Errorf("read sponsorship_totals watermark: %w", err)
	}
	var lakeMin uint32
	if wm == 0 && from == 0 {
		if lakeMin, err = clickhouse.LakeMinLedger(ctx, addr); err != nil {
			return fmt.Errorf("read lake min ledger: %w", err)
		}
	}
	lo, last := totalsRange(wm, ev, from, to, lakeMin)
	if last < lo {
		fmt.Fprintf(os.Stderr, "ch-entry-history: totals: nothing to refresh (from %d, events watermark %d)\n", lo, ev)
		return nil
	}
	if dryRun {
		fmt.Fprintf(os.Stderr, "ch-entry-history: totals: would refresh [%d,%d] in %d-ledger windows\n", lo, last, window)
		return nil
	}
	f := sponsorshipTotalsFollower{addr: addr}
	if err := f.run(ctx, lo, last, window); err != nil {
		return fmt.Errorf("totals: %w — resume with no -from (the watermark holds)", err)
	}
	return nil
}
