// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

// Package protocolincidents serves the curated records of exploits on protocols we index, from
// `data/*.json` embedded at build time. The checked-in files are the only writer: a record changes
// through review of the PR that edits it, and the explorer reads the same files at build time.
// Records describe mainnet contracts only.
package protocolincidents

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

//go:embed data/*.json
var dataFS embed.FS

// Class is what kind of fault the incident exploited.
type Class string

const (
	ClassOraclePriceManipulation Class = "oracle_price_manipulation"
	ClassAMMAccountingFault      Class = "amm_accounting_fault"
)

// Role is what an affected contract was in the incident.
type Role string

const (
	RoleLendingPool   Role = "lending_pool"
	RoleOracleAdapter Role = "oracle_adapter"
	RolePriceFeed     Role = "price_feed"
	RoleBackstop      Role = "backstop"
	RoleBackstopToken Role = "backstop_token"
	RoleAMMPool       Role = "amm_pool"
)

// EventKind classifies one timeline step.
type EventKind string

const (
	EventCollateral    EventKind = "collateral"
	EventTrade         EventKind = "trade"
	EventOracleRound   EventKind = "oracle_round"
	EventBorrow        EventKind = "borrow"
	EventLiquidation   EventKind = "liquidation"
	EventBadDebt       EventKind = "bad_debt"
	EventBackstopDraw  EventKind = "backstop_draw"
	EventStatusChange  EventKind = "status_change"
	EventLoop          EventKind = "loop"
	EventPoolDepletion EventKind = "pool_depletion"
)

// Basis says how a figure is known. A proved figure is a token amount reconstructed from the
// ledger; an estimate is a USD valuation under a named price basis and is never summed into a total.
type Basis string

const (
	BasisProvedOnchain Basis = "proved_onchain"
	BasisEstimate      Basis = "estimate"
)

// FollowupSource says where a follow-up fact comes from.
type FollowupSource string

const (
	SourceOnchain         FollowupSource = "onchain"
	SourcePublicStatement FollowupSource = "public_statement"
)

// Incident is one protocol incident record.
type Incident struct {
	ID         string      `json:"id"`
	Revision   int         `json:"revision"`
	Title      string      `json:"title"`
	Date       string      `json:"date"`
	Class      Class       `json:"class"`
	Protocols  []string    `json:"protocols"`
	Mechanism  string      `json:"mechanism"`
	Window     Window      `json:"window"`
	Affected   []Affected  `json:"affected"`
	Timeline   []Event     `json:"timeline"`
	Figures    []Figure    `json:"figures"`
	Followups  []Followup  `json:"followups"`
	DataGaps   []string    `json:"data_gaps"`
	References []Reference `json:"references"`
}

// Window is the span of ledgers the timeline covers.
type Window struct {
	FirstLedger    uint32    `json:"first_ledger"`
	LastLedger     uint32    `json:"last_ledger"`
	FirstCloseTime time.Time `json:"first_close_time"`
	LastCloseTime  time.Time `json:"last_close_time"`
}

// Affected is a contract the incident touched, with a readable name.
type Affected struct {
	Contract string `json:"contract"`
	Role     Role   `json:"role"`
	Name     string `json:"name"`
}

// Event is one timeline step, anchored to the transaction that proves it.
type Event struct {
	Ledger    uint32    `json:"ledger"`
	CloseTime time.Time `json:"close_time"`
	TxHash    string    `json:"tx_hash"`
	Kind      EventKind `json:"kind"`
	Text      string    `json:"text"`
}

// AssetRef identifies a token: a classic asset as `<code>-<issuer>` or `native`, its contract, or
// both (then the contract must be the asset's SAC). Code is display text and never identity alone.
type AssetRef struct {
	Asset    string `json:"asset,omitempty"`
	Contract string `json:"contract,omitempty"`
	Code     string `json:"code,omitempty"`
}

