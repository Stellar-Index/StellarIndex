package pyth_onchain

import (
	"errors"

	"github.com/Stellar-Index/StellarIndex/internal/scval"
)

// SourceName is the oracle_updates source label: Pyth prices as one on-chain consumer stored them,
// not Pyth's own feed.
const SourceName = "pyth-onchain"

// DefaultResolutionSeconds is the consumer's observed push cadence (~775 pushes a day); it has no
// declared heartbeat.
const DefaultResolutionSeconds = 120

// MainnetConsumerContract is the one consumer store decoded: created at ledger 65527036 with WASM
// 54eabcc1…3a44. Its operator is not identified.
const MainnetConsumerContract = "CASCOPETQOWD345ZXVCIM5MCH5KOX4COKTZQIRGMISR5DHCV5SW5SLMQ"

// MainnetContracts is the curated ADR-0035 gate set.
var MainnetContracts = []string{MainnetConsumerContract}

// GenesisLedger is the contract's creation ledger; its first event (entry_configured) is 65527042 and
// its first price_pushed 65527662.
const GenesisLedger uint32 = 65_527_036

// EventPricePushed is the only event that carries prices: {prices: Vec<(feed id, value, exponent,
// unix timestamp, sample admitted)>}, per the WASM's contractspecv0 doc string.
const EventPricePushed = "price_pushed"

var topicPricePushed = scval.MustEncodeSymbol(EventPricePushed)

// unpersistedTopics are the contract's other contractspecv0 events. They are recognised so the
// completeness census does not count them as unhandled, counted, and not stored.
var unpersistedTopics = func() map[string]string {
	m := map[string]string{}
	for _, sym := range []string{
		"entry_configured", "alias_bound", "alias_removed", "definition_removed", "push_skipped",
		"freeze_set", "role_set", "twap_configured", "twap_reset", "twap_sampled",
	} {
		m[scval.MustEncodeSymbol(sym)] = sym
	}
	return m
}()

var (
	ErrNotPricePushed = errors.New("pyth_onchain: not a price_pushed event")

	ErrMalformedPayload = errors.New("pyth_onchain: malformed price_pushed payload")

	ErrNonPositivePrice = errors.New("pyth_onchain: non-positive price")

	ErrExponentRange = errors.New("pyth_onchain: exponent out of range")

	// ErrMissingOpArgs: a member's feed id does not say whether it is the spot or the EMA entry; only
	// the push call's definitions do, so without them the event is not decoded.
	ErrMissingOpArgs = errors.New("pyth_onchain: price_pushed without the push call's definitions")

	ErrUndeclaredMember = errors.New("pyth_onchain: member feed id not among the push call's definitions")

	ErrAmbiguousVariant = errors.New("pyth_onchain: feed id pushed as both spot and EMA with members skipped")

	ErrDuplicateMember = errors.New("pyth_onchain: same feed and variant stored twice in one push")

	ErrEventIndexOverflow = errors.New("pyth_onchain: EventIndex exceeds OpIndex fanout stride")

	ErrOperationIndexOverflow = errors.New("pyth_onchain: OperationIndex exceeds OpIndex fanout bound")
)
