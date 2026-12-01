package timescale

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// Both /v1/pools orderings must read the same canonical CTE; otherwise `order_by=pair` returns both
// orientations of a market as separate rows with partial volumes, and the disagreement is cached.
func TestBuildPoolsQuery_BothOrderingsSelectFromCanon(t *testing.T) {
	t.Parallel()

	since := time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC)
	for name, order := range map[string]MarketsOrder{
		"volume desc": MarketsOrderVolume24hDesc,
		"pair":        MarketsOrderPair,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q, _ := buildPoolsQuery(since, PoolsFilter{}, "", 100, order)

			// The final SELECT (after the last CTE) must read `canon`. Check the suffix, not the whole string, since
			// `canon` itself legitimately selects FROM pools.
			tail := q[strings.LastIndex(q, "SELECT source, base_asset"):]
			if !strings.Contains(tail, "FROM canon") {
				t.Errorf("%s ordering does not select FROM canon — it returns both "+
					"orientations of each market with un-summed volumes:\n%s", name, tail)
			}
			if strings.Contains(tail, "FROM pools") {
				t.Errorf("%s ordering selects the pre-collapse CTE:\n%s", name, tail)
			}
		})
	}
}

// Grouping the hourly rows on the COALESCEd alias fold spilled a 218 MB sort on r1 (2.6 s per sdex page); both per-venue readers must
// aggregate on the stored columns first. last() with a ROW comparator fails as a parallel partial aggregate, so neither stage may use it.
func TestPerSourcePools_AggregateBeforeFold(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	pools, _ := buildPoolsQuery(since, PoolsFilter{Sources: []string{"sdex"}}, "", 100, MarketsOrderVolume24hDesc)
	venue, _ := buildSourceMarketsQuery(since, "sdex", "", 100, MarketsOrderVolume24hDesc)
	for name, q := range map[string]string{"pools": pools, "source markets": venue} {
		// pools_hourly (the view) and pools_edges (trades, twice) are the raw scans; pools_raw joins them.
		raw := q[strings.Index(q, "pools_hourly AS ("):strings.Index(q, "pools AS (")]
		for _, scan := range []string{"FROM pools_per_source_1h r", "FROM trades r"} {
			if !strings.Contains(raw, scan) {
				t.Errorf("%s: no raw scan %q:\n%s", name, scan, raw)
			}
		}
		if n := strings.Count(raw, "GROUP BY r.source, r.base_asset, r.quote_asset"); n != 2 {
			t.Errorf("%s: %d raw scans aggregate the stored columns, want 2:\n%s", name, n, raw)
		}
		if strings.Contains(raw, "alias_fold") {
			t.Errorf("%s: a raw scan folds aliases before grouping:\n%s", name, raw)
		}
		// pools_edges is two plain ts-range scans of trades (leading partial hour, tail), never one range with an OR.
		if n := strings.Count(raw, "FROM trades r"); n != 2 {
			t.Errorf("%s: %d trades scans, want 2 (lead and tail):\n%s", name, n, raw)
		}
		if strings.Contains(raw, " OR r.ts") {
			t.Errorf("%s: the trades edges are one ts range with an OR:\n%s", name, raw)
		}
		if n := strings.Count(raw, "r.source = "); n != 3 {
			t.Errorf("%s: the source filter reaches %d raw scans, want 3:\n%s", name, n, raw)
		}
		if strings.Contains(q, ", ROW(") {
			t.Errorf("%s: last() with a ROW comparator cannot run as a parallel partial aggregate", name)
		}
	}
}

