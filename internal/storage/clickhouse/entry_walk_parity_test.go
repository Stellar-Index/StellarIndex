package clickhouse_test

import (
	"encoding/base64"
	"fmt"
	"slices"
	"testing"

	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/Stellar-Index/StellarIndex/internal/consumer"
	"github.com/Stellar-Index/StellarIndex/internal/dispatcher"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// This guards parity of the live dispatcher walker and the lake walker, which implement one contract
// independently. It is an external package so it can import internal/dispatcher, and drives both via
// ProcessLedger and ExtractLedger.

const parityPassphrase = network.TestNetworkPassphrase

// parityAccount is the single account every fixture change touches, so the
// balance doubles as a readable position marker.
const parityAccount = "GA7QYNF7SOWQ3GLR2BGMZEHXAVIRZA4KVWLTJJFC7MGXUA74P7UJVSGZ"

// parityChange is an Updated AccountEntry change carrying `balance`, which the
// assertions use to identify which change landed where.
func parityChange(balance int64) xdr.LedgerEntryChange {
	return xdr.LedgerEntryChange{
		Type: xdr.LedgerEntryChangeTypeLedgerEntryUpdated,
		Updated: &xdr.LedgerEntry{
			LastModifiedLedgerSeq: 100,
			Data: xdr.LedgerEntryData{
				Type: xdr.LedgerEntryTypeAccount,
				Account: &xdr.AccountEntry{
					AccountId: xdr.MustAddress(parityAccount),
					Balance:   xdr.Int64(balance),
				},
			},
		},
	}
}

// parityTx describes one transaction of the synthetic ledger by the balances
// it writes in each of the three ledger-wide phases.
type parityTx struct {
	seed         byte
	success      bool
	fee          []int64 // phase 1
	before       []int64 // phase 2, ahead of the operation
	apply        []int64 // phase 2 (one operation)
	postApplyFee []int64 // phase 3 (P23 Soroban refund)
}

func toChanges(balances []int64) xdr.LedgerEntryChanges {
	out := make(xdr.LedgerEntryChanges, 0, len(balances))
	for _, b := range balances {
		out = append(out, parityChange(b))
	}
	return out
}

// buildParityLedger assembles a protocol-23 LedgerCloseMetaV2 whose transactions write the given per-phase
// balances; V2 is required because PostTxApplyFeeChanges is only populated from
// TxProcessing[i].PostTxApplyFeeProcessing.
func buildParityLedger(t *testing.T, seq uint32, txs []parityTx) xdr.LedgerCloseMeta {
	t.Helper()

	envs := make([]xdr.TransactionEnvelope, 0, len(txs))
	procs := make([]xdr.TransactionResultMetaV1, 0, len(txs))
	for _, spec := range txs {
		var srcSeed [32]byte
		srcSeed[0] = spec.seed
		for i := 1; i < 32; i++ {
			srcSeed[i] = byte(i)
		}
		muxed, err := xdr.NewMuxedAccount(xdr.CryptoKeyTypeKeyTypeEd25519, xdr.Uint256(srcSeed))
		if err != nil {
			t.Fatalf("NewMuxedAccount: %v", err)
		}
		env := xdr.TransactionEnvelope{
			Type: xdr.EnvelopeTypeEnvelopeTypeTx,
			V1: &xdr.TransactionV1Envelope{
				Tx: xdr.Transaction{
					SourceAccount: muxed,
					Fee:           100,
					SeqNum:        1,
					Cond:          xdr.Preconditions{Type: xdr.PreconditionTypePrecondNone},
					Memo:          xdr.Memo{Type: xdr.MemoTypeMemoNone},
					Operations:    []xdr.Operation{},
				},
			},
		}
		hash, err := network.HashTransactionInEnvelope(env, parityPassphrase)
		if err != nil {
			t.Fatalf("hash envelope: %v", err)
		}
		code := xdr.TransactionResultCodeTxSuccess
		if !spec.success {
			code = xdr.TransactionResultCodeTxFailed
		}
		emptyOpResults := []xdr.OperationResult{}
		envs = append(envs, env)
		procs = append(procs, xdr.TransactionResultMetaV1{
			Result: xdr.TransactionResultPair{
				TransactionHash: xdr.Hash(hash),
				Result: xdr.TransactionResult{
					FeeCharged: 100,
					Result: xdr.TransactionResultResult{
						Code:    code,
						Results: &emptyOpResults,
					},
				},
			},
			FeeProcessing: toChanges(spec.fee),
			TxApplyProcessing: xdr.TransactionMeta{
				V: 3,
				V3: &xdr.TransactionMetaV3{
					TxChangesBefore: toChanges(spec.before),
					Operations:      []xdr.OperationMeta{{Changes: toChanges(spec.apply)}},
				},
			},
			PostTxApplyFeeProcessing: toChanges(spec.postApplyFee),
		})
	}

	return xdr.LedgerCloseMeta{
		V: 2,
		V2: &xdr.LedgerCloseMetaV2{
			LedgerHeader: xdr.LedgerHeaderHistoryEntry{
				Header: xdr.LedgerHeader{
					LedgerSeq: xdr.Uint32(seq),
					ScpValue:  xdr.StellarValue{CloseTime: xdr.TimePoint(1_700_000_000)},
				},
			},
			TxSet: xdr.GeneralizedTransactionSet{
				V: 1,
				V1TxSet: &xdr.TransactionSetV1{
					Phases: []xdr.TransactionPhase{{
						V: 0,
						V0Components: &[]xdr.TxSetComponent{{
							Type:                  xdr.TxSetComponentTypeTxsetCompTxsMaybeDiscountedFee,
							TxsMaybeDiscountedFee: &xdr.TxSetComponentTxsMaybeDiscountedFee{Txs: envs},
						}},
					}},
				},
			},
			TxProcessing: procs,
		},
	}
}

// walkStep is the comparable projection of one walked change. Everything in it
// is derivable independently on BOTH sides, so neither walker's internal
// representation is privileged.
type walkStep struct {
	Seq     uint32
	TxHash  string
	OpIndex int32
	Balance int64
	KeyXDR  string
}

func (w walkStep) String() string {
	return fmt.Sprintf("seq=%d tx=%.8s op=%d balance=%d", w.Seq, w.TxHash, w.OpIndex, w.Balance)
}

// spyDecoder matches every change and records the walk as the live dispatcher
// produces it.
type spyDecoder struct{ steps []walkStep }

func (s *spyDecoder) Name() string { return "parity-spy" }

func (s *spyDecoder) Matches(xdr.LedgerEntryChange) bool { return true }

func (s *spyDecoder) Decode(ctx dispatcher.LedgerEntryChangeContext) ([]consumer.Event, error) {
	entry := ctx.Change.Updated
	if entry == nil || entry.Data.Account == nil {
		return nil, nil
	}
	key, err := entry.LedgerKey()
	if err != nil {
		return nil, err
	}
	raw, err := key.MarshalBinary()
	if err != nil {
		return nil, err
	}
	s.steps = append(s.steps, walkStep{
		Seq:     ctx.IntraLedgerSeq,
		TxHash:  ctx.TxHash,
		OpIndex: int32(ctx.OpIndex),
		Balance: int64(entry.Data.Account.Balance),
		KeyXDR:  base64.StdEncoding.EncodeToString(raw),
	})
	return nil, nil
}

// TestEntryWalkParity_DispatcherAndLakeAgree: one multi-phase ledger through both walkers must yield an
// identical (entry, seq) sequence. The fixture covers a failed tx's fee debit, fee changes ranking before
// apply changes for the same key, and the P23 PostTxApplyFeeChanges phase.
func TestEntryWalkParity_DispatcherAndLakeAgree(t *testing.T) {
	lcm := buildParityLedger(t, 4711, []parityTx{
		{seed: 0x71, success: true, fee: []int64{990}, apply: []int64{500}, postApplyFee: []int64{540}},
		{seed: 0x72, success: false, fee: []int64{980}, postApplyFee: []int64{985}},
	})

	// ── Live path ────────────────────────────────────────────────────────
	spy := &spyDecoder{}
	d := dispatcher.New()
	d.AddEntryDecoder(spy)
	if _, err := d.ProcessLedger(lcm, parityPassphrase); err != nil {
		t.Fatalf("dispatcher.ProcessLedger: %v", err)
	}

	// ── Lake path ────────────────────────────────────────────────────────
	ext, err := clickhouse.ExtractLedger(lcm, parityPassphrase)
	if err != nil {
		t.Fatalf("clickhouse.ExtractLedger: %v", err)
	}
	lake := make([]walkStep, 0, len(ext.Changes))
	for _, row := range ext.Changes {
		lake = append(lake, walkStep{
			Seq:     row.IntraLedgerSeq,
			TxHash:  row.TxHash,
			OpIndex: row.OpIndex,
			Balance: row.Balance,
			KeyXDR:  row.KeyXDR,
		})
	}

	// ── Parity ───────────────────────────────────────────────────────────
	if len(spy.steps) != len(lake) {
		t.Fatalf("walk LENGTH differs: dispatcher %d changes, lake %d\n  dispatcher: %v\n  lake:       %v",
			len(spy.steps), len(lake), spy.steps, lake)
	}
	for i := range spy.steps {
		if spy.steps[i] != lake[i] {
			t.Errorf("walk step %d differs:\n  dispatcher: %s\n  lake:       %s",
				i, spy.steps[i], lake[i])
		}
	}

	// The sequence must also be the CHAIN's order, or the two could agree on
	// something equally wrong. Phase 1 (both fees) → phase 2 (the apply
	// change) → phase 3 (both refunds).
	wantBalances := []int64{990, 980, 500, 540, 985}
	if len(spy.steps) != len(wantBalances) {
		t.Fatalf("expected %d changes across the three phases, got %d: %v",
			len(wantBalances), len(spy.steps), spy.steps)
	}
	for i, want := range wantBalances {
		if spy.steps[i].Balance != want {
			t.Errorf("position %d = balance %d, want %d — the ledger-wide phase order is "+
				"fee(all txs) → apply(all txs) → post-apply fee(all txs); got %v",
				i, spy.steps[i].Balance, want, spy.steps)
		}
		if spy.steps[i].Seq != uint32(i) {
			t.Errorf("position %d carries IntraLedgerSeq %d, want %d (dense, monotonic)",
				i, spy.steps[i].Seq, i)
		}
	}
}

// TestEntryWalkParity_ParallelPhaseAppliesEverySequenceBumpFirst: in a CAP-63 phase tx 2's sequence bump, taken before tx 1's
// payment to the same account, must not rank after it and become the ledger-final balance. A sequential phase stays tx by tx.
func TestEntryWalkParity_ParallelPhaseAppliesEverySequenceBumpFirst(t *testing.T) {
	txs := []parityTx{
		{seed: 0x71, success: true, before: []int64{10}, apply: []int64{11}},
		{seed: 0x72, success: true, before: []int64{20}},
		{seed: 0x73, success: true, before: []int64{30}, apply: []int64{31}},
		{seed: 0x74, success: true, before: []int64{40}, apply: []int64{41}},
	}
	for _, tc := range []struct {
		name     string
		parallel bool
		want     []int64
	}{
		{"sequential", false, []int64{10, 11, 20, 30, 31, 40, 41}},
		{"one sequential tx then a parallel phase", true, []int64{10, 11, 20, 30, 40, 31, 41}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lcm := buildParityLedger(t, 4712, txs)
			set := lcm.V2.TxSet.V1TxSet
			envs := (*set.Phases[0].V0Components)[0].TxsMaybeDiscountedFee.Txs
			if tc.parallel {
				(*set.Phases[0].V0Components)[0].TxsMaybeDiscountedFee.Txs = envs[:1]
				set.Phases = append(set.Phases, xdr.TransactionPhase{V: 1, ParallelTxsComponent: &xdr.ParallelTxsComponent{
					ExecutionStages: []xdr.ParallelTxExecutionStage{{envs[1:3]}, {envs[3:]}},
				}})
			}
			spy := &spyDecoder{}
			d := dispatcher.New()
			d.AddEntryDecoder(spy)
			if _, err := d.ProcessLedger(lcm, parityPassphrase); err != nil {
				t.Fatal(err)
			}
			ext, err := clickhouse.ExtractLedger(lcm, parityPassphrase)
			if err != nil {
				t.Fatal(err)
			}
			var live, lake []int64
			for i, s := range spy.steps {
				live = append(live, s.Balance)
				if s.Seq != uint32(i) {
					t.Errorf("live position %d carries IntraLedgerSeq %d", i, s.Seq)
				}
			}
			for i, row := range ext.Changes {
				lake = append(lake, row.Balance)
				if row.IntraLedgerSeq != uint32(i) {
					t.Errorf("lake position %d carries IntraLedgerSeq %d", i, row.IntraLedgerSeq)
				}
			}
			if !slices.Equal(live, tc.want) || !slices.Equal(lake, tc.want) {
				t.Fatalf("live %v, lake %v, want %v", live, lake, tc.want)
			}
		})
	}
}

