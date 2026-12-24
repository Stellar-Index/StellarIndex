package clickhouse

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/stellar/go-stellar-sdk/ingest"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/Stellar-Index/StellarIndex/internal/sdexclaim"
)

// ExtractLedger structurally decodes one LedgerCloseMeta into decoder-independent Tier-1 rows (shape and raw XDR, not protocol meaning); a per-tx read error is skipped and counted, not fatal.
func ExtractLedger(lcm xdr.LedgerCloseMeta, passphrase string) (LedgerExtract, error) {
	seq := lcm.LedgerSequence()
	closeTime := lcm.ClosedAt().UTC()
	hdr := lcm.LedgerHeaderHistoryEntry().Header

	ext := LedgerExtract{
		Ledger: LedgerRow{
			LedgerSeq:       seq,
			CloseTime:       closeTime,
			LedgerHash:      hashHex(lcm.LedgerHash()),
			PrevHash:        hashHex(lcm.PreviousLedgerHash()),
			ProtocolVersion: lcm.ProtocolVersion(),
			BucketListHash:  hashHex(lcm.BucketListHash()),
			TotalCoins:      int64(hdr.TotalCoins),
			FeePool:         int64(hdr.FeePool),
			BaseFee:         uint32(hdr.BaseFee),
			BaseReserve:     uint32(hdr.BaseReserve),
		},
	}

	reader, err := ingest.NewLedgerTransactionReaderFromLedgerCloseMeta(passphrase, lcm)
	if err != nil {
		return LedgerExtract{}, fmt.Errorf("clickhouse: extract reader ledger %d: %w", seq, err)
	}
	defer func() { _ = reader.Close() }()

	// Read all txs up front: the entry-change walk is ledger-wide and two-phase (fee
	// changes, then apply-phase), mirroring stellar-core's commit order.
	txs := make([]ingest.LedgerTransaction, 0, 64)
	for {
		tx, rerr := reader.Read()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			// Skip like CensusLedger but count it; the ledger still writes, keeping the lake contiguous.
			ext.TxReadErrors++
			continue
		}
		txs = append(txs, tx)
	}
	for i := range txs {
		extractTx(&ext, txs[i], seq, closeTime)
	}
	// An unreadable tx still exists on-chain: count it so tx_count exceeds the
	// transactions rows and the gate fails.
	ext.Ledger.TxCount += uint32(ext.TxReadErrors)
	// An unreadable eviction list is counted, not fatal, but each dropped eviction
	// leaves a lapsed entry reading as live.
	evicted, err := lcm.EvictedLedgerKeys()
	if err != nil {
		ext.EvictedKeysUnreadable++
		evicted = nil
	}

	extractLedgerEntryChanges(&ext, lcm, txs, evicted, lcm.UpgradesProcessing(), seq, closeTime)

	return ext, nil
}

// extractTx appends one tx's rows (tx, ops, results, events, invocations). Entry changes are
// walked ledger-wide by extractLedgerEntryChanges, not here.
func extractTx(ext *LedgerExtract, tx ingest.LedgerTransaction, seq uint32, closeTime time.Time) {
	txIndex := tx.Index - 1 // Index is 1-based; store 0-based
	txHash := hex.EncodeToString(tx.Result.TransactionHash[:])
	txSource, _ := tx.Account()
	feeCharged, _ := tx.FeeCharged()

	sm := extractSorobanMetering(tx)
	if sm.FeeMetaUnsupported {
		ext.SorobanFeeMetaUnsupported++
	}
	fb := extractFeeBump(tx)
	ext.Txs = append(ext.Txs, TransactionRow{
		LedgerSeq:      seq,
		CloseTime:      closeTime,
		TxHash:         txHash,
		TxIndex:        txIndex,
		SourceAccount:  txSource,
		FeeCharged:     feeCharged,
		MaxFee:         int64(tx.MaxFee()),
		OperationCount: uint16(tx.OperationCount()),
		Successful:     b2u8(tx.Result.Successful()),
		ResultCode:     int32(tx.Result.Result.Result.Code),
		MemoType:       tx.MemoType(),
		Memo:           tx.Memo(),

		SorobanInstructions:   sm.Instructions,
		SorobanDiskReadBytes:  sm.DiskReadBytes,
		SorobanWriteBytes:     sm.WriteBytes,
		SorobanReadEntries:    sm.ReadEntries,
		SorobanWriteEntries:   sm.WriteEntries,
		SorobanResourceFeeBid: sm.ResourceFeeBid,
		SorobanNonrefundFee:   sm.NonRefundableFee,
		SorobanRefundableFee:  sm.RefundableFee,
		SorobanRentFee:        sm.RentFee,

		InnerTxHash:     fb.InnerTxHash,
		FeeAccount:      fb.FeeAccount,
		FeeBumpFee:      fb.Fee,
		InnerResultCode: fb.InnerResultCode,
	})
	ext.Ledger.TxCount++

	extractOps(ext, tx, seq, closeTime, txHash, txSource, txIndex, tx.Result.Successful())
	extractEvents(ext, tx, seq, closeTime, txHash, opArgsByIndex(tx.Envelope.Operations()), tx.Result.Successful())
	extractInvocations(ext, tx, seq, closeTime, txHash, txIndex)
	ext.Ledger.InvocationCount += countFnCalls(tx.UnsafeMeta)
}

