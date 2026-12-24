package chops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/Stellar-Index/StellarIndex/internal/entryhistory"
	"github.com/Stellar-Index/StellarIndex/internal/events"
	"github.com/Stellar-Index/StellarIndex/internal/ops/opsutil"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blnt"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

const (
	ehAlice   = "GAAZI4TCR3TY5OJHCTJC2A4QSY6CJWJH5IAJTGKIN2ER7LBNVKOCCWN7"
	ehBob     = "GBRPYHIL2CI3FNQ4BXLFMNDLFJUNPU2HY3ZMFSHONUCEOASW7QC7OX2H"
	ehIssuer  = "GCEZWKCA5VLDNRLN3RPRJMRZOX3Z6G5CHCGSNFHEYVXM3XOJMDS674JZ"
	ehUSDCID  = "USDC-" + ehIssuer
	ehTxHash  = "aa01"
	ehLedger  = uint32(500)
	ehFeeOpIx = int32(-1)
)

func ehAccount(id string, balance int64, seq int64) xdr.LedgerEntry {
	return xdr.LedgerEntry{Data: xdr.LedgerEntryData{
		Type: xdr.LedgerEntryTypeAccount,
		Account: &xdr.AccountEntry{
			AccountId:  xdr.MustAddress(id),
			Balance:    xdr.Int64(balance),
			SeqNum:     xdr.SequenceNumber(seq),
			Thresholds: xdr.Thresholds{1, 0, 0, 0},
		},
	}}
}

func ehTrustline(holder string, balance int64) xdr.LedgerEntry {
	return xdr.LedgerEntry{Data: xdr.LedgerEntryData{
		Type: xdr.LedgerEntryTypeTrustline,
		TrustLine: &xdr.TrustLineEntry{
			AccountId: xdr.MustAddress(holder),
			Asset:     xdr.MustNewCreditAsset("USDC", ehIssuer).ToTrustLineAsset(),
			Balance:   xdr.Int64(balance),
			Limit:     xdr.Int64(1 << 62),
		},
	}}
}

func ehSponsored(e xdr.LedgerEntry, sponsor string) xdr.LedgerEntry {
	e.Ext = xdr.LedgerEntryExt{V: 1, V1: &xdr.LedgerEntryExtensionV1{SponsoringId: xdr.MustAddressPtr(sponsor)}}
	return e
}

// ehRow is a source row for e; a nil entry is a removal (key only).
func ehRow(t *testing.T, op int32, change uint32, changeType string, key xdr.LedgerEntry, e *xdr.LedgerEntry) clickhouse.EntryHistorySourceRow {
	t.Helper()
	k, err := key.LedgerKey()
	if err != nil {
		t.Fatalf("ledger key: %v", err)
	}
	keyXDR, err := xdr.MarshalBase64(k)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	var entryXDR string
	if e != nil {
		if entryXDR, err = xdr.MarshalBase64(*e); err != nil {
			t.Fatalf("marshal entry: %v", err)
		}
	}
	names := map[xdr.LedgerEntryType]string{
		xdr.LedgerEntryTypeAccount: "account", xdr.LedgerEntryTypeTrustline: "trustline",
		xdr.LedgerEntryTypeOffer: "offer", xdr.LedgerEntryTypeLiquidityPool: "liquidity_pool",
		xdr.LedgerEntryTypeClaimableBalance: "claimable_balance",
	}
	return clickhouse.EntryHistorySourceRow{
		Ledger: ehLedger, CloseTime: time.Unix(1_700_000_000, 0).UTC(), TxHash: ehTxHash, OpIndex: op,
		ChangeIndex: change, ChangeType: changeType, EntryType: names[key.Data.Type], KeyXDR: keyXDR, EntryXDR: entryXDR,
	}
}

func ehProject(t *testing.T, p *entryhistory.Projector, r clickhouse.EntryHistorySourceRow) ([]clickhouse.AccountEntryChange, []clickhouse.AssetEntryChange) {
	t.Helper()
	acc, ast, err := p.Project(r)
	if err != nil {
		t.Fatalf("project %s change %d: %v", r.ChangeType, r.ChangeIndex, err)
	}
	return acc, ast
}

