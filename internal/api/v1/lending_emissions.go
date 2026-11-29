package v1

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	blend_emitter "github.com/Stellar-Index/StellarIndex/internal/sources/blend_emitter"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blnt"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// lendingEmissionsReader is the lake read of a pool's emission streams.
type lendingEmissionsReader interface {
	LendingEmissions(ctx context.Context, pool string, tiered bool) (clickhouse.LendingEmissionsState, error)
}

// lendingEmissionClaimReader is the claim totals behind GET /v1/lending/pools/{pool}/emissions.
type lendingEmissionClaimReader interface {
	LendingEmissionClaims(ctx context.Context, pool string, isBLNT bool, asOf time.Time) (timescale.LendingEmissionClaims, error)
}

var (
	_ lendingEmissionsReader     = (*clickhouse.ExplorerReader)(nil)
	_ lendingEmissionClaimReader = (*timescale.Store)(nil)
	_ lendingEmissionClaimReader = (*CachedLendingReader)(nil)
)

// LendingEmissionsView is the GET /v1/lending/pools/{pool}/emissions body: the pool's emission streams from contract storage
// and its claim totals from events. Amounts are base-unit decimal strings of the emission token.
type LendingEmissionsView struct {
	Pool     string `json:"pool"`
	Protocol string `json:"protocol"` // blend | blnt
	// EmissionToken is the pool instance's BLNDTkn (Blend) or BLNTTkn (BLNT); null when unread.
	EmissionToken         *string `json:"emission_token"`
	EmissionTokenDecimals *int    `json:"emission_token_decimals"`
	// EmissionTokenPriceUSD is the current USD price per whole emission token every usd_per_day uses; null when unpriced.
	EmissionTokenPriceUSD *string `json:"emission_token_price_usd"`
	// EPSDecimals scales every eps: eps / 10^eps_decimals is emission-token base units per second.
	EPSDecimals int `json:"eps_decimals"`
	// StorageAvailable is false when the emission streams cannot be read; StorageUnavailableReason says why and the
	// reserves and backstop lists are empty.
	StorageAvailable         bool    `json:"storage_available"`
	StorageUnavailableReason *string `json:"storage_unavailable_reason,omitempty"`
	// StreamsIncompleteReason is set when reserves may miss a stream that exists: the pool's reserve list is unread
	// (reserve_list_unread, so no reserve stream is read) or a stream entry failed to decode (emission_stream_undecodable).
	StreamsIncompleteReason *string                       `json:"streams_incomplete_reason"`
	Reserves                []LendingReserveEmissionView  `json:"reserves"`
	Backstop                []LendingBackstopEmissionView `json:"backstop"`
	Claims                  LendingEmissionClaimsView     `json:"claims"`
	AsOfLedger              uint32                        `json:"as_of_ledger,omitempty"`
	// AsOfTime is when live and the 30-day claim window are judged.
	AsOfTime WireTime `json:"as_of_time"`

	reserveList []string // the pool's ResList; nil when unread
	undecodable []uint32 // reserve token ids whose stream entry failed to decode
	// fundingReason is why the streams are not known to be funded (unfunded_credit, backfill_unread); "" when funded.
	fundingReason string
}

// LendingEmissionStreamView is one emission stream's storage entry.
type LendingEmissionStreamView struct {
	EPS        string   `json:"eps"`
	Expiration WireTime `json:"expiration"`
	LastUpdate WireTime `json:"last_update"`
	Live       bool     `json:"live"`     // expiration is after as_of_time
	Archived   bool     `json:"archived"` // the entry is TTL-archived: its last written value, restorable but not live
	LendingEmissionRateView
}

// LendingReserveEmissionView is one reserve token's stream: token_id = reserve_index*2 (borrow, dToken) or +1 (supply, bToken).
type LendingReserveEmissionView struct {
	TokenID uint32  `json:"token_id"`
	Asset   *string `json:"asset"` // null when the id is past the pool's reserve list
	Side    string  `json:"side"`
	LendingEmissionStreamView
	// EmissionsAPR is usd_per_day x 365 / the side's current USD size (supplied or borrowed) at 4 dp, "0.0000" for an ended
	// stream; null with EmissionsAPRReason when the USD rate or the side's size is unavailable or the side is empty.
	EmissionsAPR       *string `json:"emissions_apr"`
	EmissionsAPRReason *string `json:"emissions_apr_reason"`
}

