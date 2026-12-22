package rpc

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	native "github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

type feeHistoryView struct {
	InstalledView
	chain execution.Chain
}

func (v feeHistoryView) ExecutionChain() execution.Chain { return v.chain }
func (feeHistoryView) InstalledHeadAt(uint64) (protocol.Head, error) {
	return protocol.Head{H: 1, E: 1}, nil
}

func TestKeyRevealFeeCancelsStateRead(t *testing.T) {
	t.Parallel()
	view := feeHistoryView{chain: execution.NewChain(&logHistory{head: 2}, storage.Execution{},
		func(context.Context, common.Hash) (*state.StateDB, error) {
			t.Error("cancelled historical query entered execution state acquisition")
			return nil, errors.New("unexpected execution state read")
		}, 0, testkeys.Schedule)}
	api := newNativeAPI(nil, func(context.Context) (InstalledView, func(), error) { return view, func() {}, nil })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	height := hexutil.Uint64(1)
	if _, err := api.GetKeyRevealFee(ctx, 1, &height); !errors.Is(err, context.Canceled) {
		t.Fatalf("fee query returned %v, want context.Canceled", err)
	}
}

type requestHeaders struct{ *logHistory }

func (requestHeaders) GetHeader(_ common.Hash, e uint64) *types.Header { return &types.Header{Time: e} }

type requestHistoryView struct {
	feeHistoryView
	frozen execution.NormalContext
	native native.BidState
}

func (v requestHistoryView) Head() protocol.Head                      { return protocol.Head{H: 3} }
func (v requestHistoryView) EstimateContext() execution.NormalContext { return v.frozen }
func (v requestHistoryView) LedgerStateAt(_ context.Context, height uint64) (protocol.Head, native.BidState, error) {
	e := uint64(1)
	if height == 3 {
		e = 2
	} else {
		v.native.ConsumedSequence = 0
	}
	return protocol.Head{H: height, E: e, ExecutionRoot: common.Hash{31: byte(e)}}, v.native, nil
}