func TestEntryHistoryProjector_FeeChargeIsAChangeWithItsFieldDiff(t *testing.T) {
	p := entryhistory.NewProjector()
	pre, post := ehAccount(ehAlice, 1000, 7), ehAccount(ehAlice, 900, 8)

	acc, ast := ehProject(t, p, ehRow(t, ehFeeOpIx, 0, "state", pre, &pre))
	if len(acc)+len(ast) != 0 {
		t.Fatalf("a 'state' pre-image produced %d/%d rows, want none", len(acc), len(ast))
	}
	acc, ast = ehProject(t, p, ehRow(t, ehFeeOpIx, 1, "updated", post, &post))
	if len(ast) != 0 {
		t.Fatalf("account entry produced %d asset rows, want 0 (native history is account-keyed)", len(ast))
	}
	if len(acc) != 1 {
		t.Fatalf("account rows = %d, want 1 owner row", len(acc))
	}
	r := acc[0]
	if r.Account != ehAlice || r.Role != "owner" || r.Asset != "native" || r.Balance.Int64() != 900 {
		t.Fatalf("owner row = %s/%s/%s/%s, want %s/owner/native/900", r.Account, r.Role, r.Asset, r.Balance, ehAlice)
	}
	if want := []string{"balance", "seq_num"}; !slices.Equal(r.Changed, want) {
		t.Fatalf("changed = %v, want %v", r.Changed, want)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(r.Fields), &fields); err != nil {
		t.Fatalf("fields JSON: %v", err)
	}
	if fields["balance"] != "900" || fields["seq_num"] != "8" {
		t.Fatalf("fields balance/seq_num = %v/%v, want stroop strings 900/8", fields["balance"], fields["seq_num"])
	}
}

func TestEntryHistoryProjector_UnmergedDuplicatesReDeriveIdenticalRows(t *testing.T) {
	// The source is read without FINAL, so an unmerged duplicate arrives as
	// state, state, updated, updated — both updates must pair with the pre-image.
	p := entryhistory.NewProjector()
	pre, post := ehAccount(ehAlice, 1000, 7), ehAccount(ehAlice, 1000, 7)
	post.Data.Account.HomeDomain = "example.com"
	ehProject(t, p, ehRow(t, 0, 0, "state", pre, &pre))
	ehProject(t, p, ehRow(t, 0, 0, "state", pre, &pre))
	first, _ := ehProject(t, p, ehRow(t, 0, 1, "updated", post, &post))
	second, _ := ehProject(t, p, ehRow(t, 0, 1, "updated", post, &post))
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("rows = %d, %d, want 1, 1", len(first), len(second))
	}
	for _, r := range []clickhouse.AccountEntryChange{first[0], second[0]} {
		if !slices.Equal(r.Changed, []string{"home_domain"}) {
			t.Fatalf("changed = %v, want [home_domain] on both duplicates", r.Changed)
		}
	}
}

func TestEntryHistoryProjector_PreImageDoesNotLeakAcrossOperations(t *testing.T) {
	p := entryhistory.NewProjector()
	pre, post := ehAccount(ehAlice, 1000, 7), ehAccount(ehAlice, 900, 7)
	ehProject(t, p, ehRow(t, 0, 0, "state", pre, &pre))
	acc, _ := ehProject(t, p, ehRow(t, 1, 1, "updated", post, &post))
	// With no pre-image in its own op, an update reports every field.
	if len(acc) != 1 || !slices.Contains(acc[0].Changed, "home_domain") || !slices.Contains(acc[0].Changed, "balance") {
		t.Fatalf("changed = %v, want every field (no pre-image in op 1)", acc[0].Changed)
	}
}

func TestEntryHistoryProjector_TrustlineRemovalKeepsOwnerAndHolderAtZero(t *testing.T) {
	tl := ehTrustline(ehBob, 0)
	tl.Data.TrustLine.Limit = 5

	t.Run("with pre-image", func(t *testing.T) {
		p := entryhistory.NewProjector()
		ehProject(t, p, ehRow(t, 0, 0, "state", tl, &tl))
		acc, ast := ehProject(t, p, ehRow(t, 0, 1, "removed", tl, nil))
		ehAssertRemovedTrustline(t, acc, ast)
		var fields map[string]any
		if err := json.Unmarshal([]byte(acc[0].Fields), &fields); err != nil || fields["limit"] != "5" {
			t.Fatalf("removal fields = %s (%v), want the pre-image (limit 5)", acc[0].Fields, err)
		}
	})
	t.Run("key only", func(t *testing.T) {
		acc, ast := ehProject(t, entryhistory.NewProjector(), ehRow(t, 0, 1, "removed", tl, nil))
		ehAssertRemovedTrustline(t, acc, ast)
		if acc[0].Fields != "{}" {
			t.Fatalf("fields = %s, want {} with no image", acc[0].Fields)
		}
	})
}