// TestEntryWalkParity_PostApplyFeeRefundIsWalked isolates the P23 phase-3 half so a regression
// names itself. A Soroban fee refund is the LAST thing touching the fee-source account in a P23
// ledger, so dropping it publishes the PRE-REFUND balance as the ledger-final state.
func TestEntryWalkParity_PostApplyFeeRefundIsWalked(t *testing.T) {
	lcm := buildParityLedger(t, 4712, []parityTx{
		{seed: 0x81, success: true, fee: []int64{900}, apply: []int64{400}, postApplyFee: []int64{460}},
	})

	spy := &spyDecoder{}
	d := dispatcher.New()
	d.AddEntryDecoder(spy)
	if _, err := d.ProcessLedger(lcm, parityPassphrase); err != nil {
		t.Fatalf("dispatcher.ProcessLedger: %v", err)
	}
	ext, err := clickhouse.ExtractLedger(lcm, parityPassphrase)
	if err != nil {
		t.Fatalf("clickhouse.ExtractLedger: %v", err)
	}

	const refund = int64(460)
	findLast := func(steps []walkStep) walkStep { return steps[len(steps)-1] }

	if len(spy.steps) != 3 {
		t.Fatalf("dispatcher walked %d changes, want 3 (fee, apply, post-apply refund): %v",
			len(spy.steps), spy.steps)
	}
	if got := findLast(spy.steps); got.Balance != refund {
		t.Errorf("dispatcher's LAST change is balance %d, want the P23 refund %d — "+
			"the pre-refund balance would be published as the ledger-final state", got.Balance, refund)
	}
	if len(ext.Changes) != 3 {
		t.Fatalf("lake extracted %d changes, want 3 (fee, apply, post-apply refund)", len(ext.Changes))
	}
	if got := ext.Changes[len(ext.Changes)-1]; got.Balance != refund {
		t.Errorf("lake's LAST row is balance %d, want the P23 refund %d", got.Balance, refund)
	}
	// op_index -1 marks it tx-level, like the fee phase it mirrors.
	if got := ext.Changes[len(ext.Changes)-1]; got.OpIndex != -1 {
		t.Errorf("post-apply fee row op_index = %d, want -1 (a tx-level change)", got.OpIndex)
	}
}

