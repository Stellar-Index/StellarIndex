package v1

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/divergence"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	"github.com/Stellar-Index/StellarIndex/internal/worker"
)

// Our-price statuses on the oracle board; every one but boardPriced leaves divergence null with the status as its reason.
const (
	boardPriced        = "priced"
	boardDeclaredPeg   = "declared_peg"
	boardNoMarketPrice = "no_market_price"
	boardThinWithheld  = "thin_withheld"
	boardWithheld      = "withheld"
	boardUnavailable   = "unavailable"
	boardStale         = "stale"
	boardUnmapped      = "unmapped"
)

// Why a reading is not independent of our price.
const (
	boardOurInput     = "our_input"
	boardConsumerCopy = "consumer_copy"
	boardSameBook     = "same_book"
)

const (
	oracleBoardTTL         = 60 * time.Second
	oracleBoardConcurrency = 8
)

// OracleBoardView is the GET /v1/oracle/board payload.
type OracleBoardView struct {
	Entries []OracleBoardEntry `json:"entries"`
}

// OracleBoardEntry is one market some oracle publishes, beside our own price for it.
type OracleBoardEntry struct {
	AssetID string  `json:"asset_id"`
	QuoteID string  `json:"quote_id"`
	Name    *string `json:"name"`
	// Market is set only when one asset has two markets with different prices of ours; it names this row's spelling.
	Market *string `json:"market"`
	// Spellings lists every asset id whose oracle rows were merged here because our price for them is the same.
	Spellings           []string            `json:"spellings"`
	Mapped              bool                `json:"mapped"`
	SourceCount         int                 `json:"source_count"`
	DivergenceMonitored bool                `json:"divergence_monitored"`
	OurPrice            OracleBoardOurPrice `json:"our_price"`
	MaxAbsDivergenceBps *string             `json:"max_abs_divergence_bps"`
	Readings            []OracleBoardRead   `json:"readings"`
	family              string
}

// OracleBoardOurPrice is /v1/price's answer for the entry, read through that handler.
type OracleBoardOurPrice struct {
	Status         string    `json:"status"`
	Price          *string   `json:"price"`
	PriceType      *string   `json:"price_type"`
	ObservedAt     *WireTime `json:"observed_at"`
	Stale          bool      `json:"stale"`
	ThinMarket     bool      `json:"thin_market"`
	WithheldReason *string   `json:"withheld_reason"`
}

// OracleBoardRead is one oracle's latest reading for the entry.
type OracleBoardRead struct {
	Source            string   `json:"source"`
	Credit            string   `json:"credit,omitempty"`
	AssetID           string   `json:"asset_id"`
	Price             string   `json:"price"`
	ObservedAt        WireTime `json:"observed_at"`
	AgeSeconds        int64    `json:"age_seconds"`
	Stale             bool     `json:"stale"`
	Independent       bool     `json:"independent"`
	NotIndependentWhy *string  `json:"not_independent_reason"`
	DivergenceBps     *string  `json:"divergence_bps"`
	Reason            *string  `json:"reason"`
}

var oracleBoardCaches sync.Map

func (s *Server) oracleBoardCache() *swrCache[OracleBoardView] {
	return perServer(&oracleBoardCaches, s, func() *swrCache[OracleBoardView] {
		return newSWRCache[OracleBoardView](s.logger, "oracle_board", "api-oracle-board-fill", oracleBoardTTL, 1)
	})
}

// registerOracleStreamRoutes registers the per-stream listing and the board built from it.
func (s *Server) registerOracleStreamRoutes() {
	s.mux.HandleFunc("GET /v1/oracle/streams", s.handleOracleStreams)
	s.mux.HandleFunc("GET /v1/oracle/board", s.handleOracleBoard)
}

// handleOracleBoard serves GET /v1/oracle/board: one entry per market any public oracle published in the trailing 7d, most
// oracle sources first, each reading beside our /v1/price answer and its divergence in basis points.
func (s *Server) handleOracleBoard(w http.ResponseWriter, r *http.Request) {
	if s.Oracle == nil {
		writeEnvelope(w, Envelope{Data: OracleBoardView{Entries: []OracleBoardEntry{}}})
		return
	}
	view, at, _, err := s.oracleBoardCache().get(r.Context(), "board", "", s.buildOracleBoard)
	if err != nil {
		if clientAborted(r, err) {
			return
		}
		if IsCacheUnavailable(err) {
			writeCacheUnavailableProblem(w, r)
			return
		}
		s.logger.Error("oracle board fill failed", "err", err)
		writeProblem(w, r, "https://api.stellarindex.io/errors/internal", "Internal error", http.StatusInternalServerError, "")
		return
	}
	writeEnvelope(w, Envelope{Data: view, AsOf: WireTime(at)})
}