// sorobanMetering is the per-tx Soroban resource snapshot; zero for classic txs. DECLARED values come from the envelope, ACTUAL fees from
// the tx meta. There is no actual-instructions field: the CPU count is only in core_metrics diagnostic events, which pubnet meta
// carries but the lake does not store (see internal/xdrjson/operation.go).
type sorobanMetering struct {
	Instructions     uint32
	DiskReadBytes    uint32
	WriteBytes       uint32
	ReadEntries      uint16
	WriteEntries     uint16
	ResourceFeeBid   int64 // declared SorobanTransactionData.ResourceFee
	NonRefundableFee int64 // actual TotalNonRefundableResourceFeeCharged
	RefundableFee    int64 // actual TotalRefundableResourceFeeCharged
	RentFee          int64 // actual RentFeeCharged
	// FeeMetaUnsupported: meta version unknown, so the charged fees are zero for want of
	// a reader, not because none were charged.
	FeeMetaUnsupported bool
}

// extractSorobanMetering pulls the resource bid (envelope) and charged fees (meta). Variant-aware: a fee-bump unwraps to its inner V1 tx
// (a naive .V1.Tx nil-panics) and meta may be V3 or V4. Zero for non-Soroban txs.
func extractSorobanMetering(tx ingest.LedgerTransaction) sorobanMetering {
	sd, ok := sorobanDataFromEnvelope(tx.Envelope)
	if !ok {
		return sorobanMetering{}
	}
	m := sorobanMetering{
		Instructions:   uint32(sd.Resources.Instructions),
		DiskReadBytes:  uint32(sd.Resources.DiskReadBytes),
		WriteBytes:     uint32(sd.Resources.WriteBytes),
		ReadEntries:    clampU16(len(sd.Resources.Footprint.ReadOnly)),
		WriteEntries:   clampU16(len(sd.Resources.Footprint.ReadWrite)),
		ResourceFeeBid: int64(sd.ResourceFee),
	}
	ext, ok, err := sorobanMetaFeeExt(tx.UnsafeMeta)
	if err != nil {
		m.FeeMetaUnsupported = true
	}
	if ok {
		m.NonRefundableFee = int64(ext.TotalNonRefundableResourceFeeCharged)
		m.RefundableFee = int64(ext.TotalRefundableResourceFeeCharged)
		m.RentFee = int64(ext.RentFeeCharged)
	}
	return m
}

// feeBump is a fee-bump envelope's outer layer; zero for any other envelope.
type feeBump struct {
	InnerTxHash     string
	FeeAccount      string
	Fee             int64
	InnerResultCode int32
}