// Figure is one number in a record. Amount is a decimal string. A proved figure carries its token;
// an estimate carries a currency, its price basis and the proved figures it values.
type Figure struct {
	Key        string    `json:"key"`
	Label      string    `json:"label"`
	Asset      *AssetRef `json:"asset,omitempty"`
	Currency   string    `json:"currency,omitempty"`
	Amount     string    `json:"amount"`
	Basis      Basis     `json:"basis"`
	PriceBasis string    `json:"price_basis,omitempty"`
	Values     []string  `json:"values,omitempty"`
	Parts      []string  `json:"parts,omitempty"`
	Headline   bool      `json:"headline"`
	LowerBound bool      `json:"lower_bound"`
	Excludes   string    `json:"excludes,omitempty"`
	Note       string    `json:"note,omitempty"`
}

// Followup is a dated fact after the incident; a public statement points at its reference (1-based).
type Followup struct {
	Date      string         `json:"date"`
	Source    FollowupSource `json:"source"`
	Text      string         `json:"text"`
	Reference int            `json:"reference,omitempty"`
}

// Reference is a public source, rendered by the explorer only in the page footer.
type Reference struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

var load = sync.OnceValues(func() ([]Incident, error) { return parse(dataFS) })

// All returns every record, newest first. An error means an embedded file failed validation.
func All() ([]Incident, error) { return load() }

// Filter returns the records naming protocol and contract (each ignored when empty).
func Filter(all []Incident, protocol, contract string) []Incident {
	out := []Incident{}
	for _, inc := range all {
		if protocol != "" && !inc.HasProtocol(protocol) {
			continue
		}
		if contract != "" && !inc.HasContract(contract) {
			continue
		}
		out = append(out, inc)
	}
	return out
}

// ByID returns the record with id.
func ByID(all []Incident, id string) (Incident, bool) {
	for _, inc := range all {
		if inc.ID == id {
			return inc, true
		}
	}
	return Incident{}, false
}

// HasProtocol reports whether the record lists protocol.
func (inc Incident) HasProtocol(protocol string) bool {
	for _, p := range inc.Protocols {
		if p == protocol {
			return true
		}
	}
	return false
}

// HasContract reports whether contract is one of the record's affected contracts.
func (inc Incident) HasContract(contract string) bool {
	for _, a := range inc.Affected {
		if a.Contract == contract {
			return true
		}
	}
	return false
}

// Headlines returns the figures marked headline, in record order.
func (inc Incident) Headlines() []Figure {
	out := []Figure{}
	for _, f := range inc.Figures {
		if f.Headline {
			out = append(out, f)
		}
	}
	return out
}

func parse(fsys fs.FS) ([]Incident, error) {
	entries, err := fs.ReadDir(fsys, "data")
	if err != nil {
		return nil, fmt.Errorf("protocolincidents: read embedded dir: %w", err)
	}
	var out []Incident
	seen := map[string]bool{}
	for _, e := range entries {
		raw, err := fs.ReadFile(fsys, "data/"+e.Name())
		if err != nil {
			return nil, fmt.Errorf("protocolincidents: read %s: %w", e.Name(), err)
		}
		inc, err := decode(raw)
		if err != nil {
			return nil, fmt.Errorf("protocolincidents: %s: %w", e.Name(), err)
		}
		if e.Name() != inc.ID+".json" {
			return nil, fmt.Errorf("protocolincidents: %s: file name must be <id>.json", e.Name())
		}
		if seen[inc.ID] {
			return nil, fmt.Errorf("protocolincidents: duplicate id %q", inc.ID)
		}
		seen[inc.ID] = true
		out = append(out, inc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Window.FirstCloseTime.After(out[j].Window.FirstCloseTime) })
	return out, nil
}

func decode(raw []byte) (Incident, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var inc Incident
	if err := dec.Decode(&inc); err != nil {
		return Incident{}, fmt.Errorf("decode: %w", err)
	}
	if dec.More() {
		return Incident{}, errors.New("trailing data after the record")
	}
	if err := Validate(inc); err != nil {
		return Incident{}, err
	}
	return inc, nil
}

var (
	idRE       = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}-[a-z0-9]+(-[a-z0-9]+)*$`)
	protocolRE = regexp.MustCompile(`^[a-z0-9_]+$`)
	keyRE      = regexp.MustCompile(`^[a-z0-9]+(_[a-z0-9]+)*$`)
	txHashRE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	decimalRE  = regexp.MustCompile(`^(0|[1-9]\d*)(\.\d+)?$`)
	// Free text names roles, never addresses or links: links live in references only.
	strkeyRE = regexp.MustCompile(`\b[GC][A-Z2-7]{55}\b`)
	linkRE   = regexp.MustCompile(`(?i)https?://|www\.`)
)