// LendingBackstopEmissionView is the pool's stream in its backstop; Tier is null for Blend's single stream.
type LendingBackstopEmissionView struct {
	Tier *string `json:"tier"`
	LendingEmissionStreamView
}

// LendingEmissionClaimsView is the pool's claim totals; Backstop is null when backstop claims cannot be attributed to the pool.
type LendingEmissionClaimsView struct {
	Available                 bool                           `json:"available"`
	UnavailableReason         *string                        `json:"unavailable_reason,omitempty"`
	Pool                      *LendingClaimTotalsView        `json:"pool"`
	Backstop                  []LendingBackstopClaimTierView `json:"backstop"`
	BackstopUnavailableReason *string                        `json:"backstop_unavailable_reason,omitempty"`
	// LowerBound: the totals may miss claims, because the protocol's projection is not verified back to its first ledger
	// (history_unverified, history_verdict_stale or _unread) or a claim's amount was not decoded (amount_unread).
	LowerBound       bool    `json:"lower_bound"`
	LowerBoundReason *string `json:"lower_bound_reason,omitempty"`
}

// LendingClaimTotalsView is one claim stream's totals; amount is the emission token claimed, in base units.
type LendingClaimTotalsView struct {
	Claims      int64  `json:"claims"`
	Claims30d   int64  `json:"claims_30d"`
	Claimers    int64  `json:"claimers"`
	Claimers30d int64  `json:"claimers_30d"`
	Amount      string `json:"amount"`
	Amount30d   string `json:"amount_30d"`
}

// LendingBackstopClaimTierView is one BLNT backstop tier's claims: the BLNT claimed, the backstop LP tokens it bought, and the
// tier shares minted to the claimer (shares, not a token payout).
type LendingBackstopClaimTierView struct {
	Tier string `json:"tier"`
	LendingClaimTotalsView
	LPTokens        string `json:"lp_tokens"`
	LPTokens30d     string `json:"lp_tokens_30d"`
	SharesMinted    string `json:"shares_minted"`
	SharesMinted30d string `json:"shares_minted_30d"`
}

const (
	emissionsReasonV1         = "blend_v1_emission_storage_unverified"
	emissionsReasonNoReader   = "emission_storage_reader_unavailable"
	emissionsReasonNoClaims   = "claim_reader_unavailable"
	emissionsReasonBlendBstop = "blend_backstop_claim_names_no_pool"
	// emissionsReasonAmountUnread: a claim row with a NULL amount is counted but not summed.
	emissionsReasonAmountUnread = "amount_unread"
)

// errNoEmissionClaimReader is a lending reader wired without claim totals; zeros would read as "nothing claimed".
var errNoEmissionClaimReader = errors.New("lending: emission claim reader not wired")

// handleLendingPoolEmissions serves GET /v1/lending/pools/{pool}/emissions.
func (s *Server) handleLendingPoolEmissions(w http.ResponseWriter, r *http.Request) {
	pool := r.PathValue("pool")
	if !canonical.IsContractID(pool) {
		writeProblem(w, r, "https://api.stellarindex.io/errors/invalid-pool",
			"Invalid pool", http.StatusBadRequest, "pool must be a C-strkey contract id")
		return
	}
	if s.Lending == nil {
		writeLendingPoolNotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), maxHandlerBudget)
	defer cancel()
	protocol, reason, err := s.backstopLineage(ctx, pool)
	if err != nil {
		s.writeLendingLookupError(ctx, w, r, "lending emissions lineage", pool, err)
		return
	}
	if protocol == "" {
		writeLendingPoolNotFound(w, r)
		return
	}
	asOf := time.Now().UTC()
	view := LendingEmissionsView{
		Pool: pool, Protocol: protocol, EPSDecimals: clickhouse.EmissionEPSDecimals, AsOfTime: WireTime(asOf),
		Reserves: []LendingReserveEmissionView{}, Backstop: []LendingBackstopEmissionView{},
	}
	isBLNT := protocol == blnt.SourceName
	var flags Flags
	if reason == backstopReasonV1 {
		view.StorageUnavailableReason = strRef(emissionsReasonV1)
	} else if err := s.fillEmissionStreams(ctx, &view, isBLNT, &flags); err != nil {
		s.writeLendingLookupError(ctx, w, r, "LendingEmissions", pool, err)
		return
	} else if view.StorageAvailable {
		s.valueEmissions(ctx, &view, &flags)
	}
	if err := s.fillEmissionClaims(ctx, &view, isBLNT, asOf, &flags); err != nil {
		s.writeLendingLookupError(ctx, w, r, "LendingEmissionClaims", pool, err)
		return
	}
	wm, stale, _ := s.lakeWatermark(ctx)
	view.AsOfLedger = wm
	flags.Stale = flags.Stale || stale
	writeEnvelope(w, Envelope{Data: view, AsOf: WireTime(asOf), Flags: flags})
}

