package pyth_onchain

import (
	"slices"

	"github.com/Stellar-Index/StellarIndex/internal/consumer"
	"github.com/Stellar-Index/StellarIndex/internal/events"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// Decoder decodes price_pushed from the curated consumer set (ADR-0035: any contract can emit a
// "price_pushed" topic) and recognises the consumer's other events as counted no-ops.
type Decoder struct {
	contracts []string
}

func NewDecoder() *Decoder {
	return &Decoder{contracts: MainnetContracts}
}

func (d *Decoder) Name() string { return SourceName }

func (d *Decoder) Matches(ev events.Event) bool {
	if !slices.Contains(d.contracts, ev.ContractID) {
		return false
	}
	_, other := unpersistedTopic(&ev)
	return classify(&ev) || other
}

// Decode writes nothing for an event outside a successful call: its price was never stored.
func (d *Decoder) Decode(ev events.Event) ([]consumer.Event, error) {
	if !ev.InSuccessfulContractCall {
		return nil, nil
	}
	if sym, ok := unpersistedTopic(&ev); ok {
		obs.SourceUnpersistedEventsTotal.WithLabelValues(SourceName, sym).Inc()
		return nil, nil
	}
	if !classify(&ev) {
		return nil, nil
	}
	closedAt, err := ev.EventClosedAt()
	if err != nil {
		return nil, err
	}
	us, err := decodePricePushed(&ev, closedAt)
	if err != nil {
		return nil, err
	}
	out := make([]consumer.Event, 0, len(us))
	for _, u := range us {
		out = append(out, UpdateEvent{Update: u})
	}
	return out, nil
}
