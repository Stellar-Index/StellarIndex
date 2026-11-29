package pyth_onchain

import (
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/consumer"
)

// UpdateEvent is one stored feed price from a price_pushed event.
type UpdateEvent struct {
	Update canonical.OracleUpdate
}

func (UpdateEvent) EventKind() string { return "pyth_onchain.update" }

func (UpdateEvent) Source() string { return SourceName }

var _ consumer.Event = UpdateEvent{}
