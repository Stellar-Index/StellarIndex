package clickhouse

import (
	"context"
	"errors"
)

// ObserveDerivedIndexWatermarks reads the watermark of every derived index the explorer's fast paths gate on and exports
// each through the completeness gauge, 0 when no row exists. Without it an index appears only once a request reads it, so after
// a restart an unbuilt index has no series and the missing-watermark alert cannot see it. A read that fails leaves its
// series as it was and the failures are joined.
func (r *ExplorerReader) ObserveDerivedIndexWatermarks(ctx context.Context) error {
	var errs []error
	for _, name := range []string{
		sponsorshipWatermarkName, entryIndexWatermarkName, signerIndexWatermarkName, claimableIndexWatermarkName, InvocationsWatermarkName,
		lendingStateWatermarkName,
	} {
		if _, err := entryWatermarkOn(ctx, r.conn, name); err != nil {
			errs = append(errs, err)
		}
	}
	for _, table := range []string{ContractInstanceChangesTable, ContractActiveLedgersTable} {
		if _, err := r.genesisWatermark(ctx, table); err != nil && !isSchemaAbsent(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
