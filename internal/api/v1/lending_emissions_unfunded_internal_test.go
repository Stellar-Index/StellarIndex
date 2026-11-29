package v1

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// backfillExplorer serves one pool's emission storage with its backstop's Backfill flag.
type backfillExplorer struct {
	ExplorerReader
	st clickhouse.LendingEmissionsState
}

func (e backfillExplorer) LendingEmissions(context.Context, string, bool) (clickhouse.LendingEmissionsState, error) {
	return e.st, nil
}

func boolRef(b bool) *bool { return &b }

// noDropLending records emitter events and no drop to any backstop.
type noDropLending struct{ LendingReader }

func (noDropLending) BlendEmitterDroppedTo(context.Context, string) (bool, error) { return false, nil }

// failedDropLending's drop read fails.
type failedDropLending struct{ LendingReader }

func (failedDropLending) BlendEmitterDroppedTo(context.Context, string) (bool, error) {
	return false, errors.New("pg down")
}

// TestFundingReason_FailedDropReadDegrades: a failed drop read is backfill_unread AND degraded, so a rollup retries the
// day; a coverage gap is backfill_unread but settled until the sweep re-values it.
func TestFundingReason_FailedDropReadDegrades(t *testing.T) {
	st := clickhouse.LendingEmissionsState{Instance: &clickhouse.PoolInstance{Backstop: blend.MainnetBackstopV21}, BackstopBackfill: boolRef(true)}
	for _, tc := range []struct {
		name     string
		s        *Server
		want     string
		degraded bool
	}{
		{"read failed", &Server{Lending: failedDropLending{}, CompletenessReader: emitterVerified{}}, emissionBackfillUnread, true},
		{"coverage gap", &Server{Lending: noDropLending{}}, emissionBackfillUnread, false},
		{"covered, no drop", &Server{Lending: noDropLending{}, CompletenessReader: emitterVerified{}}, emissionUnfundedCredit, false},
	} {
		tc.s.logger = slog.New(slog.DiscardHandler)
		if why, degraded := tc.s.fundingReasonNow(context.Background(), st, false); why != tc.want || degraded != tc.degraded {
			t.Errorf("%s: %q degraded %v, want %q %v", tc.name, why, degraded, tc.want, tc.degraded)
		}
	}
}

// emitterVerified holds blend_emitter's verdict, verified from its genesis.
type emitterVerified struct{}

func (emitterVerified) ListCompletenessSnapshots(context.Context) ([]timescale.CompletenessSnapshot, error) {
	now := time.Now().UTC()
	return []timescale.CompletenessSnapshot{{
		Source: "blend_emitter", Genesis: 100, ProjectionOK: true, ProjectionVerifiedFrom: 100, ComputedAt: now, ProjectionEvidencedAt: now,
	}}, nil
}

