// Copyright 2026 Stellar Index contributors
// SPDX-License-Identifier: Apache-2.0

// Package chops holds the stellarindex-ops ClickHouse-lake subcommands (named chops, not clickhouse, so the import does not
// shadow internal/storage/clickhouse): the lake backfill, gate, reproject and rebuild tools, the projected-source catch-up, and
// the completeness, reconciliation, contiguity, hash-chain and network-state verifiers, plus their shared re-derivation
// helpers. cmd/stellarindex-ops main.go's dispatch table calls Run below.
package chops

import (
	"fmt"
)

// Run is the package's entry point (see discovery.Run for the calling convention): args[0] is the subcommand verb, args[1:] its flags; dispatch is split by role (lake-mutating verbs vs verifiers that touch no row) to keep each switch under the gocyclo ceiling.
func Run(args []string) error {
	if fn, ok := lakeMutatorVerb(args[0]); ok {
		return fn(args[1:])
	}
	if fn, ok := historyDeriveVerb(args[0]); ok {
		return fn(args[1:])
	}
	if fn, ok := verifierVerb(args[0]); ok {
		return fn(args[1:])
	}
	// Re-materialises served aggregates; rewrites no lake, trade or event row.
	if args[0] == tradesCAGGRefreshVerb {
		return tradesCAGGRefresh(args[1:])
	}
	// Reads trades and writes only the trade_pair_days lookup.
	if args[0] == "trade-pair-days-build" {
		return tradePairDaysBuild(args[1:])
	}
	return fmt.Errorf("internal/ops/chops: unknown subcommand %q", args[0])
}

// lakeMutatorVerb resolves the WRITING half: lake backfill/gate/reproject/rebuild, projected-source and classic-movement backfills, and
// usd-volume-restamp (the served-tier write for verify-usd-volume's exact-tier violations).
func lakeMutatorVerb(verb string) (func([]string) error, bool) {
	switch verb {
	case "ch-backfill":
		return chBackfill, true
	case "ch-gate":
		return chGate, true
	case "ch-reproject":
		return chReproject, true
	case "ch-rebuild":
		return chRebuild, true
	case "ch-supply":
		return chSupply, true
	case "ch-txindex-backfill":
		return chTxIndexBackfill, true
	case "ch-contract-ledgers-backfill":
		return chContractLedgersBackfill, true
	case "ch-instance-backfill":
		return chInstanceBackfill, true
	case "ch-census-rollup":
		return chCensusRollup, true
	case "ch-optype-rollup":
		return chOpTypeRollup, true
	case "ch-holders-rollup":
		return chHoldersRollup, true
	case "ch-creators-rollup":
		return chCreatorsRollup, true
	case "ch-sponsors-rollup":
		return chSponsorsRollup, true
	case "ch-cohort-rollup":
		return chCohortRollup, true
	case "ch-participant-backfill":
		return chParticipantBackfill, true
	case "ch-recognition":
		return chRecognition, true
	case "projected-rebuild":
		return projectedRebuild, true
	case "usd-volume-restamp":
		return usdVolumeRestamp, true
	case "tag-tx-index":
		return tagTxIndex, true
	default:
		return nil, false
	}
}

// historyDeriveVerb resolves the lake → per-account/per-asset history derives and their completeness proof,
// split from lakeMutatorVerb to keep each switch under the gocyclo ceiling.
func historyDeriveVerb(verb string) (func([]string) error, bool) {
	switch verb {
	case "ch-cap67-movements":
		return chCap67Movements, true
	case "ch-entry-history":
		return chEntryHistory, true
	case "ch-entry-index":
		return chEntryIndex, true
	case "ch-index-proof":
		return chIndexProof, true
	case "classic-movements-backfill":
		return classicMovementsBackfill, true
	default:
		return nil, false
	}
}

// verifierVerb resolves the verification half; none touch trade/event data. compute-completeness writes its verdict (completeness_snapshots
// + the projection floors it earns), bookkeeping about the data, never the data.
func verifierVerb(verb string) (func([]string) error, bool) {
	switch verb {
	case "verify-recognition":
		return verifyRecognition, true
	case "verify-reconciliation":
		return verifyReconciliation, true
	case "compute-completeness":
		return computeCompleteness, true
	case "verify-served-values":
		return verifyServedValues, true
	case "verify-usd-volume":
		return verifyUSDVolume, true
	case "reconcile-balances":
		return reconcileBalances, true
	case "verify-contiguity":
		return verifyContiguity, true
	case "verify-hashchain":
		return verifyHashChain, true
	case "verify-lake":
		return verifyLake, true
	case "verify-network-state":
		return verifyNetworkState, true
	case "wasm-drift":
		return wasmDrift, true
	case caggHistoryVerb:
		return caggHistory, true
	default:
		return nil, false
	}
}