func writeLendingPoolNotFound(w http.ResponseWriter, r *http.Request) {
	writeProblem(w, r, "https://api.stellarindex.io/errors/pool-not-found",
		"Lending pool not found", http.StatusNotFound, "no Blend or BLNT lending pool is known at this contract id")
}

func (s *Server) fillEmissionStreams(ctx context.Context, view *LendingEmissionsView, isBLNT bool, flags *Flags) error {
	er, ok := s.Explorer.(lendingEmissionsReader)
	if s.Explorer == nil || !ok {
		view.StorageUnavailableReason = strRef(emissionsReasonNoReader)
		return nil
	}
	st, err := er.LendingEmissions(ctx, view.Pool, isBLNT)
	if err != nil {
		return err
	}
	if st.Instance == nil {
		view.StorageUnavailableReason = strRef(backstopReasonNoState)
		return nil
	}
	view.StorageAvailable = true
	asOf := time.Time(view.AsOfTime)
	if st.EmissionToken != "" {
		view.EmissionToken = strRef(st.EmissionToken)
		d, known, err := s.lakeTokenDecimals(ctx, st.EmissionToken)
		switch {
		case err != nil: // an unread scale is not an undeclared one: served null but never cached
			flags.Degraded = true
		case known:
			view.EmissionTokenDecimals = &d
		}
	}
	view.reserveList, view.undecodable = st.ReserveList, st.UndecodableTokenIDs
	var fundingFailed bool
	view.fundingReason, fundingFailed = s.fundingReasonNow(ctx, st, isBLNT)
	flags.Degraded = flags.Degraded || fundingFailed
	switch {
	case st.ReserveList == nil:
		view.StreamsIncompleteReason = strRef(emissionResListUnread)
	case len(st.UndecodableTokenIDs) > 0:
		view.StreamsIncompleteReason = strRef(emissionStreamBad)
	}
	for _, re := range st.Reserves {
		view.Reserves = append(view.Reserves, LendingReserveEmissionView{
			TokenID: re.TokenID, Asset: nonEmptyPtr(re.Asset), Side: re.Side, LendingEmissionStreamView: emissionStreamView(re.Data, re.Archived, asOf),
		})
	}
	for _, b := range st.Backstop {
		view.Backstop = append(view.Backstop, LendingBackstopEmissionView{
			Tier: nonEmptyPtr(b.Tier), LendingEmissionStreamView: emissionStreamView(b.Data, b.Archived, asOf),
		})
	}
	return nil
}

// backstopFundingReason is why a Blend pool's emission streams are not known to be funded from the flag alone: its
// backstop's Backfill flag is set (it credits BLND the emitter has not sent) or unread. BLNT's backstop has no such flag.
func backstopFundingReason(st clickhouse.LendingEmissionsState, isBLNT bool) string {
	switch {
	case isBLNT || st.Instance == nil || st.Instance.Backstop == "":
		return ""
	case st.BackstopBackfill == nil:
		return emissionBackfillUnread
	case *st.BackstopBackfill:
		return emissionUnfundedCredit
	}
	return ""
}

// emitterDropReader reads whether the Blend emitter's `drop` has paid an address; the Postgres store is one.
type emitterDropReader interface {
	BlendEmitterDroppedTo(ctx context.Context, recipient string) (bool, error)
}

var errNoEmitterDropReader = errors.New("lending: emitter drop reader not wired")

// BlendEmitterDroppedTo is a pass-through; errNoEmitterDropReader when the upstream records no emitter events.
func (c *CachedLendingReader) BlendEmitterDroppedTo(ctx context.Context, backstop string) (bool, error) {
	if up, ok := c.upstream.(emitterDropReader); ok {
		return up.BlendEmitterDroppedTo(ctx, backstop)
	}
	return false, errNoEmitterDropReader
}

// dropState is what is known of the emitter's drop to a backstop.
type dropState int