func ehAssertRemovedTrustline(t *testing.T, acc []clickhouse.AccountEntryChange, ast []clickhouse.AssetEntryChange) {
	t.Helper()
	if len(acc) != 1 || acc[0].Account != ehBob || acc[0].Role != "owner" || acc[0].Asset != ehUSDCID || acc[0].Balance.Sign() != 0 {
		t.Fatalf("account rows = %+v, want one %s owner row on %s at 0", acc, ehBob, ehUSDCID)
	}
	if len(ast) != 1 || ast[0].Asset != ehUSDCID || ast[0].Role != "holder" || ast[0].Account != ehBob || ast[0].Balance.Sign() != 0 {
		t.Fatalf("asset rows = %+v, want one %s holder row for %s at 0", ast, ehUSDCID, ehBob)
	}
}

func TestEntryHistoryProjector_RevokedSponsorStillSeesTheChange(t *testing.T) {
	p := entryhistory.NewProjector()
	pre := ehSponsored(ehTrustline(ehBob, 10), ehAlice)
	post := ehTrustline(ehBob, 10)
	ehProject(t, p, ehRow(t, 0, 0, "state", pre, &pre))
	acc, ast := ehProject(t, p, ehRow(t, 0, 1, "updated", post, &post))
	var sponsorRow *clickhouse.AccountEntryChange
	for i := range acc {
		if acc[i].Account == ehAlice && acc[i].Role == "sponsor" {
			sponsorRow = &acc[i]
		}
	}
	if sponsorRow == nil {
		t.Fatalf("account rows = %+v, want a sponsor row for %s (sponsorship revoked)", acc, ehAlice)
	}
	if !slices.Equal(sponsorRow.Changed, []string{"sponsor"}) {
		t.Fatalf("changed = %v, want [sponsor]", sponsorRow.Changed)
	}
	if len(ast) != 1 || ast[0].Balance.Int64() != 10 {
		t.Fatalf("asset rows = %+v, want one holder row at 10", ast)
	}
}

func TestEntryHistoryProjector_OfferAndPoolFanOutToEveryAsset(t *testing.T) {
	usdc := xdr.MustNewCreditAsset("USDC", ehIssuer)
	offer := xdr.LedgerEntry{Data: xdr.LedgerEntryData{Type: xdr.LedgerEntryTypeOffer, Offer: &xdr.OfferEntry{
		SellerId: xdr.MustAddress(ehAlice), OfferId: 9, Selling: usdc, Buying: xdr.MustNewNativeAsset(),
		Amount: 50, Price: xdr.Price{N: 1, D: 2},
	}}}
	acc, ast := ehProject(t, entryhistory.NewProjector(), ehRow(t, 0, 0, "created", offer, &offer))
	if len(acc) != 1 || acc[0].Role != "owner" || acc[0].Changed != nil {
		t.Fatalf("offer account rows = %+v, want one owner row with no changed list", acc)
	}
	got := map[string]string{}
	for _, a := range ast {
		got[a.Role] = a.Asset
	}
	if got["selling"] != ehUSDCID || got["buying"] != "native" || len(ast) != 2 {
		t.Fatalf("offer asset rows = %v, want selling %s and buying native", got, ehUSDCID)
	}

	pool := xdr.LedgerEntry{Data: xdr.LedgerEntryData{Type: xdr.LedgerEntryTypeLiquidityPool, LiquidityPool: &xdr.LiquidityPoolEntry{
		LiquidityPoolId: xdr.PoolId{0xab},
		Body: xdr.LiquidityPoolEntryBody{Type: xdr.LiquidityPoolTypeLiquidityPoolConstantProduct, ConstantProduct: &xdr.LiquidityPoolEntryConstantProduct{
			Params:   xdr.LiquidityPoolConstantProductParameters{AssetA: xdr.MustNewNativeAsset(), AssetB: usdc, Fee: 30},
			ReserveA: 100, ReserveB: 200, TotalPoolShares: 300,
		}},
	}}}
	acc, ast = ehProject(t, entryhistory.NewProjector(), ehRow(t, 0, 0, "created", pool, &pool))
	if len(acc) != 0 {
		t.Fatalf("pool account rows = %+v, want none", acc)
	}
	bal := map[string]int64{}
	for _, a := range ast {
		bal[a.Role+":"+a.Asset] = a.Balance.Int64()
	}
	poolKey := "pool:pool:ab" + strings.Repeat("0", 62)
	if len(ast) != 3 || bal["reserve_a:native"] != 100 || bal["reserve_b:"+ehUSDCID] != 200 || bal[poolKey] != 300 {
		t.Fatalf("pool asset rows = %v, want reserve_a native 100, reserve_b %s 200, %s 300", bal, ehUSDCID, poolKey)
	}
}

