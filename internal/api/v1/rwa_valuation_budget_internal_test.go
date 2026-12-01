package v1

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const (
	budgetCleanContract = "CC2RBGYNCFBCVENIDL5BFBWPH4OUZM2UA3OD2K2N54GLMWCC4KWPVAGO"
	budgetOtherContract = "CB42I4CUI4VHF5JEOOAPGDS7WKHTZ3W6ODUKC2ARTMERGAE3KAIAWY4H"
)

// ctxDirectory answers like the database it stands in for: a lookup on an ended ctx fails.
type ctxDirectory struct {
	entries map[string]timescale.DirectoryEntry
	err     error
	mu      sync.Mutex
	asked   int
}

func (d *ctxDirectory) DirectoryEntryByAddress(ctx context.Context, a string) (timescale.DirectoryEntry, bool, error) {
	found, err := d.DirectoryEntriesByAddresses(ctx, []string{a})
	e, ok := found[a]
	return e, ok, err
}

func (d *ctxDirectory) DirectoryEntriesByAddresses(ctx context.Context, addrs []string) (map[string]timescale.DirectoryEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.asked++
	d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	out := map[string]timescale.DirectoryEntry{}
	for _, a := range addrs {
		if e, ok := d.entries[a]; ok {
			out[a] = e
		}
	}
	return out, nil
}

// budgetSpendingDecimals answers, then ends the valuation budget: a slow valuation step that spent it.
type budgetSpendingDecimals struct{ spend context.CancelFunc }

func (d budgetSpendingDecimals) TokenDecimals(context.Context, string) (uint32, bool, error) {
	d.spend()
	return 7, true, nil
}

func pricedContractCatalogue(ids ...string) capDecimalsContractCatalogue {
	rows := map[string]timescale.AssetRow{}
	for _, id := range ids {
		price, volume, sources := "2.5000000000", "250000.00", 3
		rows[id] = timescale.AssetRow{AssetID: id, PriceUSD: &price, Volume24hUSD: &volume, SourceCount: &sources}
	}
	return capDecimalsContractCatalogue{rows: rows}
}

// The directory gate runs on its own deadline: a valuation step that spent the shared budget must not leave it unread, which
// withheld every contract's price. The gate still applies: a scam-tagged contract loses its price, a clean one keeps it.
func TestRWAContractListingRows_DirectoryGateRunsAfterTheValuationBudgetIsSpent(t *testing.T) {
	ctx, spend := context.WithCancel(t.Context())
	defer spend()
	dir := &ctxDirectory{entries: map[string]timescale.DirectoryEntry{
		budgetOtherContract: {Address: budgetOtherContract, Tags: []string{"malicious"}},
	}}
	s := &Server{
		Options: Options{
			ContractCatalogue: pricedContractCatalogue(budgetCleanContract, budgetOtherContract),
			TokenDecimals:     budgetSpendingDecimals{spend: spend},
			Directory:         dir,
		},
		logger: discardLogger(),
	}
	out, _, err := s.rwaContractListingRows(ctx, []rwaContractMember{{contractID: budgetCleanContract}, {contractID: budgetOtherContract}})
	if err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		t.Fatal("instrument: the valuation budget was never spent")
	}
	if dir.asked == 0 {
		t.Fatal("the directory gate never ran")
	}
	clean := out[budgetCleanContract]
	if clean.issuerDirectoryUnchecked || clean.PriceUSD == nil {
		t.Errorf("clean contract: unchecked=%v price=%v, want its price kept once the gate has run", clean.issuerDirectoryUnchecked, clean.PriceUSD)
	}
	if scam := out[budgetOtherContract]; scam.PriceUSD != nil || scam.PriceWithheldReason != PriceWithheldScamIssuer {
		t.Errorf("scam-tagged contract: price=%v reason=%q, want withheld as %q", scam.PriceUSD, scam.PriceWithheldReason, PriceWithheldScamIssuer)
	}
}

// A directory lookup that fails is still no verdict: every row's pricing is withheld.
func TestRWAContractListingRows_DirectoryFailureWithholdsEveryRow(t *testing.T) {
	s := &Server{
		Options: Options{
			ContractCatalogue: pricedContractCatalogue(budgetCleanContract, budgetOtherContract),
			TokenDecimals:     fixedTokenDecimals(7),
			Directory:         &ctxDirectory{err: errors.New("directory down")},
		},
		logger: discardLogger(),
	}
	out, _, err := s.rwaContractListingRows(t.Context(), []rwaContractMember{{contractID: budgetCleanContract}, {contractID: budgetOtherContract}})
	if err != nil {
		t.Fatal(err)
	}
	for id, row := range out {
		if !row.issuerDirectoryUnchecked || row.PriceUSD != nil {
			t.Errorf("%s: unchecked=%v price=%v, want withheld", id, row.issuerDirectoryUnchecked, row.PriceUSD)
		}
	}
	if !rwaRowsUnanswered(out) {
		t.Error("rows withheld for an unread directory are not reported unanswered")
	}
}

