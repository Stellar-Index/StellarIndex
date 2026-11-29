package timescale

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ProtocolContract is the read-side projection of one protocol_contracts row, a factory-descended child contract for a gated decoder.
type ProtocolContract struct {
	Source      string
	ContractID  string
	FactoryID   string
	FirstLedger uint32 // 0 when the seed source didn't carry it
}

// UpsertProtocolContract records (or refreshes) a factory-descended child contract for a gated source.
func (s *Store) UpsertProtocolContract(ctx context.Context, source, contractID, factoryID string, firstLedger uint32) error {
	if source == "" || contractID == "" {
		return errors.New("timescale: UpsertProtocolContract: empty source or contract_id")
	}
	if factoryID == "" {
		return fmt.Errorf("timescale: UpsertProtocolContract %s/%s: empty factory_id", source, contractID)
	}
	var ledgerArg any
	if firstLedger != 0 {
		ledgerArg = int64(firstLedger)
	}
	const q = `
		INSERT INTO protocol_contracts (source, contract_id, factory_id, first_ledger, observed_at)
		VALUES ($1, $2, $3, $4, now())
		ON CONFLICT (source, contract_id) DO UPDATE SET
		    factory_id   = EXCLUDED.factory_id,
		    first_ledger = COALESCE(protocol_contracts.first_ledger, EXCLUDED.first_ledger),
		    observed_at  = EXCLUDED.observed_at
	`
	if _, err := s.db.ExecContext(ctx, q, source, contractID, factoryID, ledgerArg); err != nil {
		return fmt.Errorf("timescale: UpsertProtocolContract %s/%s: %w", source, contractID, err)
	}
	return nil
}