func TestEntryHistoryProjector_ClaimableBalanceReachesClaimantsAndSponsor(t *testing.T) {
	cb := ehSponsored(xdr.LedgerEntry{Data: xdr.LedgerEntryData{Type: xdr.LedgerEntryTypeClaimableBalance, ClaimableBalance: &xdr.ClaimableBalanceEntry{
		BalanceId: xdr.ClaimableBalanceId{Type: xdr.ClaimableBalanceIdTypeClaimableBalanceIdTypeV0, V0: &xdr.Hash{1}},
		Claimants: []xdr.Claimant{{Type: xdr.ClaimantTypeClaimantTypeV0, V0: &xdr.ClaimantV0{
			Destination: xdr.MustAddress(ehBob), Predicate: xdr.ClaimPredicate{Type: xdr.ClaimPredicateTypeClaimPredicateUnconditional},
		}}},
		Asset: xdr.MustNewCreditAsset("USDC", ehIssuer), Amount: 70,
	}}}, ehAlice)
	acc, ast := ehProject(t, entryhistory.NewProjector(), ehRow(t, 0, 0, "created", cb, &cb))
	roles := map[string]string{}
	for _, a := range acc {
		roles[a.Role] = a.Account
		if a.Role == "claimant" && (a.Asset != ehUSDCID || a.Balance.Int64() != 70) {
			t.Fatalf("claimant row asset/balance = %s/%s, want %s/70", a.Asset, a.Balance, ehUSDCID)
		}
	}
	if len(acc) != 2 || roles["claimant"] != ehBob || roles["sponsor"] != ehAlice {
		t.Fatalf("account roles = %v, want claimant %s and sponsor %s", roles, ehBob, ehAlice)
	}
	if len(ast) != 1 || ast[0].Role != "claimable" || ast[0].Account != ehAlice || ast[0].Balance.Int64() != 70 {
		t.Fatalf("asset rows = %+v, want one claimable row sponsored by %s at 70", ast, ehAlice)
	}
}

// TestRunEntryHistory_WritesOnlySponsorshipEvents pins the derive's write set: a window's paired images yield
// sponsorship rows alone, and the watermark advances to the window's end.
func TestRunEntryHistory_WritesOnlySponsorshipEvents(t *testing.T) {
	tl := ehSponsored(ehTrustline(ehBob, 5), ehAlice)
	acct := ehAccount(ehAlice, 100, 1)
	src := []clickhouse.EntryHistorySourceRow{
		ehRow(t, 0, 0, "created", tl, &tl),     // a sponsored trustline appears: started
		ehRow(t, 0, 1, "updated", acct, &acct), // an unsponsored account change: nothing
	}
	origStream, origInsert, origSet := streamSponsorshipCandidates, insertSponsorshipEvents, setSponsorshipWatermark
	t.Cleanup(func() {
		streamSponsorshipCandidates, insertSponsorshipEvents, setSponsorshipWatermark = origStream, origInsert, origSet
	})
	streamSponsorshipCandidates = func(_ context.Context, _ string, _, _ uint32, fn func(clickhouse.EntryHistorySourceRow) error) error {
		for _, r := range src {
			if err := fn(r); err != nil {
				return err
			}
		}
		return nil
	}
	var inserted []clickhouse.SponsorshipEvent
	insertSponsorshipEvents = func(_ context.Context, _ string, rows []clickhouse.SponsorshipEvent) (int64, error) {
		inserted = append(inserted, rows...)
		return int64(len(rows)), nil
	}
	var wm [2]uint32
	setSponsorshipWatermark = func(_ context.Context, _ string, from, thru uint32) error {
		wm = [2]uint32{from, thru}
		return nil
	}
	totals := stubSponsorshipTotals(t, 0, nil)
	st := newEntryHistoryStats()
	if err := runEntryHistory(context.Background(), "unused", ehLedger, ehLedger+2, 10, false, st, func(uint64, uint32) {}); err != nil {
		t.Fatalf("runEntryHistory: %v", err)
	}
	if len(inserted) != 1 || inserted[0].Sponsor != ehAlice || inserted[0].Sponsored != ehBob ||
		inserted[0].Kind != "trustline" || inserted[0].KeyID != ehUSDCID || inserted[0].Event != entryhistory.SponsorshipStarted {
		t.Fatalf("inserted = %+v, want one started trustline sponsorship of %s by %s", inserted, ehBob, ehAlice)
	}
	if wm != [2]uint32{ehLedger, ehLedger + 2} || st.events[entryhistory.SponsorshipStarted] != 1 {
		t.Fatalf("watermark window = %v, started = %d; want [%d %d] and 1", wm, st.events[entryhistory.SponsorshipStarted], ehLedger, ehLedger+2)
	}
	if want := [][2]uint32{{ehLedger, ehLedger + 2}}; !slices.Equal(totals.refreshed, want) || !slices.Equal(totals.advanced, want) {
		t.Fatalf("totals refreshed %v advanced %v, want both %v", totals.refreshed, totals.advanced, want)
	}
}