// /v1/pools filters run on raw pools_per_source_1h rows, which hold both orientations and every alias
// spelling. A scalar `p.base_asset = $5` keeps one of each: the pair page would drop reversed SDEX volume and
// ?asset=native would miss SAC-keyed pools.
func TestBuildPoolsQuery_FiltersBindAliasSets(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	const usdc = "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"

	native, err := canonical.ParseAsset("native")
	if err != nil {
		t.Fatalf("parse native: %v", err)
	}
	xlmForms := canonical.AssetAliasStrings(native)
	if len(xlmForms) < 3 {
		t.Fatalf("expected XLM to expand to >=3 alias forms, got %v", xlmForms)
	}

	_, args := buildPoolsQuery(since, PoolsFilter{Base: "native", Quote: usdc}, "", 100, MarketsOrderVolume24hDesc)
	if len(args) != 10 {
		t.Fatalf("args = %d, want 10 ($1..$7 + the $8/$9 alias fold + the $10 native SAC)", len(args))
	}
	for i, want := range map[int][]string{4: xlmForms, 5: {usdc}, 6: {}} {
		got, ok := args[i].([]string)
		if !ok {
			t.Fatalf("$%d is %T (%v), want a text[] of alias forms — a scalar matches one spelling only", i+1, args[i], args[i])
		}
		if got == nil {
			t.Errorf("$%d is a nil slice: it binds SQL NULL, and cardinality(NULL) never disables the predicate", i+1)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("$%d = %v, want %v", i+1, got, want)
		}
	}

	_, args = buildPoolsQuery(since, PoolsFilter{Asset: "native"}, "", 100, MarketsOrderPair)
	if got, ok := args[6].([]string); !ok || strings.Join(got, ",") != strings.Join(xlmForms, ",") {
		t.Errorf("?asset=native $7 = %#v, want the XLM alias set %v", args[6], xlmForms)
	}
}

func TestBuildPoolsQuery_PairFilterAdmitsBothOrientations(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	for name, order := range map[string]MarketsOrder{
		"volume desc": MarketsOrderVolume24hDesc,
		"pair":        MarketsOrderPair,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q, _ := buildPoolsQuery(since, PoolsFilter{Base: "native", Quote: "fiat:USD"}, "", 100, order)
			// The filter precedes the fold, so it must admit the row
			// stored quote-first for `canon` to sum both directions.
			pools := q[:strings.Index(q, "canon AS")]
			for _, want := range []string{
				"(p.base_asset = ANY($5) AND p.quote_asset = ANY($6))",
				"(p.base_asset = ANY($6) AND p.quote_asset = ANY($5))",
				"p.base_asset = ANY($7) OR p.quote_asset = ANY($7)",
			} {
				if !strings.Contains(pools, want) {
					t.Errorf("pools CTE missing %q:\n%s", want, pools)
				}
			}
			for _, scalar := range []string{"p.base_asset = $5", "p.quote_asset = $6", "p.base_asset = $7"} {
				if strings.Contains(q, scalar) {
					t.Errorf("query still carries the scalar predicate %q", scalar)
				}
			}
		})
	}
}

func TestBuildPoolsQuery_UnsetSourcesBindsEmptyArray(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	for name, order := range map[string]MarketsOrder{
		"volume_24h_desc": MarketsOrderVolume24hDesc,
		"pair":            MarketsOrderPair,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, args := buildPoolsQuery(since, PoolsFilter{}, "", 100, order)
			got, ok := args[3].([]string)
			if !ok {
				t.Fatalf("$4 is %T (%v), want []string", args[3], args[3])
			}
			if got == nil || len(got) != 0 {
				t.Errorf("$4 = %#v, want []string{}: a nil slice binds SQL NULL and PoolsFilter{} returns no rows", got)
			}
		})
	}
}

// PoolsLimitAll binds LIMIT NULL (no limit); a page binds limit+1, the extra row signalling a next page.
func TestBuildPoolsQuery_LimitAllBindsNullLimit(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	if _, args := buildPoolsQuery(since, PoolsFilter{}, "", PoolsLimitAll, MarketsOrderVolume24hDesc); args[2] != nil {
		t.Errorf("$3 = %#v for PoolsLimitAll, want nil (LIMIT NULL)", args[2])
	}
	if _, args := buildPoolsQuery(since, PoolsFilter{}, "", 100, MarketsOrderVolume24hDesc); args[2] != 101 {
		t.Errorf("$3 = %#v for limit 100, want 101", args[2])
	}
}

