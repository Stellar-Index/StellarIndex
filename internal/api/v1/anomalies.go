package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/sources/external"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// AnomalyReader backs /v1/anomalies, the durable freeze-event mirror (ADR-0019).
type AnomalyReader interface {
	ListFreezeEvents(ctx context.Context, firingOnly bool, limit int) ([]timescale.FreezeEventRow, error)
	FreezeReasonCounts(ctx context.Context, sinceDays int) ([]timescale.FreezeReasonCount, error)
	// FreezeDailyReasonCounts is the day×reason tally behind the
	// optional `?include=daily` calendar-heatmap block.
	FreezeDailyReasonCounts(ctx context.Context, sinceDays int) ([]timescale.FreezeDailyReasonCount, error)
	// CountFiringFreezes is an exact count, NOT a page length —
	// firing_count must stay correct past any page cap.
	CountFiringFreezes(ctx context.Context) (int64, error)
}

// DivergenceReader backs /v1/divergence and its series, the per-reference divergence history.
type DivergenceReader interface {
	ListDivergenceLatest(ctx context.Context, sinceDays int, firingOnly bool, limit int) ([]timescale.DivergenceRow, error)
	ListDivergenceSeries(ctx context.Context, assetIDs, quoteIDs []string, sinceDays int) ([]timescale.DivergenceSeriesPoint, error)
}

// ── /v1/anomalies ────────────────────────────────────────────────

// AnomaliesView is the GET /v1/anomalies response; FiringCount is an exact COUNT(*) of firing freezes, not a page length.
type AnomaliesView struct {
	FiringCount int64             `json:"firing_count"`
	ReasonTally []ReasonCountV    `json:"reason_tally"`
	Events      []FreezeEventView `json:"events"`
	// Daily is the day×reason tally over ReasonTally's window, populated only for `?include=daily`.
	// Deliberately NOT omitempty: null means "not requested/served", [] means "zero freezes", so a
	// client never renders a heatmap of zeros off the null case.
	Daily []DailyReasonCountV `json:"daily"`
}