// extractFeeBump reads the outer fee-bump layer. The SDK's Account()/MaxFee() answer for the INNER tx, so payer, bid, inner hash and inner
// failure code exist nowhere else in the row; the last two come from the InnerResultPair.
func extractFeeBump(tx ingest.LedgerTransaction) feeBump {
	if !tx.Envelope.IsFeeBump() || tx.Envelope.FeeBump == nil {
		return feeBump{}
	}
	payerID := tx.Envelope.FeeBumpAccount().ToAccountId()
	payer, _ := payerID.GetAddress()
	fb := feeBump{FeeAccount: payer, Fee: tx.Envelope.FeeBumpFee()}
	if pair, ok := tx.Result.Result.Result.GetInnerResultPair(); ok {
		fb.InnerTxHash = hex.EncodeToString(pair.TransactionHash[:])
		fb.InnerResultCode = int32(pair.Result.Result.Code)
	}
	return fb
}

// sorobanDataFromEnvelope returns the SorobanTransactionData, unwrapping a fee-bump
// to the inner V1 tx; ok=false for V0 or non-Soroban. No SDK helper exists.
func sorobanDataFromEnvelope(env xdr.TransactionEnvelope) (xdr.SorobanTransactionData, bool) {
	switch env.Type {
	case xdr.EnvelopeTypeEnvelopeTypeTx:
		if env.V1 == nil {
			return xdr.SorobanTransactionData{}, false
		}
		return env.V1.Tx.Ext.GetSorobanData()
	case xdr.EnvelopeTypeEnvelopeTypeTxFeeBump:
		if env.FeeBump == nil {
			return xdr.SorobanTransactionData{}, false
		}
		if inner := env.FeeBump.Tx.InnerTx; inner.Type == xdr.EnvelopeTypeEnvelopeTypeTx && inner.V1 != nil {
			return inner.V1.Tx.Ext.GetSorobanData()
		}
	}
	return xdr.SorobanTransactionData{}, false
}

// errSorobanMetaUnsupported reports a TransactionMeta version newer than the
// fee reader knows; its charged-fee ext cannot be located.
var errSorobanMetaUnsupported = errors.New("clickhouse: unsupported TransactionMeta version for soroban fee ext")

// sorobanMetaFeeExt reads the charged-fee ext from the V3 or V4 meta. ok=false when
// there is no Soroban meta; errSorobanMetaUnsupported for a version past V4.
func sorobanMetaFeeExt(meta xdr.TransactionMeta) (xdr.SorobanTransactionMetaExtV1, bool, error) {
	switch meta.V {
	case 0, 1, 2:
		// Pre-Soroban shapes: no Soroban meta to read.
	case 3:
		if sm := meta.MustV3().SorobanMeta; sm != nil {
			ext, ok := sm.Ext.GetV1()
			return ext, ok, nil
		}
	case 4:
		if sm := meta.MustV4().SorobanMeta; sm != nil {
			ext, ok := sm.Ext.GetV1()
			return ext, ok, nil
		}
	default:
		return xdr.SorobanTransactionMetaExtV1{}, false, errSorobanMetaUnsupported
	}
	return xdr.SorobanTransactionMetaExtV1{}, false, nil
}

// clampU16 saturates rather than wraps.
func clampU16(n int) uint16 {
	if n < 0 {
		return 0
	}
	if n > 0xffff {
		return 0xffff
	}
	return uint16(n)
}

// opInvokeArgs is one op's top-level InvokeContract call: callee C-strkey plus
// base64 SCVal args. The callee identity drives the OpArgs provenance gate.
type opInvokeArgs struct {
	ContractID string
	Args       []string
}

