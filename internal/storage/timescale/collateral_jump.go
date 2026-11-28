package timescale

import (
	"context"
	"fmt"
	"math/big"
	"time"
)

// PairWindowSums is one pair's prices_1m volume over a window, both stored directions combined into the requested orientation:
// BaseLeg and QuoteLeg are raw token units, so QuoteLeg/BaseLeg is the window's raw VWAP. Zero legs mean no priced trade.
type PairWindowSums struct {
	BaseLeg, QuoteLeg, USDVolume *big.Rat
	Trades                       int64
}

// pairWindowSumsQuery splits [$3, $5) at $4 into a baseline and a window in one sargable scan per stored direction; legs follow
// TimedVWAPsForPair1m's combine (Σquote = vwap·volume_priced) and stay NUMERIC until Go parses them.
const pairWindowSumsQuery = `
        WITH both_directions AS (
            (SELECT bucket, vwap * COALESCE(volume_priced, 0) AS quote_leg, COALESCE(volume_priced, 0) AS base_leg,
                    COALESCE(volume_usd, 0) AS usd, COALESCE(trade_count, 0) AS trades
               FROM prices_1m
              WHERE base_asset = ANY($1) AND quote_asset = ANY($2) AND vwap IS NOT NULL
                AND bucket >= $3::timestamptz AND bucket < $5::timestamptz)
            UNION ALL
            (SELECT bucket, COALESCE(volume_priced, 0), vwap * COALESCE(volume_priced, 0),
                    COALESCE(volume_usd, 0), COALESCE(trade_count, 0)
               FROM prices_1m
              WHERE base_asset = ANY($2) AND quote_asset = ANY($1) AND vwap IS NOT NULL
                AND bucket >= $3::timestamptz AND bucket < $5::timestamptz)
        )
        SELECT COALESCE(SUM(base_leg)  FILTER (WHERE bucket >= $4::timestamptz), 0)::text,
               COALESCE(SUM(quote_leg) FILTER (WHERE bucket >= $4::timestamptz), 0)::text,
               COALESCE(SUM(usd)       FILTER (WHERE bucket >= $4::timestamptz), 0)::text,
               COALESCE(SUM(trades)    FILTER (WHERE bucket >= $4::timestamptz), 0),
               COALESCE(SUM(base_leg)  FILTER (WHERE bucket <  $4::timestamptz), 0)::text,
               COALESCE(SUM(quote_leg) FILTER (WHERE bucket <  $4::timestamptz), 0)::text,
               COALESCE(SUM(usd)       FILTER (WHERE bucket <  $4::timestamptz), 0)::text,
               COALESCE(SUM(trades)    FILTER (WHERE bucket <  $4::timestamptz), 0)
          FROM both_directions`

// PairWindowSums reads the pair (any of baseKeys against any of quoteKeys, so alias forms combine) over the window
// [windowStart, windowEnd) and the baseline [baselineStart, windowStart) from closed prices_1m buckets.
func (s *Store) PairWindowSums(ctx context.Context, baseKeys, quoteKeys []string, baselineStart, windowStart, windowEnd time.Time) (window, baseline PairWindowSums, err error) {
	if !baselineStart.Before(windowStart) || !windowStart.Before(windowEnd) {
		return PairWindowSums{}, PairWindowSums{}, fmt.Errorf("timescale: PairWindowSums: want %v < %v < %v", baselineStart, windowStart, windowEnd)
	}
	var w, b [3]string
	err = s.db.QueryRowContext(ctx, pairWindowSumsQuery, baseKeys, quoteKeys, baselineStart.UTC(), windowStart.UTC(), windowEnd.UTC()).
		Scan(&w[0], &w[1], &w[2], &window.Trades, &b[0], &b[1], &b[2], &baseline.Trades)
	if err != nil {
		return PairWindowSums{}, PairWindowSums{}, fmt.Errorf("timescale: PairWindowSums: %w", err)
	}
	if err := window.parse(w); err != nil {
		return PairWindowSums{}, PairWindowSums{}, err
	}
	if err := baseline.parse(b); err != nil {
		return PairWindowSums{}, PairWindowSums{}, err
	}
	return window, baseline, nil
}

func (p *PairWindowSums) parse(v [3]string) error {
	dst := [3]**big.Rat{&p.BaseLeg, &p.QuoteLeg, &p.USDVolume}
	for i, s := range v {
		r, ok := new(big.Rat).SetString(s)
		if !ok {
			return fmt.Errorf("timescale: PairWindowSums: %q is not a decimal", s)
		}
		*dst[i] = r
	}
	return nil
}