func (s *Server) buildOracleBoard(ctx context.Context) (OracleBoardView, error) {
	updates, err := s.Oracle.LatestOracleStreams(ctx)
	if err != nil {
		return OracleBoardView{}, err
	}
	return s.oracleBoardFrom(ctx, updates, time.Now().UTC()), nil
}

// oracleBoardFrom applies the same public-source gate as /v1/oracle/streams, then groups by full canonical identity.
func (s *Server) oracleBoardFrom(ctx context.Context, updates []canonical.OracleUpdate, now time.Time) OracleBoardView {
	var kept []canonical.OracleUpdate
	pairs := map[boardPair][2]canonical.Asset{}
	for _, u := range updates {
		m := external.Lookup(u.Source)
		if m.Class != external.ClassOracle || m.Retired || external.RedistributionBarred(u.Source) {
			continue
		}
		kept = append(kept, u)
		if u.Asset.IsMapped() && u.Quote.IsMapped() {
			pairs[boardPair{u.Asset.String(), u.Quote.String()}] = [2]canonical.Asset{u.Asset, u.Quote}
		}
	}
	byKey, order := s.groupBoard(kept, s.boardOurPrices(ctx, pairs), s.divergenceMonitoredPairs(ctx), now)
	return finishBoard(byKey, order)
}

type boardPair struct{ asset, quote string }

// boardOurPrices reads our price once per distinct (asset, quote) spelling, a bounded number at a time.
func (s *Server) boardOurPrices(ctx context.Context, pairs map[boardPair][2]canonical.Asset) map[boardPair]OracleBoardOurPrice {
	ours := make(map[boardPair]OracleBoardOurPrice, len(pairs))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, oracleBoardConcurrency)
	for k, p := range pairs {
		mu.Lock()
		ours[k] = OracleBoardOurPrice{Status: boardUnavailable} // what a panicked read leaves
		mu.Unlock()
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			defer worker.Recover(s.logger, "api-oracle-board-price")
			op := s.boardOurPrice(ctx, p[0], p[1])
			mu.Lock()
			ours[k] = op
			mu.Unlock()
		}()
	}
	wg.Wait()
	return ours
}

func (s *Server) groupBoard(kept []canonical.OracleUpdate, ours map[boardPair]OracleBoardOurPrice, monitored map[boardPair]bool, now time.Time) (map[string]*OracleBoardEntry, []string) {
	byKey := map[string]*OracleBoardEntry{}
	var order []string
	for _, u := range kept {
		mapped := u.Asset.IsMapped() && u.Quote.IsMapped()
		var op OracleBoardOurPrice
		family := u.Asset.String() + "|" + u.Quote.String()
		if mapped {
			op = ours[boardPair{u.Asset.String(), u.Quote.String()}]
			family = canonical.CanonicalAsset(u.Asset).String() + "|" + canonical.CanonicalAsset(u.Quote).String()
		}
		// Spellings merge only when our price for them is the same answer: two markets stay two rows.
		key := family + "|" + boardPriceIdentity(op)
		e, ok := byKey[key]
		if !ok {
			e = &OracleBoardEntry{AssetID: u.Asset.String(), QuoteID: u.Quote.String(), Mapped: mapped, OurPrice: op, family: family}
			if !mapped {
				e.OurPrice = OracleBoardOurPrice{Status: boardUnmapped}
			} else {
				e.Name = s.boardDisplayName(u.Asset)
			}
			byKey[key] = e
			order = append(order, key)
		}
		if !slices.Contains(e.Spellings, u.Asset.String()) {
			e.Spellings = append(e.Spellings, u.Asset.String())
		}
		if mapped && monitored[boardPair{u.Asset.String(), u.Quote.String()}] {
			e.DivergenceMonitored = true
		}
		e.Readings = append(e.Readings, boardReading(u, e.OurPrice, now))
	}
	return byKey, order
}