// opArgsByIndex returns the top-level InvokeContract call per op index (nil otherwise), matching dispatcher.extractInvokeContractCalls
// (same MarshalBinary + base64.Std) so op_args_xdr equals events.Event.OpArgs. A slot whose contract cannot be strkey-encoded yields nil.
func opArgsByIndex(ops []xdr.Operation) []*opInvokeArgs {
	out := make([]*opInvokeArgs, len(ops))
	for i := range ops {
		if ops[i].Body.Type != xdr.OperationTypeInvokeHostFunction {
			continue
		}
		ihf, ok := ops[i].Body.GetInvokeHostFunctionOp()
		if !ok || ihf.HostFunction.Type != xdr.HostFunctionTypeHostFunctionTypeInvokeContract {
			continue
		}
		ic, ok := ihf.HostFunction.GetInvokeContract()
		if !ok {
			continue
		}
		if ic.ContractAddress.Type != xdr.ScAddressTypeScAddressTypeContract {
			continue // account-typed target is protocol-invalid; skip defensively
		}
		callee := ic.ContractAddress.MustContractId()
		calleeStr, serr := strkey.Encode(strkey.VersionByteContract, callee[:])
		if serr != nil {
			continue
		}
		args := make([]string, 0, len(ic.Args))
		argsOK := true
		for j := range ic.Args {
			raw, merr := ic.Args[j].MarshalBinary()
			if merr != nil {
				argsOK = false
				break
			}
			args = append(args, base64.StdEncoding.EncodeToString(raw))
		}
		if argsOK && len(args) > 0 {
			out[i] = &opInvokeArgs{ContractID: calleeStr, Args: args}
		}
	}
	return out
}

// extractOps appends one tx's operation and operation_result rows and counts.
func extractOps(ext *LedgerExtract, tx ingest.LedgerTransaction, seq uint32, closeTime time.Time, txHash, txSource string, txIndex uint32, successful bool) {
	ops := tx.Envelope.Operations()
	opResults, hasResults := tx.Result.OperationResults()
	for i := range ops {
		op := ops[i]
		opSource := txSource
		if op.SourceAccount != nil {
			opSource = op.SourceAccount.ToAccountId().Address()
		}
		body, berr := xdr.MarshalBase64(op.Body)
		if berr != nil {
			continue
		}
		ext.Ops = append(ext.Ops, OperationRow{
			LedgerSeq:     seq,
			CloseTime:     closeTime,
			TxHash:        txHash,
			TxIndex:       txIndex,
			OpIndex:       uint32(i),
			OpType:        op.Body.Type.String(),
			SourceAccount: opSource,
			BodyXDR:       body,
		})
		ext.Ledger.OpCount++

		// Index the op's non-source participants (payment dest, trustor, merge target, ...)
		// so account history covers received activity; shared with ch-participant-backfill
		// via operationParticipantRows so live and re-derive cannot drift. A decode failure
		// soft-skips; the raw op still wrote above.
		if prs, perr := operationParticipantRows(body, opSource, seq, closeTime, txHash, txIndex, uint32(i)); perr == nil {
			for j := range prs {
				prs[j].OpType = op.Body.Type.String()
				prs[j].Visible = successful || prs[j].Account == txSource
			}
			ext.Participants = append(ext.Participants, prs...)
		}
		if hasResults && i < len(opResults) {
			appendOpResult(ext, seq, txHash, uint32(i), opResults[i]) // capture all op results (incl. failed) for the lake
			if successful {
				// Counts only SUCCESSFUL txs, as the census does (rolled-back ops show success codes).
				ext.Ledger.ClassicTradeEffectCount += uint32(claimAtomCount(op, opResults[i]))
			}
		}
	}
}

func appendOpResult(ext *LedgerExtract, seq uint32, txHash string, opIndex uint32, res xdr.OperationResult) {
	rxdr, xerr := xdr.MarshalBase64(res)
	if xerr != nil {
		return
	}
	ext.Results = append(ext.Results, OperationResultRow{
		LedgerSeq:  seq,
		TxHash:     txHash,
		OpIndex:    opIndex,
		ResultCode: int32(res.Code),
		ResultXDR:  rxdr,
	})
}

