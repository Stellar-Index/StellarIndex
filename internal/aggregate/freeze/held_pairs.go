package freeze

import (
	"sync"

	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// HeldPairs is the set of pairs the lifecycle owner holds frozen in memory, shared with [Recovery] so a marker that
// expired under a stalled tick does not close the row of a freeze that is still held. The nil set holds nothing.
type HeldPairs struct {
	mu   sync.RWMutex
	keys map[string]struct{}
}

// Replace sets the held pairs to exactly pairs.
func (h *HeldPairs) Replace(pairs []canonical.Pair) {
	if h == nil {
		return
	}
	keys := make(map[string]struct{}, len(pairs))
	for _, p := range pairs {
		keys[cachekeys.Freeze(p.Base, p.Quote).String()] = struct{}{}
	}
	h.mu.Lock()
	h.keys = keys
	h.mu.Unlock()
}

// Holds reports whether (asset, quote) is held frozen.
func (h *HeldPairs) Holds(asset, quote canonical.Asset) bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.keys[cachekeys.Freeze(asset, quote).String()]
	return ok
}
