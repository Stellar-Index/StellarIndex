package v1_test

import (
	"testing"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// hostilePoolName is a deployer-set name carrying a bidi override (U+202E, byte-escaped), a control byte, a newline and invalid
// UTF-8 around markup.
const hostilePoolName = " \xe2\x80\xaeYield\x07Blox\n<script>\xff "

const wantPoolName = "YieldBlox<script>"

// The list row and the reserves view's pool_config both serve the instance's name, sanitised the same way.
func TestLendingPools_ServeSanitisedOnChainName(t *testing.T) {
	pool := mkCStrkey(t, 8)
	explorer := &stubExplorerReader{poolInstance: &clickhouse.PoolInstance{
		Config: blend.PoolConfig{Oracle: mkCStrkey(t, 9), Status: 1},
		Name:   hostilePoolName,
	}}
	srv := v1.New(v1.Options{Explorer: explorer, Lending: &stubLendingReader{pools: []timescale.BlendPoolSummary{{Pool: pool}}}})
	base := httpTestServer(t, srv).URL

	warm := pollPoolsList(t, base, noPending)
	if len(warm.rows) != 1 || warm.rows[0].Name != wantPoolName {
		t.Fatalf("rows = %+v, want one row named %q", warm.rows, wantPoolName)
	}
	got := getReserves(t, srv, pool)
	if got.PoolConfig == nil || strOrNil(got.PoolConfig.Name) != wantPoolName {
		t.Fatalf("pool_config = %+v, want name %q", got.PoolConfig, wantPoolName)
	}
}

// A pool whose instance has no name omits it on both routes rather than serving an empty label.
func TestLendingPools_OmitAbsentOnChainName(t *testing.T) {
	pool := mkCStrkey(t, 8)
	explorer := &stubExplorerReader{poolInstance: &clickhouse.PoolInstance{Config: blend.PoolConfig{Status: 1}, Name: "\xe2\x80\xae\x00"}}
	srv := v1.New(v1.Options{Explorer: explorer, Lending: &stubLendingReader{pools: []timescale.BlendPoolSummary{{Pool: pool}}}})

	warm := pollPoolsList(t, httpTestServer(t, srv).URL, noPending)
	if len(warm.rows) != 1 || warm.rows[0].Name != "" {
		t.Fatalf("rows = %+v, want no name", warm.rows)
	}
	if got := getReserves(t, srv, pool); got.PoolConfig == nil || got.PoolConfig.Name != nil {
		t.Fatalf("pool_config = %+v, want name omitted", got.PoolConfig)
	}
}