// A re-derive sweeps each window after rewriting it and only up to the watermark the run started from, with the
// server clock it read before its first insert. A run that starts above the watermark sweeps nothing.
func TestRunEntryHistory_ReDeriveDeletesSupersededRows(t *testing.T) {
	cutoff := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	type del struct {
		lo, hi   uint32
		inserted int
	}
	for name, tc := range map[string]struct {
		watermark  uint32
		start      uint32
		wantSweeps []del
	}{
		"re-derive below the watermark": {watermark: 14, start: 10, wantSweeps: []del{{10, 12, 1}, {13, 14, 2}}},
		"tail run above the watermark":  {watermark: 9, start: 10},
	} {
		t.Run(name, func(t *testing.T) {
			tl := ehSponsored(ehTrustline(ehBob, 5), ehAlice)
			row := ehRow(t, 0, 0, "created", tl, &tl)
			origStream, origInsert, origSet, origNow, origDel := streamSponsorshipCandidates, insertSponsorshipEvents, setSponsorshipWatermark, sponsorshipServerNow, deleteSupersededSponsorship
			t.Cleanup(func() {
				streamSponsorshipCandidates, insertSponsorshipEvents, setSponsorshipWatermark, sponsorshipServerNow, deleteSupersededSponsorship = origStream, origInsert, origSet, origNow, origDel
			})
			streamSponsorshipCandidates = func(_ context.Context, _ string, _, _ uint32, fn func(clickhouse.EntryHistorySourceRow) error) error {
				return fn(row)
			}
			inserted := 0
			insertSponsorshipEvents = func(_ context.Context, _ string, rows []clickhouse.SponsorshipEvent) (int64, error) {
				inserted += len(rows)
				return int64(len(rows)), nil
			}
			setSponsorshipWatermark = func(context.Context, string, uint32, uint32) error { return nil }
			sponsorshipServerNow = func(context.Context, string) (time.Time, error) {
				if inserted != 0 {
					t.Errorf("server clock read after %d rows were inserted; a cutoff later than this run's first row deletes its own rows", inserted)
				}
				return cutoff, nil
			}
			var sweeps []del
			deleteSupersededSponsorship = func(_ context.Context, _ string, lo, hi uint32, before time.Time) (uint64, error) {
				if !before.Equal(cutoff) {
					t.Errorf("delete before %s, want the clock read before the run's first insert %s", before, cutoff)
				}
				sweeps = append(sweeps, del{lo, hi, inserted})
				return 0, nil
			}
			stubSponsorshipTotals(t, 0, nil).events = tc.watermark

			var windows uint64
			var cursor uint32
			progress := func(w uint64, c uint32) { windows, cursor = w, c }
			if err := runEntryHistory(context.Background(), "unused", tc.start, 16, 3, false, newEntryHistoryStats(), progress); err != nil {
				t.Fatalf("runEntryHistory: %v", err)
			}
			if !slices.Equal(sweeps, tc.wantSweeps) {
				t.Fatalf("deletes (lo, hi, rows inserted so far) = %v, want %v", sweeps, tc.wantSweeps)
			}
			if want := uint64(16-tc.start)/3 + 1; windows != want || cursor != 16 {
				t.Errorf("last progress = %d windows through %d, want %d through 16", windows, cursor, want)
			}
		})
	}
}

type totalsCalls struct {
	refreshed, advanced [][2]uint32
	events              uint32
}