// evictionSpy records the walk's Removed changes — the shape the dispatcher's
// eviction phase dispatches — keyed so they compare against lake rows.
type evictionSpy struct{ steps []walkStep }

func (s *evictionSpy) Name() string { return "parity-eviction-spy" }

func (s *evictionSpy) Matches(c xdr.LedgerEntryChange) bool { return c.Removed != nil }

func (s *evictionSpy) Decode(ctx dispatcher.LedgerEntryChangeContext) ([]consumer.Event, error) {
	raw, err := ctx.Change.Removed.MarshalBinary()
	if err != nil {
		return nil, err
	}
	s.steps = append(s.steps, walkStep{
		Seq:     ctx.IntraLedgerSeq,
		TxHash:  ctx.TxHash,
		OpIndex: int32(ctx.OpIndex),
		KeyXDR:  base64.StdEncoding.EncodeToString(raw),
	})
	return nil, nil
}

// TestEntryWalkParity_EvictedKeysAreRecordedByBothWalkers: an entry evicted on TTL lapse appears only in the
// LCM evicted-keys list. A deleted (temporary) entry needs a `removed` row at the eviction ledger, as the
// live dispatcher writes it; persistent entries and contract code are archived, so no row.
func TestEntryWalkParity_EvictedKeysAreRecordedByBothWalkers(t *testing.T) {
	const ledger = 4713
	lcm := buildParityLedger(t, ledger, []parityTx{
		{seed: 0x91, success: true, fee: []int64{700}, apply: []int64{650}, postApplyFee: []int64{660}},
	})
	cid := xdr.ContractId{0xE1}
	dataKey := xdr.LedgerKey{
		Type: xdr.LedgerEntryTypeContractData,
		ContractData: &xdr.LedgerKeyContractData{
			Contract:   xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &cid},
			Key:        xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance},
			Durability: xdr.ContractDataDurabilityTemporary,
		},
	}
	persistentKey := dataKey
	persistentKey.ContractData = &xdr.LedgerKeyContractData{
		Contract:   dataKey.ContractData.Contract,
		Key:        xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance},
		Durability: xdr.ContractDataDurabilityPersistent,
	}
	codeKey := xdr.LedgerKey{Type: xdr.LedgerEntryTypeContractCode, ContractCode: &xdr.LedgerKeyContractCode{Hash: xdr.Hash{0xE3}}}
	ttlKey := xdr.LedgerKey{Type: xdr.LedgerEntryTypeTtl, Ttl: &xdr.LedgerKeyTtl{KeyHash: xdr.Hash{0xE2}}}
	lcm.V2.EvictedKeys = []xdr.LedgerKey{persistentKey, dataKey, codeKey, ttlKey}

	spy := &evictionSpy{}
	d := dispatcher.New()
	d.AddEntryDecoder(spy)
	if _, err := d.ProcessLedger(lcm, parityPassphrase); err != nil {
		t.Fatalf("dispatcher.ProcessLedger: %v", err)
	}
	ext, err := clickhouse.ExtractLedger(lcm, parityPassphrase)
	if err != nil {
		t.Fatalf("clickhouse.ExtractLedger: %v", err)
	}
	if ext.EvictedKeysUnreadable != 0 {
		t.Fatalf("EvictedKeysUnreadable = %d on a readable list", ext.EvictedKeysUnreadable)
	}

	var lake []walkStep
	var removed []clickhouse.LedgerEntryChangeRow
	var lastTxSeq uint32
	for _, row := range ext.Changes {
		if row.ChangeType != "removed" {
			lastTxSeq = max(lastTxSeq, row.IntraLedgerSeq)
			continue
		}
		removed = append(removed, row)
		lake = append(lake, walkStep{Seq: row.IntraLedgerSeq, TxHash: row.TxHash, OpIndex: row.OpIndex, KeyXDR: row.KeyXDR})
	}

	archived := map[string]bool{}
	for _, k := range []xdr.LedgerKey{persistentKey, codeKey} {
		raw, err := k.MarshalBinary()
		if err != nil {
			t.Fatalf("marshal archived key: %v", err)
		}
		archived[base64.StdEncoding.EncodeToString(raw)] = true
	}
	var deleted []walkStep
	for _, st := range spy.steps {
		if !archived[st.KeyXDR] {
			deleted = append(deleted, st)
		}
	}
	if len(spy.steps) != 4 || len(deleted) != 2 || len(lake) != 2 {
		t.Fatalf("evicted keys walked: dispatcher %d (%d deleted), lake %d, want 4 (2) and 2\n  dispatcher: %v\n  lake:       %v",
			len(spy.steps), len(deleted), len(lake), spy.steps, lake)
	}
	for i := range deleted {
		if deleted[i] != lake[i] {
			t.Errorf("eviction step %d differs:\n  dispatcher: %s key=%s\n  lake:       %s key=%s",
				i, deleted[i], deleted[i].KeyXDR, lake[i], lake[i].KeyXDR)
		}
	}

	wantTypes := []string{"contract_data", "ttl"}
	for i, row := range removed {
		if row.LedgerSeq != ledger || row.TxHash != "" || row.OpIndex != -1 {
			t.Errorf("eviction row %d at (ledger %d, tx %q, op %d), want (%d, \"\", -1)",
				i, row.LedgerSeq, row.TxHash, row.OpIndex, ledger)
		}
		if row.EntryType != wantTypes[i] || row.EntryXDR != "" {
			t.Errorf("eviction row %d entry_type=%q entry_xdr empty=%v, want %q with no entry",
				i, row.EntryType, row.EntryXDR == "", wantTypes[i])
		}
		// Rows share (ledger_seq, tx_hash, op_index), the RMT sort-key prefix,
		// so change_index alone keeps them from collapsing into one at merge.
		if row.ChangeIndex != uint32(i) {
			t.Errorf("eviction row %d change_index = %d, want %d", i, row.ChangeIndex, i)
		}
		if row.IntraLedgerSeq <= lastTxSeq {
			t.Errorf("eviction row %d intra_ledger_seq %d must follow every tx-phase change (last %d)",
				i, row.IntraLedgerSeq, lastTxSeq)
		}
	}
}