// blockingStorageSupply answers every contract at once except slow, which answers only after release closes.
type blockingStorageSupply struct {
	slow    string
	release chan struct{}
	mu      sync.Mutex
	calls   map[string]int
}

func (b *blockingStorageSupply) ContractStorageSupply(ctx context.Context, id string) (clickhouse.ContractStorageSupply, error) {
	b.mu.Lock()
	b.calls[id]++
	b.mu.Unlock()
	if id == b.slow {
		select {
		case <-b.release:
		case <-ctx.Done():
			return clickhouse.ContractStorageSupply{}, ctx.Err()
		}
	}
	return clickhouse.ContractStorageSupply{ContractID: id, Total: big.NewInt(1), BalanceEntries: 1}, nil
}

func setContractSupplyReadWait(t *testing.T, d time.Duration) {
	t.Helper()
	prev := contractSupplyReadWait
	contractSupplyReadWait = d
	t.Cleanup(func() { contractSupplyReadWait = prev })
}

// One contract whose storage reading has no cached value and a fill that does not finish is unread on its own, within the
// per-row wait; the other contracts are valued inside the budget. The fill keeps running detached, and once it lands the
// next build values that contract from the cache.
func TestRWAContractListingRows_OneColdSupplyReadingDoesNotBlankTheOthers(t *testing.T) {
	setContractSupplyReadWait(t, 50*time.Millisecond)
	net := big.NewInt(10_000_0000000)
	upstream := &blockingStorageSupply{slow: budgetOtherContract, release: make(chan struct{}), calls: map[string]int{}}
	released := false
	t.Cleanup(func() {
		if !released {
			close(upstream.release)
		}
	})
	s := &Server{
		Options: Options{
			ContractCatalogue: pricedContractCatalogue(budgetCleanContract, budgetOtherContract),
			TokenDecimals:     fixedTokenDecimals(7),
			TokenSupply: &lakeSupplyStub{byContract: map[string]clickhouse.TokenSupply{
				budgetCleanContract: {Total: net, Mint: net, FlowCount: 4},
				budgetOtherContract: {Total: net, Mint: net, FlowCount: 4},
			}},
			ContractStorageSupply: NewCachedContractStorageSupplyReader(upstream),
		},
		logger: discardLogger(),
	}
	members := []rwaContractMember{{contractID: budgetCleanContract}, {contractID: budgetOtherContract}}
	ctx, cancel := context.WithTimeout(t.Context(), rwaContractValuationBudget)
	defer cancel()

	start := time.Now()
	out, cut, err := s.rwaContractListingRows(ctx, members)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("build took %s, want about the %s per-row wait: the cold reading spent the shared budget", took, contractSupplyReadWait)
	}
	if !cut {
		t.Error("an unread supply reading was not reported as a cut, so flags.stale would not be set")
	}
	if row := out[budgetOtherContract]; row.CirculatingSupply != nil || row.MarketCapUSD != nil {
		t.Errorf("cold contract: supply=%v cap=%v, want none while its reading is unread", row.CirculatingSupply, row.MarketCapUSD)
	}
	if row := out[budgetCleanContract]; row.CirculatingSupply == nil || *row.CirculatingSupply != net.String() || row.MarketCapUSD == nil {
		t.Errorf("warm contract: supply=%v cap=%v, want valued", row.CirculatingSupply, row.MarketCapUSD)
	}

	close(upstream.release)
	released = true
	// Joins the detached fill still in flight and returns once it has landed.
	if _, err := s.ContractStorageSupply.ContractStorageSupply(t.Context(), budgetOtherContract); err != nil {
		t.Fatalf("detached fill did not land: %v", err)
	}
	out, cut, err = s.rwaContractListingRows(t.Context(), members)
	if err != nil {
		t.Fatal(err)
	}
	if cut {
		t.Error("cut = true once every reading is cached")
	}
	if row := out[budgetOtherContract]; row.CirculatingSupply == nil || *row.CirculatingSupply != net.String() {
		t.Errorf("formerly cold contract: supply=%v, want valued from the cache", row.CirculatingSupply)
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if n := upstream.calls[budgetOtherContract]; n != 1 {
		t.Errorf("cold contract's storage read ran %d times, want 1: one detached fill, then cache hits", n)
	}
}