// stubSponsorshipTotals fakes the totals seams: the watermark reads as wm and every advance returns advanceErr.
func stubSponsorshipTotals(t *testing.T, wm uint32, advanceErr error) *totalsCalls {
	t.Helper()
	origWM, origEv, origRefresh, origSet := sponsorshipTotalsWatermark, sponsorshipEventsWatermark, refreshSponsorshipTotals, setSponsorshipTotalsWM
	t.Cleanup(func() {
		sponsorshipTotalsWatermark, sponsorshipEventsWatermark, refreshSponsorshipTotals, setSponsorshipTotalsWM = origWM, origEv, origRefresh, origSet
	})
	c := &totalsCalls{}
	sponsorshipTotalsWatermark = func(context.Context, string) (uint32, error) { return wm, nil }
	sponsorshipEventsWatermark = func(context.Context, string) (uint32, error) { return c.events, nil }
	refreshSponsorshipTotals = func(_ context.Context, _ string, lo, hi uint32) error {
		c.refreshed = append(c.refreshed, [2]uint32{lo, hi})
		return nil
	}
	setSponsorshipTotalsWM = func(_ context.Context, _ string, lo, hi uint32) error {
		if advanceErr != nil {
			return advanceErr
		}
		c.advanced = append(c.advanced, [2]uint32{lo, hi})
		return nil
	}
	return c
}

func TestSponsorshipTotalsFollower_ClosesTheGapThenFollowsEachWindow(t *testing.T) {
	c := stubSponsorshipTotals(t, 100, nil)
	c.events = 130
	f := sponsorshipTotalsFollower{addr: "unused"}
	if err := f.start(context.Background(), 131, 10); err != nil {
		t.Fatal(err)
	}
	if err := f.follow(context.Background(), 131, 140); err != nil {
		t.Fatal(err)
	}
	want := [][2]uint32{{101, 110}, {111, 120}, {121, 130}, {131, 140}}
	if !slices.Equal(c.refreshed, want) || !slices.Equal(c.advanced, want) {
		t.Fatalf("refreshed %v advanced %v, want both %v", c.refreshed, c.advanced, want)
	}
}

func TestSponsorshipTotalsFollower_UnfilledBucketsTurnItOffWithoutFailingTheDerive(t *testing.T) {
	c := stubSponsorshipTotals(t, 0, fmt.Errorf("wrapped: %w", clickhouse.ErrSponsorshipTotalsUnfilled))
	f := sponsorshipTotalsFollower{addr: "unused"}
	if err := f.start(context.Background(), 500, 10); err != nil {
		t.Fatal(err)
	}
	for _, w := range [][2]uint32{{500, 509}, {510, 519}} {
		if err := f.follow(context.Background(), w[0], w[1]); err != nil {
			t.Fatalf("follow %v: %v", w, err)
		}
	}
	if len(c.refreshed) != 1 || len(c.advanced) != 0 {
		t.Fatalf("refreshed %v advanced %v: want one refused attempt, then off", c.refreshed, c.advanced)
	}
}

func TestSponsorshipTotalsFollower_OtherAdvanceErrorsFail(t *testing.T) {
	stubSponsorshipTotals(t, 0, clickhouse.ErrSponsorshipTotalsAheadOfEvents)
	f := sponsorshipTotalsFollower{addr: "unused"}
	if err := f.follow(context.Background(), 1, 10); !errors.Is(err, clickhouse.ErrSponsorshipTotalsAheadOfEvents) {
		t.Fatalf("err = %v, want ErrSponsorshipTotalsAheadOfEvents", err)
	}
}

func TestSponsorshipTotalsFollower_GapStopsAtTheEventsWatermark(t *testing.T) {
	c := stubSponsorshipTotals(t, 100, nil)
	c.events = 105
	f := sponsorshipTotalsFollower{addr: "unused"}
	if err := f.start(context.Background(), 131, 10); err != nil {
		t.Fatal(err)
	}
	if want := [][2]uint32{{101, 105}}; !slices.Equal(c.refreshed, want) {
		t.Fatalf("refreshed %v, want %v", c.refreshed, want)
	}
}

// A lake has no ledger 1, so a first totals refresh that starts there is refused as a hole forever.
func TestTotalsRange_FirstRunStartsAtTheLakeFloor(t *testing.T) {
	cases := []struct {
		name                      string
		wm, ev, from, to, lakeMin uint32
		wantLo, wantLast          uint32
	}{
		{name: "first run starts at the lake's first ledger", ev: 65_155_190, lakeMin: 2, wantLo: 2, wantLast: 65_155_190},
		{name: "resume ignores the lake floor", wm: 500, ev: 900, lakeMin: 2, wantLo: 501, wantLast: 900},
		{name: "explicit from wins", ev: 900, from: 40, lakeMin: 2, wantLo: 40, wantLast: 900},
		{name: "to below the events watermark clamps", wm: 500, ev: 900, to: 700, lakeMin: 2, wantLo: 501, wantLast: 700},
		{name: "to above the events watermark does not extend", wm: 500, ev: 900, to: 5000, lakeMin: 2, wantLo: 501, wantLast: 900},
	}
	for _, tc := range cases {
		lo, last := totalsRange(tc.wm, tc.ev, tc.from, tc.to, tc.lakeMin)
		if lo != tc.wantLo || last != tc.wantLast {
			t.Errorf("%s: totalsRange = [%d,%d], want [%d,%d]", tc.name, lo, last, tc.wantLo, tc.wantLast)
		}
	}
}

