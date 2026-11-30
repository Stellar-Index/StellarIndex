package timescale

import (
	"context"
	"fmt"
	"math"
	"time"
)

// OracleStream is one oracle price stream: a (source, contract, asset, quote) series in oracle_updates.
type OracleStream struct {
	Source string
	// ContractID is "" for an off-chain source.
	ContractID string
	// Asset and Quote are full canonical ids, `raw:<symbol>` for an unmapped symbol.
	Asset, Quote string
	FirstLedger  uint32
	FirstTS      time.Time
	LastTS       time.Time
	Mapped       bool
}

// OracleStreamRegistryState is what the registry holds now.
type OracleStreamRegistryState struct {
	Rows int
	// LastSeen is the latest last_seen_ts of any row; zero when Rows is 0.
	LastSeen time.Time
	// UnackedUnmapped counts unacknowledged unmapped rows per source, with every source in the registry present (0 or more).
	UnackedUnmapped map[string]int
}

// OracleStreamsObserved groups oracle_updates rows with ts in [from, to) into streams. Mapped is left false for the caller.
func (s *Store) OracleStreamsObserved(ctx context.Context, from, to time.Time) ([]OracleStream, error) {
	const q = `
		SELECT source, COALESCE(contract_id, ''), asset, quote, min(ledger), min(ts), max(ts)
		  FROM oracle_updates
		 WHERE ts >= $1 AND ts < $2
		 GROUP BY 1, 2, 3, 4
		 ORDER BY 1, 2, 3, 4
	`
	rows, err := s.db.QueryContext(ctx, q, from.UTC(), to.UTC())
	if err != nil {
		return nil, fmt.Errorf("timescale: OracleStreamsObserved [%s, %s): %w", from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339), err)
	}
	defer func() { _ = rows.Close() }()
	var out []OracleStream
	for rows.Next() {
		var st OracleStream
		var ledger int64
		if err := rows.Scan(&st.Source, &st.ContractID, &st.Asset, &st.Quote, &ledger, &st.FirstTS, &st.LastTS); err != nil {
			return nil, fmt.Errorf("timescale: OracleStreamsObserved: scan: %w", err)
		}
		if ledger < 0 || ledger > math.MaxUint32 {
			return nil, fmt.Errorf("timescale: OracleStreamsObserved: ledger %d out of range for %s %s/%s", ledger, st.Source, st.Asset, st.Quote)
		}
		st.FirstLedger = uint32(ledger)
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: OracleStreamsObserved: %w", err)
	}
	return out, nil
}

// RegisterOracleStreams inserts the streams the registry does not hold and returns exactly those; streams it already holds only
// advance last_seen_ts. acknowledgedAt, when non-nil, stamps every inserted row (the first-run seed).
func (s *Store) RegisterOracleStreams(ctx context.Context, streams []OracleStream, acknowledgedAt *time.Time) ([]OracleStream, error) {
	if len(streams) == 0 {
		return nil, nil
	}
	n := len(streams)
	src, cid, asset, quote := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	ledger, first, last, mapped := make([]int64, n), make([]time.Time, n), make([]time.Time, n), make([]bool, n)
	for i, st := range streams {
		src[i], cid[i], asset[i], quote[i] = st.Source, st.ContractID, st.Asset, st.Quote
		ledger[i], first[i], last[i], mapped[i] = int64(st.FirstLedger), st.FirstTS.UTC(), st.LastTS.UTC(), st.Mapped
	}
	var ack any
	if acknowledgedAt != nil {
		ack = acknowledgedAt.UTC()
	}
	// The UPDATE runs on the statement's snapshot, so it never sees the rows this INSERT adds: new rows keep their own
	// last_seen_ts and only pre-existing rows advance.
	const q = `
		WITH seen AS (
		    SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::bigint[],
		                         $6::timestamptz[], $7::timestamptz[], $8::boolean[])
		           AS s(source, contract_id, asset, quote, first_ledger, first_ts, last_ts, mapped)
		), ins AS (
		    INSERT INTO oracle_stream_registry
		        (source, contract_id, asset, quote, first_seen_ledger, first_seen_ts, last_seen_ts, mapped, acknowledged_at)
		    SELECT source, contract_id, asset, quote, first_ledger, first_ts, last_ts, mapped, $9::timestamptz FROM seen
		    ON CONFLICT (source, contract_id, asset, quote) DO NOTHING
		    RETURNING source, contract_id, asset, quote, first_seen_ledger, first_seen_ts, last_seen_ts, mapped
		), upd AS (
		    UPDATE oracle_stream_registry r SET last_seen_ts = s.last_ts
		      FROM seen s
		     WHERE r.source = s.source AND r.contract_id = s.contract_id
		       AND r.asset = s.asset AND r.quote = s.quote
		       AND r.last_seen_ts < s.last_ts
		)
		SELECT * FROM ins ORDER BY 1, 2, 3, 4
	`
	rows, err := s.db.QueryContext(ctx, q, src, cid, asset, quote, ledger, first, last, mapped, ack)
	if err != nil {
		return nil, fmt.Errorf("timescale: RegisterOracleStreams (%d streams): %w", n, err)
	}
	defer func() { _ = rows.Close() }()
	var out []OracleStream
	for rows.Next() {
		var st OracleStream
		var l int64
		if err := rows.Scan(&st.Source, &st.ContractID, &st.Asset, &st.Quote, &l, &st.FirstTS, &st.LastTS, &st.Mapped); err != nil {
			return nil, fmt.Errorf("timescale: RegisterOracleStreams: scan: %w", err)
		}
		st.FirstLedger = uint32(l) //nolint:gosec // first_seen_ledger came from this call's uint32 input, CHECK >= 0
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: RegisterOracleStreams: %w", err)
	}
	return out, nil
}