const (
	maxMechanismLen = 300
	maxEventTextLen = 160
)

// Validate checks every invariant a record must hold before it is served.
func Validate(inc Incident) error {
	if err := validateHeader(inc); err != nil {
		return err
	}
	if err := validateAffected(inc.Affected); err != nil {
		return err
	}
	if err := validateTimeline(inc); err != nil {
		return err
	}
	if err := validateFigures(inc.Figures); err != nil {
		return err
	}
	if err := validateFollowups(inc); err != nil {
		return err
	}
	for _, g := range inc.DataGaps {
		if err := requireText("data gap", g, 0); err != nil {
			return err
		}
	}
	return validateReferences(inc.References)
}

func validateHeader(inc Incident) error {
	if !idRE.MatchString(inc.ID) || !strings.HasPrefix(inc.ID, inc.Date+"-") {
		return fmt.Errorf("id %q must be <date>-<slug> for date %q", inc.ID, inc.Date)
	}
	if _, err := time.Parse(time.DateOnly, inc.Date); err != nil {
		return fmt.Errorf("date %q: %w", inc.Date, err)
	}
	if inc.Revision < 1 {
		return errors.New("revision must be at least 1")
	}
	if err := requireText("title", inc.Title, 120); err != nil {
		return err
	}
	switch inc.Class {
	case ClassOraclePriceManipulation, ClassAMMAccountingFault:
	default:
		return fmt.Errorf("class %q is not a known class", inc.Class)
	}
	if len(inc.Protocols) == 0 {
		return errors.New("protocols is empty")
	}
	for _, p := range inc.Protocols {
		if !protocolRE.MatchString(p) {
			return fmt.Errorf("protocol %q is not a registry name", p)
		}
	}
	if err := requireText("mechanism", inc.Mechanism, maxMechanismLen); err != nil {
		return err
	}
	if !oneSentence(inc.Mechanism) {
		return fmt.Errorf("mechanism must be one sentence: %q", inc.Mechanism)
	}
	return nil
}

// oneSentence: a single terminal full stop, none mid-text before a space (decimals like 0.05 pass).
func oneSentence(s string) bool {
	return strings.HasSuffix(s, ".") && !strings.Contains(strings.TrimSuffix(s, "."), ". ")
}

func validateAffected(affected []Affected) error {
	if len(affected) == 0 {
		return errors.New("affected is empty")
	}
	seen := map[string]bool{}
	for _, a := range affected {
		if !canonical.IsContractID(a.Contract) {
			return fmt.Errorf("affected contract %q is not a contract id", a.Contract)
		}
		if seen[a.Contract] {
			return fmt.Errorf("affected contract %s listed twice", a.Contract)
		}
		seen[a.Contract] = true
		switch a.Role {
		case RoleLendingPool, RoleOracleAdapter, RolePriceFeed, RoleBackstop, RoleBackstopToken, RoleAMMPool:
		default:
			return fmt.Errorf("affected %s: unknown role %q", a.Contract, a.Role)
		}
		if err := requireText("affected name", a.Name, 60); err != nil {
			return err
		}
	}
	return nil
}