// The raw prefilter is exact only if every SAC spelling that folds into an asset is in that asset's alias bind.
func TestBuildPoolsQuery_RawPrefilterCoversFoldedSpellings(t *testing.T) {
	t.Parallel()
	forms, canons := sacAliasFoldBind()
	if len(forms) == 0 {
		t.Fatal("no SAC folds registered: the check below would pass vacuously")
	}
	for i, f := range forms {
		if !slices.Contains(assetAliasBind(canons[i]), f) {
			t.Errorf("%s folds to %s but is missing from assetAliasBind(%s): the prefilter would drop its rows", f, canons[i], canons[i])
		}
	}
	q, _ := buildPoolsQuery(time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC), PoolsFilter{Asset: "native"}, "", 100, MarketsOrderPair)
	pre, post := strings.Index(q, "r.base_asset = ANY($7)"), strings.Index(q, ") p")
	if pre < 0 || post < 0 || pre > post {
		t.Errorf("raw prefilter must sit inside the fold subquery (prefilter at %d, subquery end at %d)", pre, post)
	}
}

// A guarded prefilter (`cardinality($n) = 0 OR ...`) cannot drive an index under a cached generic plan, so
// each set filter is spelled bare and an unset one not at all.
func TestPoolsRawPrefilterSQL_SpellsOnlySetFilters(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		filter PoolsFilter
		want   []string
		absent []string
	}{
		{PoolsFilter{}, nil, []string{"$4", "$5", "$6", "$7"}},
		{PoolsFilter{Asset: "native"}, []string{"r.base_asset = ANY($7) OR r.quote_asset = ANY($7)"}, []string{"$4", "$5", "$6"}},
		{
			PoolsFilter{Sources: []string{"sdex"}, Base: "native", Quote: "fiat:USD"},
			[]string{"r.source = ANY($4)", "r.quote_asset = ANY($5)", "r.base_asset = ANY($6)"},
			[]string{"$7"},
		},
	} {
		got := poolsRawPrefilterSQL(tc.filter)
		if strings.Contains(got, "cardinality") {
			t.Errorf("%+v: prefilter carries a cardinality guard:%s", tc.filter, got)
		}
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%+v: prefilter missing %q:%s", tc.filter, w, got)
			}
		}
		for _, a := range tc.absent {
			if strings.Contains(got, a) {
				t.Errorf("%+v: prefilter references unset %s:%s", tc.filter, a, got)
			}
		}
	}
}

// TestListingLastPrice_TrailingDayOnly pins the documented last_price contracts: /v1/markets serves a price traded in the
// trailing 24h, else null (no prices_1d fallback; the per-venue bound keyed on the trade timestamp, not the hourly bucket start),
// while /v1/pools serves the venue's most recent price however old.
func TestListingLastPrice_TrailingDayOnly(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC)
	fold := func(q string) string { return strings.Join(strings.Fields(q), " ") }

	pairs, _ := buildDistinctPairsQuery(since, "", "", "", 100, MarketsOrderPair)
	if strings.Contains(fold(pairs), "d.last_price") {
		t.Error("/v1/markets last_price still falls back to a prices_1d close up to 14 days old")
	}
	const marketsBound = "CASE WHEN last_priced_at >= NOW() - INTERVAL '24 hours' THEN last_price END AS last_price"
	const bucketBound = "FILTER (WHERE r.bucket >= NOW() - INTERVAL '24 hours') AS last_price"
	for _, order := range []MarketsOrder{MarketsOrderPair, MarketsOrderVolume24hDesc} {
		src, _ := buildSourceMarketsQuery(since, "sdex", "", 100, order)
		if !strings.Contains(fold(src), marketsBound) {
			t.Errorf("order %v: /v1/markets?source= last_price is not bounded to a trade in the trailing 24h", order)
		}
		if strings.Contains(fold(src), bucketBound) {
			t.Errorf("order %v: /v1/markets?source= bounds last_price on the hourly bucket start", order)
		}
		pools, _ := buildPoolsQuery(since, PoolsFilter{}, "", 100, order)
		if strings.Contains(fold(pools), marketsBound) || strings.Contains(fold(pools), bucketBound) {
			t.Errorf("order %v: /v1/pools last_price is bounded to 24h; its contract is the venue's most recent price", order)
		}
		if !strings.Contains(fold(pools), "last(r.bucket_last_price, r.bucket_last_ts) FILTER (WHERE r.bucket_last_price IS NOT NULL) AS last_price") {
			t.Errorf("order %v: /v1/pools no longer reads the venue's newest priced close", order)
		}
	}
}
