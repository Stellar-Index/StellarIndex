package v1

import (
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend/oracleagg"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// lendingReasonReadFailed classifies every reason a lending body names for leaving something out of a total or summary:
// true is a failed or partial read on our side, which degrades the response; false is something a complete read cannot
// value (no price, an archived or unsupported entry, the chain moving past the basis), which makes the total a lower bound
// and nothing more.
var lendingReasonReadFailed = map[string]bool{
	// Pools and their reserves.
	exclusionPoolListFailed:        true,
	exclusionPoolReadFailed:        true,
	poolReasonFailedRecently:       true,
	poolReasonTimedOut:             true,
	poolReasonReadFailed:           true,
	backstopReasonUnknown:          false,
	exclusionNotCaptured:           false,
	clickhouse.ReserveArchived:     false, // only an archived entry whose last value did not decode; a decodable one is served
	clickhouse.ReserveDecodeFailed: true,  // the lake holds the entry; our decoder could not read it
	exclusionNoUSDValue:            false,
	exclusionPriceWithheld:         false,
	exclusionPriceReadFailed:       true,
	exclusionPriceStale:            false, // flags.stale carries it
	// Backstops: a read error is a failure; a missing or undecodable entry in a complete read is not.
	exclusionBackstopNoReader:   true,
	exclusionBackstopReadFailed: true,
	exclusionBackstopNoBalance:  false,
	backstopReasonNoState:       false,
	backstopReasonV1:            false,
	// Protocol tokens.
	exclusionTokenNotVerified: false,
	exclusionTokenReadFailed:  true,
	// Positions (top accounts, health).
	earningsUSDUnpriced:          false,
	earningsReasonRateUnread:     true,
	topAccountsReasonTruncated:   true,
	topAccountsReasonUnreadable:  true,
	topAccountsReasonList:        true,
	topAccountsReasonOvercounted: true,
	// Health.
	healthReasonStateNewer:              false,
	healthReasonConfigUnread:            true,
	healthReasonPriceMissing:            false,
	healthReasonPriceTooOld:             false,
	healthReasonBaseMismatch:            false,
	healthReasonInputInvalid:            false,
	healthReasonOracleUnknown:           false,
	healthReasonFormula:                 false,
	healthReasonAccrualPending:          false,
	healthReasonAccrualUnbounded:        false,
	healthReasonAuctionsUnread:          true,
	healthReasonUnreconciled:            true,
	healthReasonInstanceUnread:          true,
	healthReasonBackstopUnread:          true,
	healthReasonCollateralValueZero:     false,
	string(healthVerdictSourceExcluded): false,
	// The pool oracle's verdicts, used verbatim as health reasons.
	string(oracleagg.VerdictAssetMissing):          false,
	string(oracleagg.VerdictAssetBlocked):          false,
	string(oracleagg.VerdictContractPanics):        false,
	string(oracleagg.VerdictFeedAssetUnknown):      false,
	string(oracleagg.VerdictPriceStale):            false,
	string(oracleagg.VerdictPriceAbsent):           false,
	string(oracleagg.VerdictDeviation):             false,
	string(oracleagg.VerdictDeviationUnverifiable): false,
	string(oracleagg.VerdictUnsupported):           false,
	string(oracleagg.VerdictReadFailed):            true,
	string(oracleagg.VerdictFeedIncomplete):        true,
	string(oracleagg.VerdictStateNewer):            false,
	string(oracleagg.VerdictStateArchived):         false,
	string(oracleagg.VerdictFeedConflict):          true,
}

// lendingReasonDegrades reports whether an exclusion for reason degrades its response; an unclassified reason does.
func lendingReasonDegrades(reason string) bool {
	failed, known := lendingReasonReadFailed[reason]
	return failed || !known
}