// extractEvents appends one tx's eligible contract-event rows. An event of op i carries opArgs[i].Args ONLY when its own contract is
// opArgs[i].ContractID (the dispatcher's provenance gate): wrapper-reached events get empty op_args_xdr, so args-requiring decoders
// (Redstone) refuse instead of reading attacker-chosen args. A failed tx contributes nothing, as in dispatcher.ProcessLedger and
// CensusLedger, so ledgers.soroban_event_count == COUNT(contract_events) == census (ch-gate) and supply_flows never credits unapplied
// mint/burn amounts.
func extractEvents(ext *LedgerExtract, tx ingest.LedgerTransaction, seq uint32, closeTime time.Time, txHash string, opArgs []*opInvokeArgs, successful bool) {
	if !successful {
		return
	}
	txEvents, terr := tx.GetTransactionEvents()
	if terr != nil {
		// An unsupported future TransactionMeta version fails for every tx: count it so lost
		// events are visible. Tx-level CAP-67 fee/diagnostic events are not captured (as in
		// the dispatcher and census).
		ext.TxEventReadErrors++
		return
	}
	for opIdx, opEvents := range txEvents.OperationEvents {
		var call *opInvokeArgs
		if opIdx < len(opArgs) {
			call = opArgs[opIdx]
		}
		for evIdx := range opEvents {
			row, ok := eventRow(opEvents[evIdx], seq, closeTime, txHash, opIdx, evIdx, call)
			if !ok {
				continue
			}
			ext.Events = append(ext.Events, row)
			ext.Ledger.SorobanEventCount++
			if IsSupplyFlowSym(row.Topic0Sym) {
				recordSupplyFlow(ext, row, seq, closeTime, txHash)
			}
		}
	}
}

func sampleSupplySkip(ext *LedgerExtract, s SupplySkipSample) {
	if !SupplySkipAlerts(s.Reason) || len(ext.SupplyFlowSkipSamples) >= supplySkipSampleCap {
		return
	}
	for _, have := range ext.SupplyFlowSkipSamples {
		if have.ContractID == s.ContractID && have.Reason == s.Reason {
			return
		}
	}
	ext.SupplyFlowSkipSamples = append(ext.SupplyFlowSkipSamples, s)
}

// recordSupplyFlow decodes a mint/burn/clawback event (ADR-0034) so per-token supply is a pure SQL sum; a skipped body adds no flow and is tallied by reason.
func recordSupplyFlow(ext *LedgerExtract, row ContractEventRow, seq uint32, closeTime time.Time, txHash string) {
	amt, skip := ClassifySupplyEventXDR(row.ContractID, row.TopicsXDR, row.DataXDR)
	if skip != "" {
		if ext.SupplyFlowSkips == nil {
			ext.SupplyFlowSkips = map[string]int{}
		}
		ext.SupplyFlowSkips[skip]++
		sampleSupplySkip(ext, SupplySkipSample{ContractID: row.ContractID, Reason: skip, TxHash: txHash})
		return
	}
	ext.SupplyFlows = append(ext.SupplyFlows, SupplyFlowRow{
		ContractID: row.ContractID,
		LedgerSeq:  seq,
		CloseTime:  closeTime,
		TxHash:     txHash,
		OpIndex:    row.OpIndex,
		EventIndex: row.EventIndex,
		Kind:       row.Topic0Sym,
		Amount:     amt,
	})
}

// eventRow maps one contract event to a row under the same eligibility gate as
// dispatcher.captureEligible (Contract type, ContractId set, body V0, >=1 topic).
func eventRow(ce xdr.ContractEvent, seq uint32, closeTime time.Time, txHash string, opIdx, evIdx int, call *opInvokeArgs) (ContractEventRow, bool) {
	if ce.Type != xdr.ContractEventTypeContract || ce.ContractId == nil || ce.Body.V != 0 {
		return ContractEventRow{}, false
	}
	v0, ok := ce.Body.GetV0()
	if !ok || len(v0.Topics) == 0 {
		return ContractEventRow{}, false
	}
	cid, err := strkey.Encode(strkey.VersionByteContract, ce.ContractId[:])
	if err != nil {
		return ContractEventRow{}, false
	}
	topics := make([]string, 0, len(v0.Topics))
	for i := range v0.Topics {
		raw, merr := v0.Topics[i].MarshalBinary()
		if merr != nil {
			return ContractEventRow{}, false
		}
		topics = append(topics, base64.StdEncoding.EncodeToString(raw))
	}
	dataRaw, derr := v0.Data.MarshalBinary()
	if derr != nil {
		return ContractEventRow{}, false
	}
	// topic_0_sym is a SYMBOL-ONLY column: it stays empty for an ScvString topic[0]
	// (phoenix emits Strings), unlike the PG landing zone's tryDecodeSymbolOrString.
	// Filters on a topic[0] name must accept both encodings (use topic0Predicate in
	// event_reader.go). Widening it means re-extracting the lake.
	var topic0Sym string
	if sym, sok := v0.Topics[0].GetSym(); sok {
		topic0Sym = string(sym)
	}
	// OpArgs provenance gate (see extractEvents): args only on events the callee emitted.
	var opArgs []string
	if call != nil && call.ContractID == cid {
		opArgs = call.Args
	}
	return ContractEventRow{
		LedgerSeq:  seq,
		CloseTime:  closeTime,
		TxHash:     txHash,
		OpIndex:    uint32(opIdx),
		EventIndex: uint32(evIdx),
		ContractID: cid,
		EventType:  "contract",
		TopicCount: uint8(len(topics)),
		Topic0Sym:  topic0Sym,
		TopicsXDR:  topics,
		DataXDR:    base64.StdEncoding.EncodeToString(dataRaw),
		OpArgsXDR:  opArgs, // callee-only InvokeContract args (Redstone feed_ids, etc.)
		// Constant 1 is fact: the only caller, extractEvents, returns early for failed txs.
		InSuccessfulCall: 1,
	}, true
}