// OracleStreamRegistryState reads the registry's row count, latest last_seen_ts and unacknowledged unmapped rows per source.
func (s *Store) OracleStreamRegistryState(ctx context.Context) (OracleStreamRegistryState, error) {
	const q = `
		SELECT source, count(*), max(last_seen_ts),
		       count(*) FILTER (WHERE NOT mapped AND acknowledged_at IS NULL)
		  FROM oracle_stream_registry
		 GROUP BY source
	`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return OracleStreamRegistryState{}, fmt.Errorf("timescale: OracleStreamRegistryState: %w", err)
	}
	defer func() { _ = rows.Close() }()
	st := OracleStreamRegistryState{UnackedUnmapped: map[string]int{}}
	for rows.Next() {
		var source string
		var n, unacked int
		var last time.Time
		if err := rows.Scan(&source, &n, &last, &unacked); err != nil {
			return OracleStreamRegistryState{}, fmt.Errorf("timescale: OracleStreamRegistryState: scan: %w", err)
		}
		st.Rows += n
		if last.After(st.LastSeen) {
			st.LastSeen = last
		}
		st.UnackedUnmapped[source] = unacked
	}
	if err := rows.Err(); err != nil {
		return OracleStreamRegistryState{}, fmt.Errorf("timescale: OracleStreamRegistryState: %w", err)
	}
	return st, nil
}

// OracleStreamKey identifies one registry row; ContractID is "" for an off-chain source.
type OracleStreamKey struct {
	Source, ContractID, Asset, Quote string
}

// ForgetOracleStreams deletes the registry rows for keys and returns how many it deleted.
func (s *Store) ForgetOracleStreams(ctx context.Context, keys []OracleStreamKey) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	src, cid, asset, quote := make([]string, len(keys)), make([]string, len(keys)), make([]string, len(keys)), make([]string, len(keys))
	for i, k := range keys {
		src[i], cid[i], asset[i], quote[i] = k.Source, k.ContractID, k.Asset, k.Quote
	}
	const q = `
		DELETE FROM oracle_stream_registry r
		 USING unnest($1::text[], $2::text[], $3::text[], $4::text[]) AS k(source, contract_id, asset, quote)
		 WHERE r.source = k.source AND r.contract_id = k.contract_id AND r.asset = k.asset AND r.quote = k.quote
	`
	res, err := s.db.ExecContext(ctx, q, src, cid, asset, quote)
	if err != nil {
		return 0, fmt.Errorf("timescale: ForgetOracleStreams (%d keys): %w", len(keys), err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("timescale: ForgetOracleStreams: %w", err)
	}
	return n, nil
}

// OracleStreamFirstSeen returns first_seen_ts for every registry row. A stream with no row is absent, never defaulted.
func (s *Store) OracleStreamFirstSeen(ctx context.Context) (map[OracleStreamKey]time.Time, error) {
	const q = `SELECT source, contract_id, asset, quote, first_seen_ts FROM oracle_stream_registry`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("timescale: OracleStreamFirstSeen: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[OracleStreamKey]time.Time{}
	for rows.Next() {
		var k OracleStreamKey
		var ts time.Time
		if err := rows.Scan(&k.Source, &k.ContractID, &k.Asset, &k.Quote, &ts); err != nil {
			return nil, fmt.Errorf("timescale: OracleStreamFirstSeen: scan: %w", err)
		}
		out[k] = ts.UTC()
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: OracleStreamFirstSeen: %w", err)
	}
	return out, nil
}
