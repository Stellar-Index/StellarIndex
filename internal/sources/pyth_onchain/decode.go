package pyth_onchain

import (
	"fmt"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/events"
	"github.com/Stellar-Index/StellarIndex/internal/scval"
)

// opIndexFanoutStride spaces one event's members in the synthetic op_index (two feeds today).
const opIndexFanoutStride = 1024

// eventFanoutStride bounds the events one operation can emit before their OpIndex blocks collide.
const eventFanoutStride = 64

// opIndexFanoutMax keeps the packed op_index within uint32: 2^32 / (64*1024) = 65536.
const opIndexFanoutMax = (1 << 32) / (eventFanoutStride * opIndexFanoutStride)

// maxExponent is the widest scale oracle_updates holds (OracleUpdate.Decimals, NUMERIC(38)).
const maxExponent = 38

// memberArity is the stored tuple (feed id, value, exponent, unix timestamp, sample admitted).
const memberArity = 5

func classify(e *events.Event) bool {
	return len(e.Topic) >= 1 && e.Topic[0] == topicPricePushed
}

func unpersistedTopic(e *events.Event) (string, bool) {
	if len(e.Topic) == 0 {
		return "", false
	}
	sym, ok := unpersistedTopics[e.Topic[0]]
	return sym, ok
}

// member is one stored price. SampleAdmitted is the tuple's trailing bool; the contract spec names
// it "sample admitted" (a TWAP sample), and it does not gate the stored spot price.
type member struct {
	FeedID         uint32
	Value          uint64
	Exponent       uint32
	UnixTimestamp  uint64
	SampleAdmitted bool
}

// decodePricePushed turns one price_pushed into one OracleUpdate per member, price = value × 10^-exp.
// Any malformed member fails the whole event, so a partial push is never written.
func decodePricePushed(e *events.Event, closedAt time.Time) ([]canonical.OracleUpdate, error) {
	if !classify(e) {
		return nil, ErrNotPricePushed
	}
	if len(e.Topic) != 1 {
		return nil, fmt.Errorf("%w: want 1 topic, got %d", ErrMalformedPayload, len(e.Topic))
	}
	members, err := decodeBody(e.Value)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMalformedPayload, err)
	}
	if err := checkFanoutBounds(e, len(members)); err != nil {
		return nil, err
	}
	out := make([]canonical.OracleUpdate, 0, len(members))
	for i, m := range members {
		u, err := toUpdate(e, closedAt, i, m)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

func toUpdate(e *events.Event, closedAt time.Time, i int, m member) (canonical.OracleUpdate, error) {
	if m.Value == 0 {
		return canonical.OracleUpdate{}, fmt.Errorf("%w: feed %d value 0", ErrNonPositivePrice, m.FeedID)
	}
	if m.Exponent > maxExponent {
		return canonical.OracleUpdate{}, fmt.Errorf("%w: feed %d exponent %d > %d", ErrExponentRange, m.FeedID, m.Exponent, maxExponent)
	}
	feed := resolveFeed(m.FeedID)
	u := canonical.OracleUpdate{
		Source:     SourceName,
		ContractID: e.ContractID,
		Ledger:     e.Ledger,
		TxHash:     e.TxHash,
		OpIndex:    (uint32(e.OperationIndex)*eventFanoutStride+uint32(e.EventIndex))*opIndexFanoutStride + uint32(i),
		Timestamp:  canonical.SafeUnixSeconds(m.UnixTimestamp, closedAt),
		Asset:      feed.Base,
		Quote:      feed.Quote,
		Price:      canonical.FromUInt128Parts(0, m.Value),
		Decimals:   uint8(m.Exponent),
	}
	if err := u.Validate(); err != nil {
		return canonical.OracleUpdate{}, fmt.Errorf("%w: feed %d: %w", ErrMalformedPayload, m.FeedID, err)
	}
	return u, nil
}

func checkFanoutBounds(e *events.Event, n int) error {
	if n > opIndexFanoutStride {
		return fmt.Errorf("%w: %d members exceed fanout stride %d", ErrMalformedPayload, n, opIndexFanoutStride)
	}
	if e.EventIndex < 0 || e.EventIndex >= eventFanoutStride {
		return fmt.Errorf("%w: got %d", ErrEventIndexOverflow, e.EventIndex)
	}
	if e.OperationIndex < 0 || e.OperationIndex >= opIndexFanoutMax {
		return fmt.Errorf("%w: got %d", ErrOperationIndexOverflow, e.OperationIndex)
	}
	return nil
}

// decodeBody reads the prices field by name, so a later version that adds fields still decodes.
func decodeBody(value string) ([]member, error) {
	sv, err := scval.Parse(value)
	if err != nil {
		return nil, err
	}
	m, err := scval.AsMap(sv)
	if err != nil {
		return nil, err
	}
	pv, err := scval.MustMapField(m, "prices")
	if err != nil {
		return nil, err
	}
	vec, err := scval.AsVec(pv)
	if err != nil {
		return nil, fmt.Errorf("prices: %w", err)
	}
	out := make([]member, 0, len(vec))
	for i, el := range vec {
		mb, err := decodeMember(el)
		if err != nil {
			return nil, fmt.Errorf("prices[%d]: %w", i, err)
		}
		out = append(out, mb)
	}
	return out, nil
}

func decodeMember(sv scval.ScVal) (member, error) {
	t, err := scval.AsVec(sv)
	if err != nil {
		return member{}, err
	}
	if len(t) != memberArity {
		return member{}, fmt.Errorf("want %d fields, got %d", memberArity, len(t))
	}
	var m member
	if m.FeedID, err = scval.AsU32(t[0]); err != nil {
		return member{}, fmt.Errorf("feed id: %w", err)
	}
	if m.Value, err = scval.AsU64(t[1]); err != nil {
		return member{}, fmt.Errorf("value: %w", err)
	}
	if m.Exponent, err = scval.AsU32(t[2]); err != nil {
		return member{}, fmt.Errorf("exponent: %w", err)
	}
	if m.UnixTimestamp, err = scval.AsU64(t[3]); err != nil {
		return member{}, fmt.Errorf("unix timestamp: %w", err)
	}
	if m.SampleAdmitted, err = scval.AsBool(t[4]); err != nil {
		return member{}, fmt.Errorf("sample admitted: %w", err)
	}
	return m, nil
}