// ProtocolContractIndex returns a contract_id to source map over every registered protocol contract, backing the explorer's
// contract-attribution overlay.
func (s *Store) ProtocolContractIndex(ctx context.Context) (map[string]string, error) {
	const q = `SELECT contract_id, source FROM protocol_contracts`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("timescale: ProtocolContractIndex: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]string, 256)
	for rows.Next() {
		var contractID, source string
		if err := rows.Scan(&contractID, &source); err != nil {
			return nil, fmt.Errorf("timescale: ProtocolContractIndex scan: %w", err)
		}
		out[contractID] = source
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: ProtocolContractIndex rows: %w", err)
	}
	return out, nil
}

// ListProtocolContracts returns every registered child contract for source as full rows, ordered by first_ledger then contract_id (NULL
// first_ledger maps to 0 and sorts last), backing GET /v1/protocols/{name}.
func (s *Store) ListProtocolContracts(ctx context.Context, source string) ([]ProtocolContract, error) {
	if source == "" {
		return nil, errors.New("timescale: ListProtocolContracts: empty source")
	}
	const q = `
		SELECT contract_id, factory_id, COALESCE(first_ledger, 0)
		  FROM protocol_contracts
		 WHERE source = $1
		 ORDER BY first_ledger ASC NULLS LAST, contract_id ASC
	`
	rows, err := s.db.QueryContext(ctx, q, source)
	if err != nil {
		return nil, fmt.Errorf("timescale: ListProtocolContracts %s: %w", source, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]ProtocolContract, 0, 64)
	for rows.Next() {
		pc := ProtocolContract{Source: source}
		var firstLedger int64
		if err := rows.Scan(&pc.ContractID, &pc.FactoryID, &firstLedger); err != nil {
			return nil, fmt.Errorf("timescale: ListProtocolContracts %s scan: %w", source, err)
		}
		pc.FirstLedger = uint32(firstLedger) //nolint:gosec // ledger sequences fit uint32
		out = append(out, pc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: ListProtocolContracts %s rows: %w", source, err)
	}
	return out, nil
}

// projectionContractColumn maps a source to the (table, column) of its PROJECTED per-instance contract id, the fallback roster for
// protocols not in protocol_contracts. ok=false for sdex, soroswap and blend. Hard-coded, never from the request. aquarius_liquidity is
// pool-keyed, not pair-keyed.
func projectionContractColumn(source string) (table, column string, ok bool) {
	switch source {
	case "defindex":
		return "defindex_flows", "contract_id", true
	case "cctp":
		return "cctp_events", "contract_id", true
	case "rozo":
		return "rozo_events", "contract_id", true
	case "phoenix":
		return "phoenix_liquidity", "pool", true
	case "comet":
		return "comet_liquidity", "contract_id", true
	case "aquarius":
		// aquarius_liquidity carries the pool's token identities (topics),
		// so a roster built from it always has a PoolTokens pair to render;
		// every Aquarius pool emits a deposit at creation, so it is complete.
		return "aquarius_liquidity", "contract_id", true
	}
	return "", "", false
}

// ListSourceContractsFromProjection returns the DISTINCT contract ids a source's projected table holds, the roster fallback for
// protocols absent from protocol_contracts; nil for sources without a per-contract table, and capped.
func (s *Store) ListSourceContractsFromProjection(ctx context.Context, source string) ([]string, error) {
	// Oracle sources (band/chainlink-stellar/pyth-onchain/reflector-*/redstone) share ONE projected table, oracle_updates, so the generic
	// unfiltered DISTINCT below would return EVERY oracle's contracts for each source. Their pinned contracts emit into
	// oracle_updates.contract_id, so scope by the source column.
	switch source {
	case "band", "chainlink-stellar", "pyth-onchain", "reflector-cex", "reflector-dex", "reflector-fx", "redstone":
		return s.listContractsFilteredBySource(ctx, "oracle_updates", "contract_id", source)
	}
	table, column, ok := projectionContractColumn(source)
	if !ok {
		return nil, nil
	}
	// #nosec G201 -- table+column come from the hard-coded switch above, never
	// the request; source is only used as a known-key lookup.
	// cap-ok: CountSourceContracts counts this roster; the API serves that count and flags analytics over the capped subset.
	q := fmt.Sprintf(`SELECT DISTINCT %s FROM %s WHERE %s IS NOT NULL ORDER BY %s LIMIT 5000`, column, table, column, column)
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("timescale: ListSourceContractsFromProjection %s: %w", source, err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]string, 0, 128)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("timescale: ListSourceContractsFromProjection %s scan: %w", source, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: ListSourceContractsFromProjection %s rows: %w", source, err)
	}
	return out, nil
}

// sourceContractCountQuery returns the COUNT giving a source's TRUE contract total without enumerating; ok=false when the roster IS the
// count. sorocredit deploys one child per position, past the LIMIT 5000; each is announced once via NewCollateralContract in
// credit_positions, so DISTINCT is the child set. A projection-rostered source counts the same DISTINCT its capped roster enumerates,
// but only while protocol_contracts holds none of its rows (the roster is then the uncapped registry): NULL means "no count".
// Hard-coded.
func sourceContractCountQuery(source string) (query string, args []any, ok bool) {
	if source == "sorocredit" {
		return `SELECT count(DISTINCT collateral_contract) FROM credit_positions`, nil, true
	}
	var table, column, scope string
	switch source {
	case "band", "chainlink-stellar", "pyth-onchain", "reflector-cex", "reflector-dex", "reflector-fx", "redstone":
		table, column, scope = "oracle_updates", "contract_id", "source = $1 AND "
	default:
		var ok bool
		if table, column, ok = projectionContractColumn(source); !ok {
			return "", nil, false
		}
	}
	// #nosec G201 -- table, column and scope are hard-coded above; source binds as $1.
	q := fmt.Sprintf(`SELECT CASE WHEN EXISTS (SELECT 1 FROM protocol_contracts WHERE source = $1) THEN NULL
		ELSE (SELECT count(DISTINCT %s) FROM %s WHERE %s%s IS NOT NULL) END`, column, table, scope, column)
	return q, []any{source}, true
}

// CountSourceContracts returns a source's exact contract total WITHOUT enumerating it, for protocols whose contracts exceed the roster
// LIMIT 5000; ok=false when the source has no count path (no query issued) or its roster is the registry.
func (s *Store) CountSourceContracts(ctx context.Context, source string) (int64, bool, error) {
	q, args, ok := sourceContractCountQuery(source)
	if !ok {
		return 0, false, nil
	}
	var n sql.NullInt64
	if err := s.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, false, fmt.Errorf("timescale: CountSourceContracts %s: %w", source, err)
	}
	return n.Int64, n.Valid, nil
}