// finishBoard labels split markets, summarises each entry and orders by oracle coverage.
func finishBoard(byKey map[string]*OracleBoardEntry, order []string) OracleBoardView {
	families := map[string]int{}
	for _, k := range order {
		families[byKey[k].family]++
	}
	out := OracleBoardView{Entries: make([]OracleBoardEntry, 0, len(order))}
	for _, k := range order {
		e := byKey[k]
		sort.Strings(e.Spellings)
		e.AssetID = preferCanonicalSpelling(e.Spellings)
		if families[e.family] > 1 {
			m := e.AssetID
			e.Market = &m
		}
		e.SourceCount = distinctSources(e.Readings)
		e.MaxAbsDivergenceBps = maxAbsIndependentBps(e.Readings)
		sort.Slice(e.Readings, func(i, j int) bool {
			if e.Readings[i].Source != e.Readings[j].Source {
				return e.Readings[i].Source < e.Readings[j].Source
			}
			return e.Readings[i].AssetID < e.Readings[j].AssetID
		})
		out.Entries = append(out.Entries, *e)
	}
	sort.SliceStable(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.SourceCount != b.SourceCount {
			return a.SourceCount > b.SourceCount
		}
		if a.AssetID != b.AssetID {
			return a.AssetID < b.AssetID
		}
		return a.QuoteID < b.QuoteID
	})
	return out
}