// ReasonCountV is one (reason, count) cell of AnomaliesView.ReasonTally.
type ReasonCountV struct {
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

// DailyReasonCountV is one (UTC day, reason) heatmap cell.
type DailyReasonCountV struct {
	Day    string `json:"day"` // YYYY-MM-DD (UTC)
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

// FreezeEventView mirrors a freeze_events row: recovered_at is null while firing, frozen_value is a decimal string, Escalated/HoldUntil are ADR-0019 lifecycle fields.
type FreezeEventView struct {
	AssetID           string          `json:"asset_id"`
	QuoteID           string          `json:"quote_id"`
	FrozenAt          string          `json:"frozen_at"`
	FrozenAtLedger    int64           `json:"frozen_at_ledger"`
	Reason            string          `json:"reason"`
	FrozenValue       string          `json:"frozen_value"`
	RecoveredAt       *string         `json:"recovered_at"`
	RecoveredAtLedger *int64          `json:"recovered_at_ledger"`
	Firing            bool            `json:"firing"`
	Detail            json.RawMessage `json:"detail,omitempty"`
	HoldUntil         *string         `json:"hold_until"`
	Escalated         *bool           `json:"escalated"`
}

// handleAnomalies serves GET /v1/anomalies, the freeze timeline (ADR-0019); `?firing=true`, `?limit=` (default 100, max 500),
// `?window_days=` (default 30), `?include=daily`. 200 with an empty payload when no reader is wired.
func (s *Server) handleAnomalies(w http.ResponseWriter, r *http.Request) {
	if s.Anomalies == nil {
		writeJSON(w, AnomaliesView{ReasonTally: []ReasonCountV{}, Events: []FreezeEventView{}}, Flags{})
		return
	}
	limit, ok := parseExplorerLimit(w, r, 100, 500)
	if !ok {
		return
	}
	firingOnly := r.URL.Query().Get("firing") == "true"
	windowDays, ok := parseWindowDays(w, r, 30)
	if !ok {
		return
	}

	events, err := s.Anomalies.ListFreezeEvents(r.Context(), firingOnly, limit)
	if err != nil {
		if clientAborted(r, err) {
			return
		}
		s.logger.Error("ListFreezeEvents failed", "err", err)
		writeProblem(w, r, "https://api.stellarindex.io/errors/internal", "Internal error", http.StatusInternalServerError, "")
		return
	}
	// Always compute the live firing count (independent of the firing
	// filter) so the UI can show "N firing now" on the full timeline.
	// An exact count, not a page length — see AnomaliesView.
	firingCount, err := s.Anomalies.CountFiringFreezes(r.Context())
	if err != nil {
		if clientAborted(r, err) {
			return
		}
		s.logger.Error("CountFiringFreezes failed", "err", err)
		writeProblem(w, r, "https://api.stellarindex.io/errors/internal", "Internal error", http.StatusInternalServerError, "")
		return
	}
	tally, err := s.Anomalies.FreezeReasonCounts(r.Context(), windowDays)
	if err != nil {
		if clientAborted(r, err) {
			return
		}
		s.logger.Error("FreezeReasonCounts failed", "err", err)
		writeProblem(w, r, "https://api.stellarindex.io/errors/internal", "Internal error", http.StatusInternalServerError, "")
		return
	}

	out := AnomaliesView{
		FiringCount: firingCount,
		ReasonTally: make([]ReasonCountV, len(tally)),
		Events:      make([]FreezeEventView, 0, len(events)),
	}
	for i, t := range tally {
		out.ReasonTally[i] = ReasonCountV{Reason: t.Reason, Count: t.Count}
	}
	// frozen_value is the market's aggregated price: an event for a market
	// /v1/price withholds is omitted. The counts carry no price and keep it.
	withheld := s.storedMarketGate(anomaliesGateSurface)
	for _, e := range events {
		if w, _ := withheld(r.Context(), e.AssetID, e.QuoteID); w {
			continue
		}
		out.Events = append(out.Events, freezeEventView(e))
	}
	// Opt-in day×reason tally (`?include=daily`) — same window as the
	// reason tally. Kept opt-in so the default response stays one
	// indexed scan lighter for consumers that only want the timeline.
	if r.URL.Query().Get("include") == "daily" {
		daily, ok := s.anomaliesDaily(w, r, windowDays)
		if !ok {
			return
		}
		out.Daily = daily
	}
	writeJSON(w, out, Flags{})
}

// anomaliesDaily builds the `?include=daily` block; ok=false means the response was already written and the caller must return.
func (s *Server) anomaliesDaily(w http.ResponseWriter, r *http.Request, windowDays int) ([]DailyReasonCountV, bool) {
	daily, err := s.Anomalies.FreezeDailyReasonCounts(r.Context(), windowDays)
	if err != nil {
		if clientAborted(r, err) {
			return nil, false
		}
		s.logger.Error("FreezeDailyReasonCounts failed", "err", err)
		writeProblem(w, r, "https://api.stellarindex.io/errors/internal", "Internal error", http.StatusInternalServerError, "")
		return nil, false
	}
	out := make([]DailyReasonCountV, len(daily))
	for i, d := range daily {
		out[i] = DailyReasonCountV{
			Day:    d.Day.UTC().Format("2006-01-02"),
			Reason: d.Reason,
			Count:  d.Count,
		}
	}
	return out, true
}

func freezeEventView(e timescale.FreezeEventRow) FreezeEventView {
	v := FreezeEventView{
		AssetID:           e.AssetID,
		QuoteID:           e.QuoteID,
		FrozenAt:          e.FrozenAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"),
		FrozenAtLedger:    e.FrozenAtLedger,
		Reason:            e.Reason,
		FrozenValue:       e.FrozenValue,
		RecoveredAtLedger: e.RecoveredAtLedger,
		Firing:            e.RecoveredAt == nil,
		Detail:            rawOrNull(e.Detail),
	}
	if e.RecoveredAt != nil {
		s := e.RecoveredAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
		v.RecoveredAt = &s
	}
	if e.Detail == "" {
		v.Detail = nil // omit rather than emit "null"
	}
	if e.HoldUntil != nil {
		s := e.HoldUntil.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
		v.HoldUntil = &s
	}
	v.Escalated = e.Escalated
	return v
}

// ── /v1/divergence ───────────────────────────────────────────────

// DivergenceView is the wire response for GET /v1/divergence.
type DivergenceView struct {
	Pairs []DivergencePairV `json:"pairs"`
}

// DivergencePairV is one market's latest comparison against every external reference, served only grouped beside our price; prices and deltas are decimal strings.
type DivergencePairV struct {
	AssetID string `json:"asset_id"`
	QuoteID string `json:"quote_id"`
	// OurPrice, ObservedAt and ObservedAtLedger are the pair's newest
	// comparison across its references.
	OurPrice         string           `json:"our_price"`
	ObservedAt       string           `json:"observed_at"`
	ObservedAtLedger int64            `json:"observed_at_ledger"`
	References       []DivergenceRefV `json:"references"`
}

// DivergenceRefV is one reference's latest comparison for a pair.
type DivergenceRefV struct {
	Reference string `json:"reference"`
	// Credit names the vendor behind Reference when it is a licensed off-chain feed.
	Credit   string `json:"credit,omitempty"`
	RefPrice string `json:"ref_price"`
	DeltaPct string `json:"delta_pct"`
	Status   string `json:"status"`
	// ObservedAt is when this reference was last compared: the pair's
	// observed_at unless the reference missed later ticks, in which case
	// delta_pct is against our price at this earlier time.
	ObservedAt string `json:"observed_at"`
	// RefObservedAt is when the reference observed RefPrice; null on rows
	// recorded before the reference time was stored.
	RefObservedAt *string `json:"ref_observed_at"`
}

// handleDivergence serves GET /v1/divergence: per (asset, quote) our price beside the latest comparison per reference within
// `?window_days=` (default 7), widest |delta_pct| first. `?limit=` counts pairs (default 100, max 500). 200 with an empty
// payload when no reader is wired.
func (s *Server) handleDivergence(w http.ResponseWriter, r *http.Request) {
	if s.Divergences == nil {
		writeJSON(w, DivergenceView{Pairs: []DivergencePairV{}}, Flags{})
		return
	}
	limit, ok := parseExplorerLimit(w, r, 100, 500)
	if !ok {
		return
	}
	firingOnly := r.URL.Query().Get("firing") == "true"
	windowDays, ok := parseWindowDaysMax(w, r, 7, divergenceMaxWindowDays)
	if !ok {
		return
	}

	rows, err := s.Divergences.ListDivergenceLatest(r.Context(), windowDays, firingOnly, limit)
	if err != nil {
		if clientAborted(r, err) {
			return
		}
		s.logger.Error("ListDivergenceLatest failed", "err", err)
		writeProblem(w, r, "https://api.stellarindex.io/errors/internal", "Internal error", http.StatusInternalServerError, "")
		return
	}
	// The cap applies to pairs before barred references and withheld pairs are dropped, so a capped page may be short.
	writeJSON(w, s.groupDivergenceRows(r.Context(), rows), Flags{Truncated: divergencePairCount(rows) >= limit})
}

func divergencePairCount(rows []timescale.DivergenceRow) int {
	pairs := make(map[[2]string]struct{})
	for _, d := range rows {
		pairs[[2]string{d.AssetID, d.QuoteID}] = struct{}{}
	}
	return len(pairs)
}

// groupDivergenceRows folds per-reference rows into one entry per market in reader order, keyed and labelled by each leg's
// canonical form so rows stored under two spellings of one asset (native, crypto:XLM) are one entry; per reference the
// newest row wins. A pair /v1/price withholds is omitted, since our_price and each ref_price/delta_pct would restate it.
func (s *Server) groupDivergenceRows(ctx context.Context, rows []timescale.DivergenceRow) DivergenceView {
	withheld := s.storedMarketGate(divergenceGateSurface)
	out := DivergenceView{Pairs: []DivergencePairV{}}
	idx := make(map[[2]string]int)
	newest := make(map[[2]string]time.Time)
	type refSlot struct {
		i  int
		at time.Time
	}
	refAt := make(map[[3]string]refSlot)
	for _, d := range rows {
		// A redistribution-barred vendor's price may not be re-served, here as on /v1/oracle/latest.
		if external.RedistributionBarred(d.Reference) {
			continue
		}
		if w, _ := withheld(ctx, d.AssetID, d.QuoteID); w {
			continue
		}
		key := [2]string{canonicalAssetID(d.AssetID), canonicalAssetID(d.QuoteID)}
		i, seen := idx[key]
		if !seen {
			i = len(out.Pairs)
			idx[key] = i
			out.Pairs = append(out.Pairs, DivergencePairV{AssetID: key[0], QuoteID: key[1]})
		}
		p := &out.Pairs[i]
		if !seen || d.ObservedAt.After(newest[key]) {
			newest[key] = d.ObservedAt
			p.OurPrice = d.OurPrice
			p.ObservedAt = formatDivergenceTime(d.ObservedAt)
			p.ObservedAtLedger = d.ObservedAtLedger
		}
		ref := DivergenceRefV{
			Reference:     d.Reference,
			Credit:        external.Credit(d.Reference),
			RefPrice:      d.RefPrice,
			DeltaPct:      d.DeltaPct,
			Status:        d.Status,
			ObservedAt:    formatDivergenceTime(d.ObservedAt),
			RefObservedAt: divergenceRefObservedAt(d.RefObservedAt),
		}
		rk := [3]string{key[0], key[1], d.Reference}
		prev, dup := refAt[rk]
		switch {
		case !dup:
			refAt[rk] = refSlot{i: len(p.References), at: d.ObservedAt}
			p.References = append(p.References, ref)
		case d.ObservedAt.After(prev.at):
			refAt[rk] = refSlot{i: prev.i, at: d.ObservedAt}
			p.References[prev.i] = ref
		}
	}
	return out
}

func formatDivergenceTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
}

// divergenceRefObservedAt renders a row's reference time in observed_at's
// format, nil when the row predates it being recorded.
func divergenceRefObservedAt(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
	return &s
}

// Surfaces labelling the withholding metrics on the anomaly/divergence reads.
const (
	anomaliesGateSurface  = "anomalies"
	divergenceGateSurface = "divergence"
)

// storedMarketGate returns /v1/price's withholding verdict for stored (asset_id, quote_id) rows, memoised per response and
// decided at read time so new flags apply to stored rows. With a gate wired an unparseable id is withheld.
func (s *Server) storedMarketGate(surface string) func(ctx context.Context, assetID, quoteID string) (bool, PriceWithheldReason) {
	type verdict struct {
		withheld bool
		reason   PriceWithheldReason
	}
	seen := make(map[[2]string]verdict)
	return func(ctx context.Context, assetID, quoteID string) (bool, PriceWithheldReason) {
		if s.Substance == nil && s.Scam == nil {
			return false, ""
		}
		key := [2]string{assetID, quoteID}
		if v, ok := seen[key]; ok {
			return v.withheld, v.reason
		}
		v := verdict{withheld: true, reason: PriceWithheldUnattributed}
		base, berr := canonical.ParseAsset(assetID)
		quote, qerr := canonical.ParseAsset(quoteID)
		if berr == nil && qerr == nil {
			w := withheldBy(ctx, s.Substance, s.Scam, base, quote, surface)
			v = verdict{withheld: w != pricingguard.NotWithheld, reason: withheldReasonFor(w)}
		}
		seen[key] = v
		return v.withheld, v.reason
	}
}

// ── /v1/divergence/series ────────────────────────────────────────

// DivergenceSeriesView is the GET /v1/divergence/series response: one pair's delta history against every reference.
type DivergenceSeriesView struct {
	AssetID string `json:"asset_id"`
	QuoteID string `json:"quote_id"`
	Days    int    `json:"days"`
	// BucketSeconds is the downsampling width: each reference's value is
	// its LAST observation inside the bucket (firing is bucket-wide
	// any-breach). Surfaced so clients render the series at its honest
	// resolution rather than assuming raw ticks.
	BucketSeconds int `json:"bucket_seconds"`
	// ThresholdPct is the operator's divergence alert threshold
	// (percent, config `divergence.threshold_pct`) — the band a
	// chart shades. Omitted when the API isn't configured with one;
	// clients must then render no band rather than invent one.
	ThresholdPct float64                  `json:"threshold_pct,omitempty"`
	Points       []DivergenceSeriesPointV `json:"points"`
}

// DivergenceSeriesPointV is one bucket of our price beside each reference's comparison; prices and deltas are decimal strings.
type DivergenceSeriesPointV struct {
	T string `json:"t"`
	// OurPrice is from the bucket's newest observation across references.
	OurPrice   string                 `json:"our_price"`
	References []DivergenceSeriesRefV `json:"references"`
}

// DivergenceSeriesRefV is one reference's last comparison in a bucket.
type DivergenceSeriesRefV struct {
	Reference string `json:"reference"`
	RefPrice  string `json:"ref_price"`
	DeltaPct  string `json:"delta_pct"`
	Firing    bool   `json:"firing,omitempty"`
}

// divergenceSeriesDays whitelists the `?days=` windows, each with a fixed bucket width (timescale.DivergenceSeriesBucket)
// capping a response near 360 points; open-ended windows would allow an unbounded scan.
var divergenceSeriesDays = map[int]bool{1: true, 7: true, 30: true}

// handleDivergenceSeries serves GET /v1/divergence/series: Δ% for ONE pair (`?pair=<asset_id>~<quote_id>`) against every
// reference, `?days=` in {1, 7, 30}. Cache policy is private, no-store via an explicit policyForPath arm. 200 with empty points
// when no reader is wired.
func (s *Server) handleDivergenceSeries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pair := q.Get("pair")
	base, quote, ok := strings.Cut(pair, "~")
	if !ok || base == "" || quote == "" {
		writeProblem(w, r, "https://api.stellarindex.io/errors/invalid-parameter",
			"Invalid pair", http.StatusBadRequest,
			"pair must be <asset_id>~<quote_id>, e.g. crypto:BTC~fiat:USD")
		return
	}
	if q.Has("reference") {
		writeProblem(w, r, "https://api.stellarindex.io/errors/invalid-parameter",
			"Unsupported reference parameter", http.StatusBadRequest,
			"the series carries every reference beside our price; one reference cannot be selected alone. Omit reference.")
		return
	}
	days := 7
	if raw := q.Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || !divergenceSeriesDays[n] {
			writeProblem(w, r, "https://api.stellarindex.io/errors/invalid-parameter",
				"Invalid days", http.StatusBadRequest, "days must be one of: 1, 7, 30")
			return
		}
		days = n
	}

	out := DivergenceSeriesView{
		AssetID: base, QuoteID: quote, Days: days,
		BucketSeconds: int(timescale.DivergenceSeriesBucket(days).Seconds()),
		ThresholdPct:  s.DivergenceThresholdPct,
		Points:        []DivergenceSeriesPointV{},
	}
	if s.divergenceSeriesWithheld(w, r, base, quote) {
		return
	}
	if s.Divergences == nil {
		writeJSON(w, out, Flags{})
		return
	}
	// Requested spelling first; the store serves the first spelling with rows, never a mix of two configured markets.
	points, err := s.Divergences.ListDivergenceSeries(r.Context(), sourceStatsAliases(base), sourceStatsAliases(quote), days)
	if err != nil {
		if clientAborted(r, err) {
			return
		}
		s.logger.Error("ListDivergenceSeries failed", "err", err)
		writeProblem(w, r, "https://api.stellarindex.io/errors/internal", "Internal error", http.StatusInternalServerError, "")
		return
	}
	out.Points = groupDivergenceSeries(points)
	writeJSON(w, out, Flags{})
}