// listContractsFilteredBySource is the source-SCOPED roster for tables shared by several sources (oracle_updates); `table`/`column` are
// caller constants, `source` binds as a parameter. DISTINCT, capped like the unscoped path.
func (s *Store) listContractsFilteredBySource(ctx context.Context, table, column, source string) ([]string, error) {
	// #nosec G201 -- table+column are hard-coded caller constants, never the
	// request; source is a bind parameter.
	// cap-ok: CountSourceContracts counts this roster; the API serves that count and flags analytics over the capped subset.
	q := fmt.Sprintf(`SELECT DISTINCT %s FROM %s WHERE source = $1 AND %s IS NOT NULL ORDER BY %s LIMIT 5000`, column, table, column, column)
	rows, err := s.db.QueryContext(ctx, q, source)
	if err != nil {
		return nil, fmt.Errorf("timescale: listContractsFilteredBySource %s: %w", source, err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]string, 0, 8)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("timescale: listContractsFilteredBySource %s scan: %w", source, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: listContractsFilteredBySource %s rows: %w", source, err)
	}
	return out, nil
}

// staleProtocolContractsWhere selects source's rows of one provenance whose contract is not in the keep list.
const staleProtocolContractsWhere = `source = $1 AND factory_id = $2 AND NOT (contract_id = ANY($3))`

// StaleProtocolContracts returns source's contracts recorded with provenance factoryID that are not in keep: for the
// in-code curated provenance, the contracts a release has stopped trusting.
func (s *Store) StaleProtocolContracts(ctx context.Context, source, factoryID string, keep []string) ([]string, error) {
	return s.staleProtocolContracts(ctx, `SELECT contract_id FROM protocol_contracts WHERE `+staleProtocolContractsWhere, source, factoryID, keep)
}

// DeleteStaleProtocolContracts deletes the rows [StaleProtocolContracts] selects and returns their contracts. Rows of
// any other provenance (factory children, operator admissions) are never touched.
func (s *Store) DeleteStaleProtocolContracts(ctx context.Context, source, factoryID string, keep []string) ([]string, error) {
	return s.staleProtocolContracts(ctx, `DELETE FROM protocol_contracts WHERE `+staleProtocolContractsWhere+` RETURNING contract_id`, source, factoryID, keep)
}

func (s *Store) staleProtocolContracts(ctx context.Context, q, source, factoryID string, keep []string) ([]string, error) {
	if source == "" || factoryID == "" {
		return nil, errors.New("timescale: stale protocol contracts: empty source or factory_id")
	}
	if keep == nil {
		keep = []string{} // a NULL array would match no row; an empty one means every row of this provenance is stale
	}
	rows, err := s.db.QueryContext(ctx, q, source, factoryID, keep)
	if err != nil {
		return nil, fmt.Errorf("timescale: stale protocol contracts %s: %w", source, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("timescale: stale protocol contracts %s scan: %w", source, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: stale protocol contracts %s rows: %w", source, err)
	}
	return out, nil
}

// LoadProtocolContracts returns every registered child contract C-strkey for source as a flat slice to warm a gated decoder's
// contractid.Registry at startup; empty (not an error) when the source has no rows.
func (s *Store) LoadProtocolContracts(ctx context.Context, source string) ([]string, error) {
	if source == "" {
		return nil, errors.New("timescale: LoadProtocolContracts: empty source")
	}
	const q = `
		SELECT contract_id
		  FROM protocol_contracts
		 WHERE source = $1
	`
	rows, err := s.db.QueryContext(ctx, q, source)
	if err != nil {
		return nil, fmt.Errorf("timescale: LoadProtocolContracts %s: %w", source, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]string, 0, 64)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("timescale: LoadProtocolContracts %s scan: %w", source, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: LoadProtocolContracts %s rows: %w", source, err)
	}
	return out, nil
}
