package v1

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// benchPoolsReader serves a production-sized listing (~33k pools, volume order) in one AllPools answer.
type benchPoolsReader struct {
	fakeMarketsReader
	rows []Pool
}

func newBenchPoolsReader(n int) *benchPoolsReader {
	r := &benchPoolsReader{rows: make([]Pool, n)}
	for i := range n {
		vol := fmt.Sprintf("%d", n-i)
		base := fmt.Sprintf("T%05d-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN", i%5000)
		quote := "native"
		if i%3 == 1 {
			quote = snapUSDC
		}
		r.rows[i] = Pool{Source: "sdex", Base: base, Quote: quote, Volume24hUSD: &vol}
	}
	return r
}

func (r *benchPoolsReader) AllPools(context.Context, timescale.PoolsFilter, string, int, timescale.MarketsOrder) ([]Pool, string, error) {
	return r.rows, "", nil
}

// BenchmarkPoolsSnapshotAssetPage is one warm /v1/pools?asset= first page at limit 100: a busy asset (XLM, in two thirds of the
// pools) and a thin one (a few pools spread through the listing, the worst case for a scan).
func BenchmarkPoolsSnapshotAssetPage(b *testing.B) {
	c := NewCachedMarketsReader(newBenchPoolsReader(33_000), time.Hour)
	ctx := context.Background()
	sources := DexSourceNames()
	for _, asset := range []string{"native", "T04999-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"} {
		filter := timescale.PoolsFilter{Sources: sources, Asset: asset}
		if _, _, err := c.AllPools(ctx, filter, "", 100, timescale.MarketsOrderVolume24hDesc); err != nil {
			b.Fatal(err)
		}
		b.Run(asset[:min(len(asset), 6)], func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := c.AllPools(ctx, filter, "", 100, timescale.MarketsOrderVolume24hDesc); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