// boardOurPrice reads /v1/price through its own handler, so status, price_type and flags are that route's by construction.
func (s *Server) boardOurPrice(ctx context.Context, asset, quote canonical.Asset) OracleBoardOurPrice {
	q := url.Values{"asset": {asset.String()}, "quote": {quote.String()}}
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/price?"+q.Encode(), nil)
	rec := httptest.NewRecorder()
	s.handlePrice(rec, req)
	if rec.Code == http.StatusOK {
		var body struct {
			Data struct {
				Price      string `json:"price"`
				PriceType  string `json:"price_type"`
				ObservedAt string `json:"observed_at"`
			} `json:"data"`
			Flags Flags `json:"flags"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Data.Price == "" {
			return OracleBoardOurPrice{Status: boardUnavailable}
		}
		op := OracleBoardOurPrice{
			Status: boardPriced, Price: &body.Data.Price, PriceType: &body.Data.PriceType,
			Stale: body.Flags.Stale, ThinMarket: body.Flags.ThinMarket,
		}
		if t, err := time.Parse(time.RFC3339Nano, body.Data.ObservedAt); err == nil {
			wt := WireTime(t.UTC())
			op.ObservedAt = &wt
		}
		if body.Data.PriceType == "peg" {
			op.Status = boardDeclaredPeg
		}
		return op
	}
	var prob struct {
		Type   string `json:"type"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &prob)
	switch {
	case strings.HasSuffix(prob.Type, "/price-withheld"):
		reason := prob.Reason
		if PriceWithheldReason(reason) == PriceWithheldSubstance {
			return OracleBoardOurPrice{Status: boardThinWithheld, WithheldReason: &reason}
		}
		return OracleBoardOurPrice{Status: boardWithheld, WithheldReason: &reason}
	case rec.Code == http.StatusNotFound, rec.Code == http.StatusBadRequest:
		return OracleBoardOurPrice{Status: boardNoMarketPrice}
	}
	return OracleBoardOurPrice{Status: boardUnavailable}
}

// boardPriceIdentity is what two spellings must share to be one market: the same answer from /v1/price.
func boardPriceIdentity(op OracleBoardOurPrice) string {
	id := op.Status
	if op.Price != nil {
		id += "|" + *op.Price
	}
	if op.ObservedAt != nil {
		id += "|" + time.Time(*op.ObservedAt).Format(time.RFC3339Nano)
	}
	return id
}

func boardReading(u canonical.OracleUpdate, op OracleBoardOurPrice, now time.Time) OracleBoardRead {
	rd := OracleBoardRead{
		Source: u.Source, Credit: external.Credit(u.Source), AssetID: u.Asset.String(),
		Price:      scaledDecimalString(u.Price.BigInt(), u.Decimals),
		ObservedAt: WireTime(u.Timestamp.UTC()), AgeSeconds: int64(now.Sub(u.Timestamp) / time.Second),
		Independent: true,
	}
	if why := notIndependentReason(u.Source); why != "" {
		rd.Independent, rd.NotIndependentWhy = false, &why
	}
	compareAt := now
	if op.ObservedAt != nil {
		compareAt = time.Time(*op.ObservedAt)
	}
	if u.Asset.IsMapped() && u.Quote.IsMapped() {
		rd.Stale = compareAt.Sub(u.Timestamp) > divergence.MaxComparableAge(canonical.Pair{Base: u.Asset, Quote: u.Quote})
	}
	reason := ""
	switch {
	case op.Status != boardPriced:
		reason = op.Status
	case op.Stale || rd.Stale:
		reason = boardStale
	}
	if reason == "" {
		if bps, ok := divergenceBps(u.Price.BigInt(), u.Decimals, *op.Price); ok {
			rd.DivergenceBps = &bps
			return rd
		}
		reason = boardNoMarketPrice
	}
	rd.Reason = &reason
	return rd
}

// notIndependentReason names why a source cannot corroborate our price; empty when it can.
func notIndependentReason(source string) string {
	m := external.Lookup(source)
	switch {
	case m.IncludeInVWAP:
		return boardOurInput
	case m.ConsumerCopy:
		return boardConsumerCopy
	case divergence.CorrelatedWithOurVWAP(source):
		return boardSameBook
	}
	return ""
}

// divergenceBps is (oracle − ours) / ours × 10^4 in exact arithmetic, two places, truncated toward zero; false when ours is not a positive decimal.
func divergenceBps(raw *big.Int, decimals uint8, ours string) (string, bool) {
	our, ok := new(big.Rat).SetString(ours)
	if !ok || our.Sign() <= 0 || raw == nil {
		return "", false
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	oracle := new(big.Rat).SetFrac(raw, scale)
	d := new(big.Rat).Sub(oracle, our)
	d.Quo(d, our)
	d.Mul(d, big.NewRat(10000, 1))
	return boardBpsString(d), true
}

// boardBpsString renders r with exactly two places, truncated toward zero, so equal inputs always print equal strings.
func boardBpsString(r *big.Rat) string {
	n := new(big.Int).Mul(r.Num(), big.NewInt(100))
	q := new(big.Int).Quo(n, r.Denom())
	sign := ""
	if q.Sign() < 0 || (q.Sign() == 0 && r.Sign() < 0) {
		sign = "-"
	}
	q.Abs(q)
	s := q.String()
	for len(s) < 3 {
		s = "0" + s
	}
	return sign + s[:len(s)-2] + "." + s[len(s)-2:]
}

// maxAbsIndependentBps is the widest |divergence| among independent readings that have one; null when none does.
func maxAbsIndependentBps(rs []OracleBoardRead) *string {
	var best *big.Rat
	var bestS string
	for _, r := range rs {
		if !r.Independent || r.DivergenceBps == nil {
			continue
		}
		v, ok := new(big.Rat).SetString(*r.DivergenceBps)
		if !ok {
			continue
		}
		v.Abs(v)
		if best == nil || v.Cmp(best) > 0 {
			best, bestS = v, strings.TrimPrefix(*r.DivergenceBps, "-")
		}
	}
	if best == nil {
		return nil
	}
	return &bestS
}

func distinctSources(rs []OracleBoardRead) int {
	seen := map[string]struct{}{}
	for _, r := range rs {
		seen[r.Source] = struct{}{}
	}
	return len(seen)
}

// preferCanonicalSpelling picks the family's canonical spelling when it is among spellings, else the smallest.
func preferCanonicalSpelling(spellings []string) string {
	for _, sp := range spellings {
		if a, err := canonical.ParseAsset(sp); err == nil && canonical.CanonicalAsset(a).String() == sp {
			return sp
		}
	}
	return spellings[0]
}

// divergenceMonitoredPairs is the set of (asset, quote) the divergence worker compared in the trailing 7d.
func (s *Server) divergenceMonitoredPairs(ctx context.Context) map[boardPair]bool {
	out := map[boardPair]bool{}
	if s.Divergences == nil {
		return out
	}
	rows, err := s.Divergences.ListDivergenceLatest(ctx, 7, false, 500)
	if err != nil {
		s.logger.Warn("oracle board: divergence pairs unread", "err", err)
		return out
	}
	for _, d := range rows {
		out[boardPair{d.AssetID, d.QuoteID}] = true
	}
	return out
}

// boardDisplayName is the catalogue's name for an asset identified by full identity; nil when the catalogue does not name it.
func (s *Server) boardDisplayName(a canonical.Asset) *string {
	cat := s.VerifiedCurrencies
	if cat == nil {
		return nil
	}
	if a.Type == canonical.AssetSoroban {
		w, ok := s.verifiedSACAsset(a.ContractID)
		if !ok {
			return nil
		}
		a = w
	}
	name := ""
	switch a.Type {
	case canonical.AssetNative, canonical.AssetClassic:
		if vc, ok := cat.LookupByStellarAssetID(a.String()); ok {
			name = vc.Name
		}
	case canonical.AssetCrypto:
		if vc, ok := cat.LookupByTicker(a.Code); ok {
			name = vc.Name
		}
	case canonical.AssetFiat:
		if vc, ok := cat.FiatDenomination(a.Code); ok {
			name = vc.Name
		}
	case canonical.AssetSoroban, canonical.AssetRWA, canonical.AssetOracleRaw:
		// No catalogue name: an RWA ticker is not identity, and a raw symbol is unidentified.
	}
	if name == "" {
		return nil
	}
	return &name
}