func validateTimeline(inc Incident) error {
	if len(inc.Timeline) == 0 {
		return errors.New("timeline is empty")
	}
	for i, e := range inc.Timeline {
		if !txHashRE.MatchString(e.TxHash) {
			return fmt.Errorf("timeline[%d]: tx hash %q is not 64 lowercase hex", i, e.TxHash)
		}
		if e.Ledger == 0 || e.CloseTime.IsZero() || e.CloseTime.Location() != time.UTC {
			return fmt.Errorf("timeline[%d]: ledger and a UTC close time are required", i)
		}
		switch e.Kind {
		case EventCollateral, EventTrade, EventOracleRound, EventBorrow, EventLiquidation, EventBadDebt,
			EventBackstopDraw, EventStatusChange, EventLoop, EventPoolDepletion:
		default:
			return fmt.Errorf("timeline[%d]: unknown kind %q", i, e.Kind)
		}
		if err := requireText("timeline text", e.Text, maxEventTextLen); err != nil {
			return err
		}
		if i > 0 {
			prev := inc.Timeline[i-1]
			if e.Ledger < prev.Ledger || e.CloseTime.Before(prev.CloseTime) {
				return fmt.Errorf("timeline[%d]: out of ledger order", i)
			}
		}
	}
	first, last := inc.Timeline[0], inc.Timeline[len(inc.Timeline)-1]
	w := inc.Window
	if w.FirstLedger != first.Ledger || w.LastLedger != last.Ledger ||
		!w.FirstCloseTime.Equal(first.CloseTime) || !w.LastCloseTime.Equal(last.CloseTime) {
		return errors.New("window must span exactly the first and last timeline events")
	}
	if inc.Date != first.CloseTime.Format(time.DateOnly) {
		return fmt.Errorf("date %s is not the first event's UTC day", inc.Date)
	}
	return nil
}

func validateFigures(figures []Figure) error {
	byKey := map[string]Figure{}
	for _, f := range figures {
		if !keyRE.MatchString(f.Key) {
			return fmt.Errorf("figure key %q is not snake_case", f.Key)
		}
		if _, dup := byKey[f.Key]; dup {
			return fmt.Errorf("figure key %q listed twice", f.Key)
		}
		byKey[f.Key] = f
	}
	for _, f := range figures {
		if err := validateFigure(f, byKey); err != nil {
			return fmt.Errorf("figure %s: %w", f.Key, err)
		}
	}
	return nil
}

func validateFigure(f Figure, byKey map[string]Figure) error {
	if !decimalRE.MatchString(f.Amount) {
		return fmt.Errorf("amount %q is not a non-negative decimal string", f.Amount)
	}
	for _, t := range []struct{ field, s string }{{"label", f.Label}, {"price basis", f.PriceBasis}, {"excludes", f.Excludes}, {"note", f.Note}} {
		if err := checkText(t.field, t.s, 0); err != nil {
			return err
		}
	}
	if f.Label == "" {
		return errors.New("label is required")
	}
	if f.LowerBound != (f.Excludes != "") {
		return errors.New("a lower bound must name what it excludes, and only a lower bound may")
	}
	switch f.Basis {
	case BasisProvedOnchain:
		return validateProved(f, byKey)
	case BasisEstimate:
		return validateEstimate(f, byKey)
	default:
		return fmt.Errorf("unknown basis %q", f.Basis)
	}
}

func validateProved(f Figure, byKey map[string]Figure) error {
	if f.Asset == nil {
		return errors.New("a proved figure needs its token")
	}
	if err := ValidateAsset(*f.Asset); err != nil {
		return err
	}
	if f.Currency != "" || f.PriceBasis != "" || len(f.Values) > 0 {
		return errors.New("a proved figure carries no currency, price basis or valued figures")
	}
	if len(f.Parts) == 0 {
		return nil
	}
	sum := new(big.Rat)
	for _, k := range f.Parts {
		p, ok := byKey[k]
		if !ok || k == f.Key {
			return fmt.Errorf("part %q is not another figure", k)
		}
		if p.Basis != BasisProvedOnchain || p.Asset == nil || *p.Asset != *f.Asset {
			return fmt.Errorf("part %q must be a proved figure in the same token", k)
		}
		if p.LowerBound {
			return fmt.Errorf("part %q is a lower bound; the total would need to be one too", k)
		}
		v, _ := new(big.Rat).SetString(p.Amount)
		sum.Add(sum, v)
	}
	total, _ := new(big.Rat).SetString(f.Amount)
	if sum.Cmp(total) != 0 {
		return fmt.Errorf("amount %s is not the exact sum of its parts (%s)", f.Amount, sum.FloatString(7))
	}
	return nil
}