// TestEntryWalkParity_UnencodableChangeKeepsItsPosition: a change the lake cannot encode must still consume
// its position (tx phases and eviction phase), or every later row shifts. Type 99 fails XDR decode, so only
// a hand-built ledger can carry it.
func TestEntryWalkParity_UnencodableChangeKeepsItsPosition(t *testing.T) {
	const ledger = 4714
	lcm := buildParityLedger(t, ledger, []parityTx{
		{seed: 0xA1, success: true, fee: []int64{990}, apply: []int64{500}},
	})
	badType := xdr.LedgerEntryType(99)
	proc := &lcm.V2.TxProcessing[0]
	proc.FeeProcessing = append(xdr.LedgerEntryChanges{{
		Type:    xdr.LedgerEntryChangeTypeLedgerEntryUpdated,
		Updated: &xdr.LedgerEntry{Data: xdr.LedgerEntryData{Type: badType}},
	}}, proc.FeeProcessing...)
	cid := xdr.ContractId{0xE4}
	tempKey := xdr.LedgerKey{
		Type: xdr.LedgerEntryTypeContractData,
		ContractData: &xdr.LedgerKeyContractData{
			Contract:   xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &cid},
			Key:        xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance},
			Durability: xdr.ContractDataDurabilityTemporary,
		},
	}
	ttlKey := xdr.LedgerKey{Type: xdr.LedgerEntryTypeTtl, Ttl: &xdr.LedgerKeyTtl{KeyHash: xdr.Hash{0xE5}}}
	lcm.V2.EvictedKeys = []xdr.LedgerKey{{Type: badType}, tempKey, ttlKey}

	spy := &walkSpy{}
	d := dispatcher.New()
	d.AddEntryDecoder(spy)
	if _, err := d.ProcessLedger(lcm, parityPassphrase); err != nil {
		t.Fatalf("dispatcher.ProcessLedger: %v", err)
	}
	ext, err := clickhouse.ExtractLedger(lcm, parityPassphrase)
	if err != nil {
		t.Fatalf("clickhouse.ExtractLedger: %v", err)
	}
	if ext.EntryChangesUnencodable != 2 {
		t.Errorf("EntryChangesUnencodable = %d, want 2 (one tx-phase change, one evicted key)", ext.EntryChangesUnencodable)
	}

	live := append(append([]walkStep{}, spy.tx.steps...), spy.ev.steps...)
	lake := make([]walkStep, 0, len(ext.Changes))
	for _, row := range ext.Changes {
		lake = append(lake, walkStep{Seq: row.IntraLedgerSeq, TxHash: row.TxHash, OpIndex: row.OpIndex, Balance: row.Balance, KeyXDR: row.KeyXDR})
	}
	// Position 0 is the unencodable fee change, 3 the unencodable evicted key.
	wantSeqs := []uint32{1, 2, 4, 5}
	if len(live) != len(wantSeqs) || len(lake) != len(wantSeqs) {
		t.Fatalf("walked: dispatcher %d, lake %d, want %d each\n  dispatcher: %v\n  lake:       %v",
			len(live), len(lake), len(wantSeqs), live, lake)
	}
	for i, want := range wantSeqs {
		if live[i] != lake[i] || lake[i].Seq != want {
			t.Errorf("step %d: dispatcher %s, lake %s, want seq %d", i, live[i], lake[i], want)
		}
	}
}

// walkSpy records both shapes in one decoder: the dispatcher hands a change to
// the first decoder that matches it.
type walkSpy struct {
	tx spyDecoder
	ev evictionSpy
}

func (s *walkSpy) Name() string { return "parity-walk-spy" }

func (s *walkSpy) Matches(xdr.LedgerEntryChange) bool { return true }

func (s *walkSpy) Decode(ctx dispatcher.LedgerEntryChangeContext) ([]consumer.Event, error) {
	if ctx.Change.Removed != nil {
		return s.ev.Decode(ctx)
	}
	return s.tx.Decode(ctx)
}