const (
	dropUnknown dropState = iota // no reader, or blend_emitter is not verified from its genesis: a missing row proves nothing
	dropFailed                   // the drop read or the blend_emitter verdict failed or is stale: retry, never store
	dropNone                     // blend_emitter is verified from its genesis and holds no drop to the backstop
	dropPaid
)

// backstopDropped is whether the emitter's drop has paid backstop, which carries the BLND for all of its backfill credit
// (Blend V2 backstop `drop` and `distribute`). A recorded drop is proof; its absence is proof only once the
// blend_emitter projection is verified from the emitter's genesis, which precedes every backstop's creation.
func (s *Server) backstopDropped(ctx context.Context, backstop string) dropState {
	dr, ok := s.Lending.(emitterDropReader)
	if !ok {
		return dropUnknown
	}
	dropped, err := dr.BlendEmitterDroppedTo(ctx, backstop)
	switch {
	case err != nil:
		s.logger.Warn("lending emissions: emitter drop read failed", "backstop", backstop, "err", err)
		return dropFailed
	case dropped:
		return dropPaid
	}
	switch s.projectionHistoryVerdicts(ctx, blend_emitter.SourceName)[blend_emitter.SourceName] {
	case historyVerified:
		return dropNone
	case historyVerdictStale, historyVerdictUnread:
		return dropFailed
	case historyUnverified:
	}
	return dropUnknown
}

// fundingReasonNow is backstopFundingReason, cleared when the emitter's drop has paid the backstop's backfill. A set
// flag is unfunded_credit only when no drop is known; degraded reports a failed read behind it.
func (s *Server) fundingReasonNow(ctx context.Context, st clickhouse.LendingEmissionsState, isBLNT bool) (why string, degraded bool) {
	if why = backstopFundingReason(st, isBLNT); why != emissionUnfundedCredit {
		return why, false
	}
	switch s.backstopDropped(ctx, st.Instance.Backstop) {
	case dropPaid:
		return "", false
	case dropNone:
		return why, false
	case dropFailed:
		return emissionBackfillUnread, true
	case dropUnknown:
	}
	return emissionBackfillUnread, false
}

// backstopBackfillReader reads a Blend backstop's Backfill flag history; the ClickHouse explorer reader is one.
type backstopBackfillReader interface {
	BackstopBackfillHistory(ctx context.Context, backstop string, from, to time.Time) (clickhouse.BackstopBackfillHistory, error)
}

// fundingAt is why [start, end) of a stream paid from the backstop's emissions is not known to be funded; "" when funded.
type fundingAt func(start, end time.Time) string

// backfillFunding is the funding verdict over [from, to) per bucket, from the Backfill flag in force in each bucket, never
// today's. A backstop the emitter's drop has paid was funded throughout. nil when every bucket is funded. degraded: a
// failed drop read left a set flag's buckets backfill_unread, so the body is not the one a retry would give.
func (s *Server) backfillFunding(ctx context.Context, st clickhouse.LendingEmissionsState, isBLNT bool, from, to time.Time) (_ fundingAt, degraded bool, _ error) {
	if isBLNT || st.Instance == nil || st.Instance.Backstop == "" {
		return nil, false, nil
	}
	drop := s.backstopDropped(ctx, st.Instance.Backstop)
	if drop == dropPaid {
		return nil, false, nil
	}
	unread := func(time.Time, time.Time) string { return emissionBackfillUnread }
	br, ok := s.Explorer.(backstopBackfillReader)
	if !ok {
		return unread, false, nil
	}
	h, err := br.BackstopBackfillHistory(ctx, st.Instance.Backstop, from, to)
	switch {
	case errors.Is(err, clickhouse.ErrLendingHistoryNotReady):
		return unread, false, nil
	case err != nil:
		return nil, false, err
	}
	funding := func(start, end time.Time) string {
		why := backfillWindowVerdict(h, st.BackstopBackfill, start, end)
		if why == emissionUnfundedCredit && drop != dropNone {
			return emissionBackfillUnread // the credit may have been paid: no drop is not known
		}
		return why
	}
	return funding, drop == dropFailed && funding(from, to) == emissionBackfillUnread, nil
}