func TestLendingWindowEnd_StopsAtWindowsAndLast(t *testing.T) {
	for _, tc := range []struct{ lo, last, want uint32 }{
		{51_499_546, 70_000_000, 51_499_999},
		{52_000_000, 70_000_000, 52_099_999},
		{52_900_000, 70_000_000, 52_999_999},
		{69_999_999, 70_000_000, 69_999_999},
		{70_000_000, 70_000_123, 70_000_123},
		{4_294_900_000, 4_294_967_295, 4_294_967_295},
	} {
		got := lendingWindowEnd(tc.lo, tc.last)
		if got != tc.want {
			t.Errorf("lendingWindowEnd(%d, %d) = %d, want %d", tc.lo, tc.last, got, tc.want)
		}
		if got/1_000_000 != tc.lo/1_000_000 {
			t.Errorf("window [%d,%d] spans two lake partitions", tc.lo, got)
		}
	}
}

func TestLendingPoolFromDeploy_RealBLNTEvent(t *testing.T) {
	raw, err := os.ReadFile("../../../test/fixtures/blnt/985d7eda4b610f28103edcb28faa52408169f455ac9a880c4a39f58ecc0c2135/deploy_factory_65134362_db1ff1407551_0_CAKLFW.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		ContractID string   `json:"contract_id"`
		Ledger     uint32   `json:"ledger"`
		TxHash     string   `json:"tx_hash"`
		Topics     []string `json:"topics"`
		Value      string   `json:"value"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	ev := events.Event{
		Type: "contract", ContractID: f.ContractID, Ledger: f.Ledger, TxHash: f.TxHash,
		LedgerClosedAt: "2026-10-25T19:46:33Z", Topic: f.Topics, Value: f.Value, InSuccessfulContractCall: true,
	}
	got, err := lendingPoolFromDeploy(ev)
	if err != nil {
		t.Fatal(err)
	}
	if got.Protocol != clickhouse.LendingBLNT || got.Backstop || got.Deployed != f.Ledger || !slices.Contains(blnt.MainnetGatedSet(), got.ID) {
		t.Fatalf("BLNT deploy = %+v, want a known BLNT pool", got)
	}
	// The Blend factories emit the same deploy shape; the factory alone fixes the protocol.
	for factory, want := range map[string]string{
		blend.MainnetPoolFactoryV1: clickhouse.LendingBlendV1, blend.MainnetPoolFactory: clickhouse.LendingBlendV2,
		blend.MainnetPoolFactoryV21: clickhouse.LendingBlendV2, // the V2 pool WASM behind its own backstop
	} {
		ev.ContractID = factory
		c, err := lendingPoolFromDeploy(ev)
		if err != nil || c.Protocol != want || c.ID != got.ID {
			t.Errorf("%s deploy = %+v, %v; want %s %s", factory, c, err, want, got.ID)
		}
	}
	ev.ContractID = blnt.MainnetBackstop
	if _, err := lendingPoolFromDeploy(ev); err == nil {
		t.Error("a deploy from a non-factory contract was accepted")
	}
}

// heartbeatValue is the last sample of metric in a heartbeat textfile, "" when absent.
func heartbeatValue(t *testing.T, file, metric string) string {
	t.Helper()
	b, err := os.ReadFile(file) //nolint:gosec // a path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, metric+"{") {
			got = line[strings.LastIndex(line, " ")+1:]
		}
	}
	return got
}

// TestSponsorshipDerive_Heartbeat pins what the lag and skipped-record alerts read from the heartbeat file.
func TestSponsorshipDerive_Heartbeat(t *testing.T) {
	const thru = 5000
	totalsDown := errors.New("totals down")
	bad := clickhouse.EntryHistorySourceRow{} // no entry image: the projector refuses it
	for _, tc := range []struct {
		name        string
		start, last uint32
		index       uint32
		totals      error
		wantErr     string
		cursor      string
		skipped     string
	}{
		{"nothing to derive reports the watermark", thru + 1, thru, thru, nil, "", "5000", "0"},
		{"a re-derive below the watermark still reports it", 100, 109, thru, nil, "skipped as undecodable", "5000", "1"},
		{"a catch-up stops at the index and reports it", thru + 1, thru + 50, thru + 20, nil, "skipped as undecodable", "5020", "2"},
		{"a totals failure keeps the landed window's skip", thru + 1, thru + 10, thru + 20, totalsDown, "totals down", "5010", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origStream, origInsert, origSet, origNow, origDel, origIdx := streamSponsorshipCandidates, insertSponsorshipEvents, setSponsorshipWatermark, sponsorshipServerNow, deleteSupersededSponsorship, sponsorshipIndexWatermark
			t.Cleanup(func() {
				streamSponsorshipCandidates, insertSponsorshipEvents, setSponsorshipWatermark, sponsorshipServerNow, deleteSupersededSponsorship, sponsorshipIndexWatermark = origStream, origInsert, origSet, origNow, origDel, origIdx
			})
			streamSponsorshipCandidates = func(_ context.Context, _ string, _, _ uint32, fn func(clickhouse.EntryHistorySourceRow) error) error {
				return fn(bad)
			}
			insertSponsorshipEvents = func(_ context.Context, _ string, rows []clickhouse.SponsorshipEvent) (int64, error) {
				return int64(len(rows)), nil
			}
			setSponsorshipWatermark = func(context.Context, string, uint32, uint32) error { return nil }
			sponsorshipServerNow = func(context.Context, string) (time.Time, error) { return time.Time{}, nil }
			deleteSupersededSponsorship = func(context.Context, string, uint32, uint32, time.Time) (uint64, error) { return 0, nil }
			sponsorshipIndexWatermark = func(context.Context, string) (uint32, error) { return tc.index, nil }
			stubSponsorshipTotals(t, 0, tc.totals).events = thru

			file := filepath.Join(t.TempDir(), "hb.prom")
			r := sponsorshipRun{chAddr: "unused", window: 10, hb: opsutil.NewJobHeartbeat(sponsorshipJob, file, nil)}
			r.hb.Start()
			err := r.derive(context.Background(), tc.start, tc.last)
			r.hb.Stop(err == nil)
			if (tc.wantErr == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("derive = %v, want %q", err, tc.wantErr)
			}
			if got := heartbeatValue(t, file, "stellarindex_ops_job_progress_cursor"); got != tc.cursor {
				t.Errorf("cursor = %q, want %s", got, tc.cursor)
			}
			if got := heartbeatValue(t, file, "stellarindex_ops_job_skipped_total"); got != tc.skipped {
				t.Errorf("skipped = %q, want %s", got, tc.skipped)
			}
		})
	}
}

// TestChEntryHistory_DefaultLocks: each mode contends on its own default lock, so the two timers never block each other.
func TestChEntryHistory_DefaultLocks(t *testing.T) {
	if _, err := os.Stat(filepath.Dir(sponsorshipLockPath)); err == nil {
		t.Skip("the deployed lock directory exists here")
	}
	for _, tc := range []struct {
		lock string
		args []string
	}{
		{sponsorshipLockPath, []string{"-write"}},
		{lendingLockPath, []string{"-lending-only", "-write"}},
	} {
		t.Run(filepath.Base(tc.lock), func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			release, err := acquireRollupLock("test", tc.lock)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if err := chEntryHistory(append(tc.args, "-ch-addr", "127.0.0.1:1")); err == nil || !strings.Contains(err.Error(), "already locked") {
				t.Fatalf("chEntryHistory %v with %s held: %v, want lock contention", tc.args, tc.lock, err)
			}
		})
	}
}

// TestChEntryHistory_FailsWhenItsHeartbeatCannotBeWritten: a frozen cursor would read as a stalled derive.
func TestChEntryHistory_FailsWhenItsHeartbeatCannotBeWritten(t *testing.T) {
	hb := filepath.Join(t.TempDir(), "hb.prom")
	if err := os.MkdirAll(filepath.Join(hb, "occupied"), 0o750); err != nil {
		t.Fatal(err)
	}
	err := chEntryHistory([]string{"-write", "-ch-addr", "127.0.0.1:1", "-lock-file", filepath.Join(t.TempDir(), "l.lock"), "-heartbeat", hb})
	if err == nil || !strings.Contains(err.Error(), hb) {
		t.Fatalf("chEntryHistory = %v, want an error naming the unwritable heartbeat %s", err, hb)
	}
}