// TestRateYield_UnfundedCreditIsNotYield pins that a pool whose backstop is in backfill (the v2.1 backstop's Backfill =
// true), or whose flag is unread, serves the price-free token rate but no emissions APR, names why, and leaves the net a
// lower bound of the realised rate alone; a backstop out of backfill (V2's Backfill = false) is valued as before.
func TestRateYield_UnfundedCreditIsNotYield(t *testing.T) {
	for _, tc := range []struct {
		name     string
		backstop string
		backfill *bool
		want     string
	}{
		{"v2.1 in backfill", blend.MainnetBackstopV21, boolRef(true), emissionUnfundedCredit},
		{"flag unread", blend.MainnetBackstopV21, nil, emissionBackfillUnread},
		{"V2 out of backfill", blend.MainnetBackstop, boolRef(false), ""},
	} {
		s := &Server{Explorer: backfillExplorer{st: clickhouse.LendingEmissionsState{
			Instance: &clickhouse.PoolInstance{Backstop: tc.backstop}, ReserveList: []string{yieldAsset}, BackstopBackfill: tc.backfill,
		}}, Lending: noDropLending{}, CompletenessReader: emitterVerified{}}
		pr := ratePoolRead{ratePool: ratePool{protocol: blend.SourceName, pool: blend.MainnetPoolV21Fixed}, res: poolReserves{version: blend.PoolV2}}
		var read rateYieldInputs
		s.readYieldEmissions(context.Background(), pr, time.Now(), &read)
		funding := read.price.reason == emissionUnfundedCredit || read.price.reason == emissionBackfillUnread
		if read.emisReason != "" || (tc.want != "" && read.price.reason != tc.want) || (tc.want == "" && funding) {
			t.Fatalf("%s: emisReason %q price reason %q, want price reason %q", tc.name, read.emisReason, read.price.reason, tc.want)
		}
		if tc.want == "" {
			continue
		}
		in := yieldInputs(t) // the golden priced stream, with this read's price verdict
		in.price = read.price
		row, rv, data := yieldReserve()
		sup := rateYield(in, yieldReq, row, rv, data).Supply
		if sup.EmissionsAPR != nil || !ptrIs(sup.EmissionsAPRReason, tc.want) || !ptrIs(sup.EmissionsTokensPer1000USDYear, "3153.6000000") ||
			!ptrIs(sup.NetYield, "0.0608") || !sup.NetLowerBound || len(sup.NetExcluded) != 1 || sup.NetExcluded[0].Reason != tc.want {
			t.Errorf("%s: supply = %+v", tc.name, sup)
		}
	}
}

// TestBackfillWindowVerdict: a window is funded only when the flag is known cleared throughout; an unknown seed or
// change is backfill_unread, any set hour is unfunded_credit, and hours past the history's coverage take today's flag.
func TestBackfillWindowVerdict(t *testing.T) {
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to, covered, stale := from.Add(24*time.Hour), clickhouse.LendingHistoryCoverage{ThroughTime: from.Add(48 * time.Hour)}, clickhouse.LendingHistoryCoverage{ThroughTime: from.Add(time.Hour)}
	on, off := boolRef(true), boolRef(false)
	mid, before, after := from.Add(12*time.Hour), from.Add(-time.Hour), to.Add(time.Hour)
	change := func(at time.Time, v *bool) []clickhouse.BackstopBackfillChange {
		return []clickhouse.BackstopBackfillChange{{CloseTime: at, Value: v}}
	}
	for _, tc := range []struct {
		name string
		h    clickhouse.BackstopBackfillHistory
		now  *bool
		want string
	}{
		{"cleared throughout", clickhouse.BackstopBackfillHistory{Coverage: covered, Seed: off}, on, ""},
		{"set throughout", clickhouse.BackstopBackfillHistory{Coverage: covered, Seed: on}, off, emissionUnfundedCredit},
		{"cleared during", clickhouse.BackstopBackfillHistory{Coverage: covered, Seed: on, Changes: change(mid, off)}, off, emissionUnfundedCredit},
		{"cleared before the bucket", clickhouse.BackstopBackfillHistory{Coverage: covered, Seed: on, Changes: change(before, off)}, off, ""},
		{"set after the bucket", clickhouse.BackstopBackfillHistory{Coverage: covered, Seed: off, Changes: change(after, on)}, on, ""},
		{"no seed", clickhouse.BackstopBackfillHistory{Coverage: covered, Changes: change(mid, off)}, off, emissionBackfillUnread},
		{"undecodable change", clickhouse.BackstopBackfillHistory{Coverage: covered, Seed: off, Changes: change(mid, nil)}, off, emissionBackfillUnread},
		{"tail past coverage set now", clickhouse.BackstopBackfillHistory{Coverage: stale, Seed: off}, on, emissionUnfundedCredit},
		{"tail past coverage unread now", clickhouse.BackstopBackfillHistory{Coverage: stale, Seed: off}, nil, emissionBackfillUnread},
	} {
		if got := backfillWindowVerdict(tc.h, tc.now, from, to); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