// claimAtomCount mirrors dispatcher.claimAtomCount (same op types, success gating) so classic_trade_effect_count equals the SDEX decoder's
// output. The per-atom rule is [sdexclaim.IsRealTrade] on both sides (TestClaimAtomCount_LockStepWithDecoder).
func claimAtomCount(op xdr.Operation, result xdr.OperationResult) int { //nolint:gocognit // switch over 5 trade op types, with a dual result-arm fallback for passive offers; linear and clearer unsplit.
	if result.Code != xdr.OperationResultCodeOpInner {
		return 0
	}
	tr, ok := result.GetTr()
	if !ok {
		return 0
	}
	switch op.Body.Type {
	case xdr.OperationTypeManageSellOffer:
		r, ok := tr.GetManageSellOfferResult()
		if !ok || r.Code != xdr.ManageSellOfferResultCodeManageSellOfferSuccess {
			return 0
		}
		return sdexclaim.RealTradeCount(r.MustSuccess().OffersClaimed)
	case xdr.OperationTypeManageBuyOffer:
		r, ok := tr.GetManageBuyOfferResult()
		if !ok || r.Code != xdr.ManageBuyOfferResultCodeManageBuyOfferSuccess {
			return 0
		}
		return sdexclaim.RealTradeCount(r.MustSuccess().OffersClaimed)
	case xdr.OperationTypeCreatePassiveSellOffer:
		// Core emits passive-offer results under the ManageSellOffer arm, so the passive getter
		// returns ok=false on real data: try the passive arm, then fall back to manage-sell.
		if r, ok := tr.GetCreatePassiveSellOfferResult(); ok {
			if r.Code != xdr.ManageSellOfferResultCodeManageSellOfferSuccess {
				return 0
			}
			return sdexclaim.RealTradeCount(r.MustSuccess().OffersClaimed)
		}
		if r, ok := tr.GetManageSellOfferResult(); ok {
			if r.Code != xdr.ManageSellOfferResultCodeManageSellOfferSuccess {
				return 0
			}
			return sdexclaim.RealTradeCount(r.MustSuccess().OffersClaimed)
		}
		return 0
	case xdr.OperationTypePathPaymentStrictReceive:
		r, ok := tr.GetPathPaymentStrictReceiveResult()
		if !ok || r.Code != xdr.PathPaymentStrictReceiveResultCodePathPaymentStrictReceiveSuccess {
			return 0
		}
		return sdexclaim.RealTradeCount(r.MustSuccess().Offers)
	case xdr.OperationTypePathPaymentStrictSend:
		r, ok := tr.GetPathPaymentStrictSendResult()
		if !ok || r.Code != xdr.PathPaymentStrictSendResultCodePathPaymentStrictSendSuccess {
			return 0
		}
		return sdexclaim.RealTradeCount(r.MustSuccess().Offers)
	}
	return 0
}

// realTradeCount and claimAtomAmounts live in internal/sdexclaim.

func hashHex(h xdr.Hash) string { return hex.EncodeToString(h[:]) }

func b2u8(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}
