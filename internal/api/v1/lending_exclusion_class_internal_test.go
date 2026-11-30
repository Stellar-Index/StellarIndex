package v1

import (
	"testing"

	"github.com/Stellar-Index/StellarIndex/internal/sources/blend/oracleagg"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// TestLendingReasonClassification pins every declared lending exclusion reason to its class: a failed or partial read
// degrades the response, a value a complete read cannot price leaves only a lower bound. An unclassified reason degrades.
func TestLendingReasonClassification(t *testing.T) {
	readFailures := []string{
		exclusionPoolListFailed, exclusionPoolReadFailed, poolReasonFailedRecently, poolReasonTimedOut, poolReasonReadFailed,
		exclusionPriceReadFailed, exclusionBackstopNoReader, exclusionBackstopReadFailed, exclusionTokenReadFailed,
		earningsReasonRateUnread, topAccountsReasonTruncated, topAccountsReasonUnreadable, topAccountsReasonList,
		topAccountsReasonOvercounted, healthReasonRateUnread, healthReasonConfigUnread, healthReasonAuctionsUnread,
		healthReasonUnreconciled, healthReasonInstanceUnread, healthReasonBackstopUnread,
		string(oracleagg.VerdictReadFailed), string(oracleagg.VerdictFeedIncomplete), string(oracleagg.VerdictFeedConflict),
		clickhouse.ReserveDecodeFailed,
	}
	valuations := []string{
		backstopReasonUnknown, exclusionNotCaptured, clickhouse.ReserveArchived,
		exclusionNoUSDValue, exclusionPriceWithheld, exclusionPriceStale, exclusionBackstopNoBalance, backstopReasonNoState,
		backstopReasonV1, exclusionTokenNotVerified, earningsUSDWithheld, earningsUSDUnpriced,
		healthReasonStateNewer, healthReasonPriceMissing, healthReasonPriceTooOld, healthReasonBaseMismatch,
		healthReasonInputInvalid, healthReasonOracleUnknown, healthReasonFormula, healthReasonAccrualPending,
		healthReasonAccrualUnbounded, healthReasonCollateralValueZero, string(healthVerdictSourceExcluded),
		string(oracleagg.VerdictAssetMissing), string(oracleagg.VerdictAssetBlocked), string(oracleagg.VerdictContractPanics),
		string(oracleagg.VerdictFeedAssetUnknown), string(oracleagg.VerdictPriceStale), string(oracleagg.VerdictPriceAbsent),
		string(oracleagg.VerdictDeviation), string(oracleagg.VerdictDeviationUnverifiable), string(oracleagg.VerdictUnsupported),
		string(oracleagg.VerdictStateNewer), string(oracleagg.VerdictStateArchived),
	}
	seen := map[string]bool{}
	for want, reasons := range map[bool][]string{true: readFailures, false: valuations} {
		for _, r := range reasons {
			seen[r] = true
			if failed, known := lendingReasonReadFailed[r]; !known || failed != want {
				t.Errorf("%q: classified %v (known %v), want read failure %v", r, failed, known, want)
			}
		}
	}
	for r := range lendingReasonReadFailed {
		if !seen[r] {
			t.Errorf("%q is classified but not pinned here", r)
		}
	}
	// A protocols reserve exclusion the decoder could not read degrades; an archived one does not.
	if !(LendingStatsExclusion{Kind: "reserve", Reason: clickhouse.ReserveDecodeFailed}).readFailed() ||
		(LendingStatsExclusion{Kind: "reserve", Reason: clickhouse.ReserveArchived}).readFailed() {
		t.Error("decode_failed must degrade and reserve_archived must not")
	}
	if !lendingReasonDegrades("a_reason_not_yet_classified") {
		t.Error("an unclassified reason must degrade")
	}
}