func TestRequestPhaseAtHeight(t *testing.T) {
	hub, escrow := protocol.RequestHubAddress(), genesis.DepositEscrowAddress()
	payer := common.Address{0: 3}
	r := protocol.HubRequest{Sequence: 1, EnqueuedExecutionTime: 1, Instance: common.Hash{1}, Kind: protocol.TopUpBid, EnqueuedHeight: 1, GweiAmount: 3, Applicant: payer, Recipient: payer}
	data, err := r.Encode()
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	view := requestHistoryView{frozen: execution.NormalContext{Schedule: testkeys.Schedule, Hub: hub, Escrow: escrow}}
	img := testgenesis.Approved(t)
	db.SetCode(hub, img.FreshExecutionAccount(hub).Code, tracing.CodeChangeGenesis)
	db.SetCode(escrow, img.FreshExecutionAccount(escrow).Code, tracing.CodeChangeGenesis)
	db.SetState(hub, common.Hash{31: execution.HubInstanceSlot}, r.Instance)
	db.SetState(hub, common.Hash{31: execution.HubCursorSlot}, common.Hash{23: 1})
	key := crypto.Keccak256Hash(common.Hash{31: 1}.Bytes(), common.Hash{31: execution.HubQueueSlot}.Bytes())
	db.SetState(hub, key, common.Hash{30: 4, 31: 1})
	start := new(big.Int).SetBytes(crypto.Keccak256(key[:]))
	for i := 0; i < len(data); i += 32 {
		db.SetState(hub, common.BigToHash(start), common.BytesToHash(data[i:i+32]))
		start.Add(start, big.NewInt(1))
	}
	lock := crypto.Keccak256Hash(common.Hash{31: 1}.Bytes(), common.Hash{}.Bytes())
	db.SetState(escrow, lock, common.BytesToHash(payer[:]))
	terms := common.BigToHash(new(big.Int).Add(lock.Big(), big.NewInt(1)))
	db.SetState(escrow, terms, common.Hash{3: 5, 11: 3, 12: 3})
	end := db.Copy()
	end.SetState(hub, common.Hash{31: execution.HubCursorSlot}, common.Hash{23: 1, 31: 1})
	end.SetState(hub, key, common.Hash{})
	end.SetState(escrow, terms, common.Hash{3: 4, 11: 3, 12: 3})
	view.chain = execution.NewChain(requestHeaders{&logHistory{head: 2}}, storage.Execution{}, func(_ context.Context, root common.Hash) (*state.StateDB, error) {
		switch root[31] {
		case 1:
			return db, nil
		case 2:
			return end, nil
		}
		return nil, errors.New("missing execution root")
	}, 0, testkeys.Schedule)
	record := native.RequestRecord{Sequence: 1, ID: r.ID(hub), Kind: r.Kind, Status: native.Rejected, Applicant: native.Address(payer), Recipient: native.Address(payer), Amount: 3}
	wire, err := protocol.MarshalSSZ(&record)
	if err != nil {
		t.Fatal(err)
	}
	root, err := protocol.HashTreeRoot(&record)
	if err != nil {
		t.Fatal(err)
	}
	view.native = native.BidState{Tree: *native.New(r.Instance), ConsumedSequence: 1}
	if _, err = view.native.Tree.PutLedgerValue(native.RequestRecordNamespace, binary.LittleEndian.AppendUint64(nil, 1), protocol.Hash(root), wire); err != nil {
		t.Fatal(err)
	}
	api := newNativeAPI(nil, func(context.Context) (InstalledView, func(), error) { return view, func() {}, nil })
	for _, seq := range []hexutil.Uint64{0, 2} {
		if item, err := api.GetRequest(t.Context(), seq, nil); item != nil || err != nil {
			t.Fatal("unallocated request", seq, item, err)
		}
	}
	for _, height := range []hexutil.Uint64{1, 2} {
		q, err := api.GetRequest(t.Context(), 1, &height)
		if err != nil || q.Phase != "queued" || q.Original == nil || q.Original.EnqueuedHeight != 1 || q.Original.EnqueuedExecutionTime != 1 || q.Head.H != uint64(height) || q.Head.E != 1 || q.Entity != 0 || q.ID != r.ID(hub) || q.DepositStatus == nil || *q.DepositStatus != 5 {
			t.Fatal("wrong pinned queued result", q, err)
		}
		raw, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"Status", "AcceptedHeight", "AcceptedTime", "MatureAt", "EnqueueE", "QueuePosition", "rejectionReason"} {
			if string(fields[field]) != "null" {
				t.Fatal("fabricated disposition", field, string(fields[field]))
			}
		}
	}
	consumed, err := api.GetRequest(t.Context(), 1, nil)
	if err != nil || consumed.Phase != "consumed" || consumed.Status != 1 || consumed.ID != r.ID(hub) || consumed.DepositStatus == nil || *consumed.DepositStatus != 4 || consumed.Original != nil {
		t.Fatal("rejected member refund", consumed, err)
	}
	end.SetState(escrow, terms, common.Hash{3: 3, 11: 3, 12: 3})
	if _, err := api.GetRequest(t.Context(), 1, nil); err == nil {
		t.Fatal("refundable member deposit accepted")
	}
	end.SetState(hub, common.Hash{31: execution.HubCursorSlot}, common.Hash{23: 1})
	var missing *execution.MissingHistory
	if _, err := api.GetRequest(t.Context(), 2, nil); err == nil || errors.As(err, &missing) {
		t.Fatal("cursor mismatch hidden by null result")
	}
	end.SetCode(hub, []byte{0}, tracing.CodeChangeUnspecified)
	if _, err := api.GetRequest(t.Context(), 2, nil); !errors.As(err, &missing) || missing.Height != 3 || missing.Unit != "H" || missing.ErrorCode() != storage.HistoryUnavailableCode {
		t.Fatal("unavailable historical implementation", err)
	}
	db.SetState(hub, key, common.Hash{})
	if _, err := api.GetRequest(t.Context(), 1, new(hexutil.Uint64(1))); err == nil {
		t.Fatal("missing queue preimage")
	}
	unavailable := execution.HistoryUnavailable("execution state", "E", 2)
	view.chain = execution.NewChain(requestHeaders{&logHistory{head: 2}}, storage.Execution{}, func(context.Context, common.Hash) (*state.StateDB, error) {
		return nil, unavailable
	}, 0, testkeys.Schedule)
	if _, err := api.GetRequest(t.Context(), 1, new(hexutil.Uint64(1))); !errors.Is(err, unavailable) {
		t.Fatal("missing historical execution state", err)
	}
}

// The installed role snapshot survives independently of the transition history.
type retainedRolesView struct {
	InstalledView
}

func (retainedRolesView) Head() protocol.Head { return protocol.Head{H: 3} }
func (retainedRolesView) NativeStateAt(h uint64) (protocol.Head, native.BidState, error) {
	return protocol.Head{H: h}, native.BidState{
		Tree:              *native.New(protocol.NetworkInstanceID{1}),
		HasSequencerIndex: true, LastSequencerIndex: 1, Registered: []uint64{0},
		Members: map[uint64]native.Member{0: {ActiveGwei: 100}},
	}, nil
}
func (retainedRolesView) LedgerStateAt(context.Context, uint64) (protocol.Head, native.BidState, error) {
	return protocol.Head{}, native.BidState{}, execution.HistoryUnavailable("CL ledger", "H", 2)
}
func (retainedRolesView) PublicKey(protocol.KeyRecord) ([]byte, error) { return []byte{1}, nil }

func TestHistoricalSequencerFromRoleSnapshot(t *testing.T) {
	api := newNativeAPI(nil, func(context.Context) (InstalledView, func(), error) { return retainedRolesView{}, func() {}, nil })
	h := hexutil.Uint64(1)
	registered, err := api.GetSequencer(t.Context(), 0, &h)
	if err != nil || registered == nil || registered.Head.H != 1 || !registered.Registered || registered.ActiveGwei != 100 {
		t.Fatalf("registered member: %+v, %v", registered, err)
	}
	if unassigned, err := api.GetSequencer(t.Context(), 2, &h); err != nil || unassigned != nil {
		t.Fatalf("unassigned member: %+v, %v", unassigned, err)
	}
	var missing interface{ ErrorCode() int }
	if _, err := api.GetSequencer(t.Context(), 1, &h); !errors.As(err, &missing) || missing.ErrorCode() != storage.HistoryUnavailableCode {
		t.Fatalf("retired member needs ledger history, got %v", err)
	}
}