func validateEstimate(f Figure, byKey map[string]Figure) error {
	if f.Asset != nil || len(f.Parts) > 0 {
		return errors.New("an estimate is a valuation, never a token amount or a total of parts")
	}
	if f.Currency != "USD" {
		return fmt.Errorf("an estimate's currency must be USD, got %q", f.Currency)
	}
	if f.PriceBasis == "" {
		return errors.New("an estimate must name its price basis")
	}
	if f.Headline {
		return errors.New("an estimate is never a headline figure")
	}
	if len(f.Values) == 0 {
		return errors.New("an estimate must name the proved figures it values")
	}
	for _, k := range f.Values {
		v, ok := byKey[k]
		if !ok || v.Basis != BasisProvedOnchain {
			return fmt.Errorf("valued figure %q must be a proved figure", k)
		}
	}
	return nil
}

// ValidateAsset enforces asset identity: a classic asset or native, a contract, or both when the
// contract is that asset's mainnet SAC; a code is never identity on its own.
func ValidateAsset(a AssetRef) error {
	if a.Asset == "" && a.Contract == "" {
		return fmt.Errorf("asset with code %q has no identity (asset id or contract)", a.Code)
	}
	if a.Contract != "" && !canonical.IsContractID(a.Contract) {
		return fmt.Errorf("asset contract %q is not a contract id", a.Contract)
	}
	if a.Asset == "" {
		return nil
	}
	parsed, err := canonical.ParseAsset(a.Asset)
	if err != nil {
		return fmt.Errorf("asset %q: %w", a.Asset, err)
	}
	switch parsed.Type {
	case canonical.AssetClassic:
		if a.Code != parsed.Code {
			return fmt.Errorf("asset %q: code %q does not match", a.Asset, a.Code)
		}
	case canonical.AssetNative:
		if a.Code != "XLM" {
			return fmt.Errorf("native asset code must be XLM, got %q", a.Code)
		}
	default:
		return fmt.Errorf("asset %q must be classic or native; a contract token goes in contract", a.Asset)
	}
	if parsed.String() != a.Asset {
		return fmt.Errorf("asset %q is not in canonical form %q", a.Asset, parsed.String())
	}
	if a.Contract != "" {
		sac, err := parsed.SacContractID()
		if err != nil {
			return fmt.Errorf("asset %q: %w", a.Asset, err)
		}
		if sac != a.Contract {
			return fmt.Errorf("contract %s is not the SAC of %s (%s)", a.Contract, a.Asset, sac)
		}
	}
	return nil
}

func validateFollowups(inc Incident) error {
	for i, f := range inc.Followups {
		if _, err := time.Parse(time.DateOnly, f.Date); err != nil {
			return fmt.Errorf("followup[%d] date %q: %w", i, f.Date, err)
		}
		if f.Date < inc.Date {
			return fmt.Errorf("followup[%d] predates the incident", i)
		}
		if err := requireText("followup", f.Text, 0); err != nil {
			return err
		}
		switch f.Source {
		case SourceOnchain:
			if f.Reference != 0 {
				return fmt.Errorf("followup[%d]: only a public statement cites a reference", i)
			}
		case SourcePublicStatement:
			if f.Reference < 1 || f.Reference > len(inc.References) {
				return fmt.Errorf("followup[%d]: a public statement must cite a reference", i)
			}
		default:
			return fmt.Errorf("followup[%d]: unknown source %q", i, f.Source)
		}
	}
	return nil
}

func validateReferences(refs []Reference) error {
	seen := map[string]bool{}
	for _, r := range refs {
		u, err := url.Parse(r.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("reference %q must be an https URL", r.URL)
		}
		if seen[r.URL] {
			return fmt.Errorf("reference %s listed twice", r.URL)
		}
		seen[r.URL] = true
		if err := requireText("reference title", r.Title, 120); err != nil {
			return err
		}
	}
	return nil
}

// requireText is [checkText] for a field that must not be blank.
func requireText(field, s string, maxLen int) error {
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("%s is required", field)
	}
	return checkText(field, s, maxLen)
}

// checkText rejects links and raw addresses in display text; max 0 means unbounded.
func checkText(field, s string, maxLen int) error {
	if maxLen > 0 && len([]rune(s)) > maxLen {
		return fmt.Errorf("%s is longer than %d characters: %q", field, maxLen, s)
	}
	if linkRE.MatchString(s) {
		return fmt.Errorf("%s carries a link; links belong in references: %q", field, s)
	}
	if strkeyRE.MatchString(s) {
		return fmt.Errorf("%s carries a raw address; name the role instead: %q", field, s)
	}
	return nil
}