// backfillWindowVerdict: backfill_unread when the flag is unknown at any time in [start, end), unfunded_credit when it
// is set at any time in it, "" when cleared throughout. Hours past the history's coverage take the flag read now.
func backfillWindowVerdict(h clickhouse.BackstopBackfillHistory, now *bool, start, end time.Time) string {
	flags := []*bool{h.Seed}
	for _, c := range h.Changes {
		switch {
		case !c.CloseTime.After(start):
			flags[0] = c.Value // in force when the bucket opens
		case c.CloseTime.Before(end):
			flags = append(flags, c.Value)
		}
	}
	if end.After(h.Coverage.ThroughTime.Truncate(time.Hour)) {
		flags = append(flags, now)
	}
	reason := ""
	for _, f := range flags {
		switch {
		case f == nil:
			return emissionBackfillUnread
		case *f:
			reason = emissionUnfundedCredit
		}
	}
	return reason
}

func emissionStreamView(d clickhouse.EmissionData, archived bool, asOf time.Time) LendingEmissionStreamView {
	exp := unixSeconds(d.Expiration)
	return LendingEmissionStreamView{
		EPS: strconv.FormatUint(d.EPS, 10), Expiration: WireTime(exp), LastUpdate: WireTime(unixSeconds(d.LastTime)),
		Live: exp.After(asOf), Archived: archived,
	}
}

// unixSeconds is a contract u64 timestamp; one past int64 is clamped, which no real ledger time reaches.
func unixSeconds(u uint64) time.Time {
	if u > math.MaxInt64 {
		u = math.MaxInt64
	}
	return time.Unix(int64(u), 0).UTC() //nolint:gosec // clamped above
}

func (s *Server) fillEmissionClaims(ctx context.Context, view *LendingEmissionsView, isBLNT bool, asOf time.Time, flags *Flags) error {
	cr, ok := s.Lending.(lendingEmissionClaimReader)
	if !ok {
		view.Claims.UnavailableReason = strRef(emissionsReasonNoClaims)
		return nil
	}
	c, err := cr.LendingEmissionClaims(ctx, view.Pool, isBLNT, asOf)
	if errors.Is(err, errNoEmissionClaimReader) {
		view.Claims.UnavailableReason = strRef(emissionsReasonNoClaims)
		return nil
	}
	if err != nil {
		return err
	}
	pool := claimTotalsView(c.Pool)
	view.Claims.Available, view.Claims.Pool = true, &pool
	// Pool and BLNT backstop claims are both written by the protocol's own projection.
	source := "blend"
	if isBLNT {
		source = blnt.SourceName
	}
	switch s.projectionHistoryVerdicts(ctx, source)[source] {
	case historyVerified:
	case historyVerdictStale:
		view.Claims.LowerBound, view.Claims.LowerBoundReason, flags.Stale = true, strRef(earningsReasonHistoryVerdictStale), true
	case historyVerdictUnread:
		view.Claims.LowerBound, view.Claims.LowerBoundReason, flags.Degraded = true, strRef(earningsReasonHistoryVerdictUnread), true
	case historyUnverified:
		view.Claims.LowerBound, view.Claims.LowerBoundReason = true, strRef(earningsReasonHistoryUnverified)
	}
	if !view.Claims.LowerBound && claimAmountsUnread(c) {
		view.Claims.LowerBound, view.Claims.LowerBoundReason = true, strRef(emissionsReasonAmountUnread)
	}
	if !isBLNT {
		view.Claims.BackstopUnavailableReason = strRef(emissionsReasonBlendBstop)
		return nil
	}
	view.Claims.Backstop = []LendingBackstopClaimTierView{}
	for _, b := range c.Backstop {
		view.Claims.Backstop = append(view.Claims.Backstop, LendingBackstopClaimTierView{
			Tier: b.Tier, LendingClaimTotalsView: claimTotalsView(b.LendingClaimTotals),
			LPTokens: b.LP.String(), LPTokens30d: b.LP30d.String(), SharesMinted: b.Shares.String(), SharesMinted30d: b.Shares30d.String(),
		})
	}
	return nil
}

func claimAmountsUnread(c timescale.LendingEmissionClaims) bool {
	if c.Pool.AmountUnread > 0 {
		return true
	}
	for _, b := range c.Backstop {
		if b.AmountUnread > 0 {
			return true
		}
	}
	return false
}

func claimTotalsView(t timescale.LendingClaimTotals) LendingClaimTotalsView {
	return LendingClaimTotalsView{
		Claims: t.Claims, Claims30d: t.Claims30d, Claimers: t.Claimers, Claimers30d: t.Claimers30d,
		Amount: t.Amount.String(), Amount30d: t.Amount30d.String(),
	}
}
