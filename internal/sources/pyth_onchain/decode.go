package pyth_onchain

import (
	"errors"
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
	if len(e.OpArgs) == 0 {
		return nil, ErrMissingOpArgs
	}
	defs, err := pushDefinitions(e.OpArgs)
	if err != nil {
		return nil, fmt.Errorf("%w: op args: %w", ErrMalformedPayload, err)
	}
	ema, err := assignVariants(members, defs)
	if err != nil {
		return nil, err
	}
	out := make([]canonical.OracleUpdate, 0, len(members))
	for i, m := range members {
		u, err := toUpdate(e, closedAt, i, m, ema[i])
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

func toUpdate(e *events.Event, closedAt time.Time, i int, m member, ema bool) (canonical.OracleUpdate, error) {
	if m.Value == 0 {
		return canonical.OracleUpdate{}, fmt.Errorf("%w: feed %d value 0", ErrNonPositivePrice, m.FeedID)
	}
	if m.Exponent > maxExponent {
		return canonical.OracleUpdate{}, fmt.Errorf("%w: feed %d exponent %d > %d", ErrExponentRange, m.FeedID, m.Exponent, maxExponent)
	}
	var feed feedEntry
	if ema {
		feed = resolveEMA(m.FeedID)
	} else {
		feed = resolveFeed(m.FeedID)
	}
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

// definition is one feed-keyed PriceDefinition the push named: PythLazer(id) or PythLazerEma(id).
type definition struct {
	id  uint32
	ema bool
}

// pushDefinitions reads the definitions argument of push_pyth_lazer(pusher, definitions, message) and
// push_pyth_lazer_and_refresh (same three, plus refresh). Variants without a feed id are skipped.
func pushDefinitions(opArgs []string) ([]definition, error) {
	if len(opArgs) < 3 {
		return nil, fmt.Errorf("want >= 3 args, got %d", len(opArgs))
	}
	if err := checkPushSignature(opArgs); err != nil {
		return nil, err
	}
	sv, err := scval.Parse(opArgs[1])
	if err != nil {
		return nil, err
	}
	vec, err := scval.AsVec(sv)
	if err != nil {
		return nil, fmt.Errorf("definitions: %w", err)
	}
	var out []definition
	for i, el := range vec {
		d, ok, err := decodeDefinition(el)
		if err != nil {
			return nil, fmt.Errorf("definitions[%d]: %w", i, err)
		}
		if ok {
			out = append(out, d)
		}
	}
	return out, nil
}

// checkPushSignature binds the args to a push call (the function name is not plumbed): an Address
// pusher and a Bytes message around the definitions.
func checkPushSignature(opArgs []string) error {
	pusher, err := scval.Parse(opArgs[0])
	if err != nil {
		return err
	}
	if _, err := scval.AsAddressStrkey(pusher); err != nil {
		return fmt.Errorf("pusher: %w", err)
	}
	msg, err := scval.Parse(opArgs[2])
	if err != nil {
		return err
	}
	if _, err := scval.AsBytes(msg); err != nil {
		return fmt.Errorf("message: %w", err)
	}
	return nil
}

func decodeDefinition(sv scval.ScVal) (definition, bool, error) {
	parts, err := scval.AsVec(sv)
	if err != nil {
		return definition{}, false, fmt.Errorf("not an enum case: %w", err)
	}
	if len(parts) == 0 {
		return definition{}, false, errors.New("empty enum case")
	}
	name, err := scval.AsSymbol(parts[0])
	if err != nil {
		return definition{}, false, err
	}
	if name != "PythLazer" && name != "PythLazerEma" {
		return definition{}, false, nil
	}
	if len(parts) != 2 {
		return definition{}, false, fmt.Errorf("%s: want 1 field, got %d", name, len(parts)-1)
	}
	id, err := scval.AsU32(parts[1])
	if err != nil {
		return definition{}, false, fmt.Errorf("%s: %w", name, err)
	}
	return definition{id: id, ema: name == "PythLazerEma"}, true, nil
}

// assignVariants says, per member, whether it is the EMA entry. Members are the stored subset of the
// definitions in order (push_skipped names the rest), so an id named under one variant only is
// unambiguous; an id named under both is matched by position, which holds only when nothing was skipped.
func assignVariants(members []member, defs []definition) ([]bool, error) {
	spot, ema := map[uint32]bool{}, map[uint32]bool{}
	for _, d := range defs {
		if d.ema {
			ema[d.id] = true
		} else {
			spot[d.id] = true
		}
	}
	positional := len(members) == len(defs)
	out := make([]bool, len(members))
	seen := map[definition]bool{}
	for i, m := range members {
		switch {
		case spot[m.FeedID] && ema[m.FeedID]:
			if !positional || defs[i].id != m.FeedID {
				return nil, fmt.Errorf("%w: feed %d", ErrAmbiguousVariant, m.FeedID)
			}
			out[i] = defs[i].ema
		case ema[m.FeedID]:
			out[i] = true
		case !spot[m.FeedID]:
			return nil, fmt.Errorf("%w: feed %d", ErrUndeclaredMember, m.FeedID)
		}
		k := definition{id: m.FeedID, ema: out[i]}
		if seen[k] {
			return nil, fmt.Errorf("%w: feed %d", ErrDuplicateMember, m.FeedID)
		}
		seen[k] = true
	}
	return out, nil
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