// groupDivergenceSeries folds (bucket, reference) cells into one point
// per bucket in the reader's ascending order.
func groupDivergenceSeries(points []timescale.DivergenceSeriesPoint) []DivergenceSeriesPointV {
	out := []DivergenceSeriesPointV{}
	idx := make(map[time.Time]int)
	newest := make(map[time.Time]time.Time)
	for _, p := range points {
		if external.RedistributionBarred(p.Reference) {
			continue
		}
		b := p.Bucket.UTC()
		i, seen := idx[b]
		if !seen {
			i = len(out)
			idx[b] = i
			out = append(out, DivergenceSeriesPointV{T: b.Format("2006-01-02T15:04:05Z07:00")})
		}
		if !seen || p.LastAt.After(newest[b]) {
			newest[b] = p.LastAt
			out[i].OurPrice = p.OurPrice
		}
		out[i].References = append(out[i].References, DivergenceSeriesRefV{
			Reference: p.Reference,
			RefPrice:  p.RefPrice,
			DeltaPct:  p.DeltaPct,
			Firing:    p.Firing,
		})
	}
	return out
}

// divergenceSeriesWithheld writes the response and returns true when the legs do not parse (400) or /v1/price withholds the
// market (404 with the gate's reason), since every point carries our_price.
func (s *Server) divergenceSeriesWithheld(w http.ResponseWriter, r *http.Request, base, quote string) bool {
	baseAsset, berr := canonical.ParseAsset(base)
	quoteAsset, qerr := canonical.ParseAsset(quote)
	if berr != nil || qerr != nil {
		writeProblem(w, r, "https://api.stellarindex.io/errors/invalid-parameter",
			"Invalid pair", http.StatusBadRequest,
			"pair must be <asset_id>~<quote_id> with both legs valid asset ids, e.g. crypto:BTC~fiat:USD")
		return true
	}
	if withheld, reason := s.storedMarketGate(divergenceGateSurface)(r.Context(), base, quote); withheld {
		writePriceWithheldProblem(w, r, baseAsset, quoteAsset, reason)
		return true
	}
	return false
}

// parseWindowDays reads an optional ?window_days= in [1, 365], def when absent; an invalid value writes a 400 rather than being
// silently ignored.
func parseWindowDays(w http.ResponseWriter, r *http.Request, def int) (int, bool) {
	return parseWindowDaysMax(w, r, def, 365)
}

// divergenceMaxWindowDays bounds /v1/divergence: the read is uncached and its cost grows with the window.
const divergenceMaxWindowDays = 30

func parseWindowDaysMax(w http.ResponseWriter, r *http.Request, def, maxDays int) (int, bool) {
	raw := r.URL.Query().Get("window_days")
	if raw == "" {
		return def, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxDays {
		writeProblem(w, r, "https://api.stellarindex.io/errors/invalid-parameter",
			"Invalid window_days", http.StatusBadRequest,
			"window_days must be an integer in [1, "+strconv.Itoa(maxDays)+"]")
		return 0, false
	}
	return n, true
}
