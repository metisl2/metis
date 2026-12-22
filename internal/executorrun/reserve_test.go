package executorrun

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txmanager"
)

type reserveRPC struct {
	head     common.Hash
	balance  int64
	mint     common.Hash
	statuses map[common.Hash]bridge.MessageStatus
}

func (r *reserveRPC) Call(_ context.Context, call struct{ Input hexutil.Bytes }, block rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if block.BlockHash != nil && *block.BlockHash == r.head && len(call.Input) >= 4 {
		switch [4]byte(call.Input) {
		case [4]byte(crypto.Keccak256([]byte("retirementCutoff(bytes32,uint32)"))):
			return make([]byte, 32), nil
		case [4]byte(crypto.Keccak256([]byte("messageStatus(bytes32)"))):
			status := r.statuses[common.BytesToHash(call.Input[4:])]
			return common.LeftPadBytes([]byte{byte(status)}, 32), nil
		case [4]byte(crypto.Keccak256([]byte("deliveryPaused()"))):
			return make([]byte, 32), nil
		}
	}
	if block.BlockHash == nil || *block.BlockHash != r.head || len(call.Input) != 4+6*common.HashLength {
		return nil, errors.New("unexpected route read")
	}
	_, token := genesis.AssetReserveAddresses()
	if common.BytesToHash(call.Input[4:36]) == r.mint {
		token = common.Address{7}
	}
	out := make([]byte, 7*common.HashLength)
	out[0] = 1
	copy(out[44:64], token[:])
	return out, nil
}

func (r *reserveRPC) GetStorageAt(_ context.Context, _ common.Address, key common.Hash, block rpc.BlockNumberOrHash) (common.Hash, error) {
	if block.BlockHash == nil || *block.BlockHash != r.head {
		return common.Hash{}, errors.New("unpinned cutoff")
	}
	for _, asset := range []common.Hash{{1}, {2}} {
		domain, version := common.Hash{}, common.BigToHash(big.NewInt(1))
		if key == crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ASSET_RECEIVE_PREPARED_V1")), domain[:], asset[:], version[:]) {
			return common.Hash{1}, nil
		}
	}
	return common.Hash{}, nil
}

func (r *reserveRPC) GetBalance(_ context.Context, target common.Address, block rpc.BlockNumberOrHash) (*hexutil.Big, error) {
	_, reserve := genesis.AssetReserveAddresses()
	if target != reserve || block.BlockHash == nil || *block.BlockHash != r.head {
		return nil, errors.New("wrong custody head")
	}
	return (*hexutil.Big)(big.NewInt(r.balance)), nil
}

func TestBatchReserveIsolation(t *testing.T) {
	view := txmanager.View{Block: &types.Header{Number: big.NewInt(2)}}
	mint := common.Hash{3}
	backend := &reserveRPC{head: view.Block.Hash(), balance: 11, mint: mint, statuses: map[common.Hash]bridge.MessageStatus{{1}: bridge.StatusDisabled, {2}: bridge.StatusSucceeded}}
	w := reserveWorker(t, backend)
	first, second, other := releaseMessage(1, common.Hash{1}, 6), releaseMessage(2, common.Hash{2}, 7), releaseMessage(3, mint, 100)

	required, err := w.remainingPrincipal(t.Context(), view, []scheduler.Message{first, second})
	if err != nil || required.Cmp(first.Asset.Amount) != 0 {
		t.Fatal("disabled principal must remain outstanding after the other release settles", required, err)
	}
	w.preview = true
	if err := w.checkReserves(t.Context(), view, []scheduler.Message{first, second}); !errors.Is(err, errWaiting) {
		t.Fatal("preview did not report shortfall", err)
	}
	w.preview = false
	if err := w.checkReserves(t.Context(), view, []scheduler.Message{first, first, other}); err != nil {
		t.Fatal("duplicate or mint charged", err)
	}
	if err := w.checkReserves(t.Context(), view, []scheduler.Message{first, other, second}); !errors.Is(err, errWaiting) {
		t.Fatal("combined release must wait", err)
	}
	if err := w.checkReserves(t.Context(), view, []scheduler.Message{other}); err != nil {
		t.Fatal("unaffected mint blocked", err)
	}
	for _, msg := range []scheduler.Message{first, second} {
		if err := w.checkReserves(t.Context(), view, []scheduler.Message{msg}); !errors.Is(err, errWaiting) {
			t.Fatal("single release bypassed quarantine", err)
		}
	}
	w.preview = true
	if err := w.checkReserves(t.Context(), view, []scheduler.Message{first}); !errors.Is(err, errWaiting) {
		t.Fatal("preview ignored existing quarantine", err)
	}
}

func reserveWorker(t *testing.T, backend *reserveRPC) *worker {
	server := rpc.NewServer()
	t.Cleanup(server.Stop)
	if err := server.RegisterName("eth", backend); err != nil {
		t.Fatal(err)
	}
	client := ethclient.NewClient(rpc.DialInProc(server))
	t.Cleanup(client.Close)
	return &worker{client: client, cfg: scheduler.Configuration{ReserveDirectory: t.TempDir(), Dispatcher: common.Address{5}}}
}

func releaseMessage(id byte, asset common.Hash, amount int64) scheduler.Message {
	payload := make([]byte, 6*common.HashLength)
	copy(payload, asset[:])
	return scheduler.Message{
		MessageType: bridge.AssetTransferKind,
		Payload:     payload,
		ID:          common.Hash{id},
		Asset:       bridge.AssetTransfer{AssetId: asset, MappingVersion: 1, Amount: big.NewInt(amount)},
	}
}

// The pool and nonce journal are real. Only the pinned route, status and
// reserve reads are fixtures. A may resume after preflight but before inclusion.
func TestDisabledPrincipalBeforeBroadcast(t *testing.T) {
	ctx := t.Context()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	key, err := crypto.GenerateKey()
	check(err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	node := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}})
	defer func() { check(node.Close()) }()
	chain := reservationChain{node.Client().(txmanager.Chain)}
	head, err := chain.HeaderByNumber(ctx, nil)
	check(err)
	view := txmanager.View{Block: head}
	domain := txmanager.Domain{Genesis: head.Hash(), ChainID: big.NewInt(1337), Sender: sender}
	root := t.TempDir()
	check(txmanager.Initialize(ctx, root, domain, chain, view))
	local, err := signing.NewLocalKey(key)
	check(err)
	messages := []scheduler.Message{releaseMessage(1, common.Hash{1}, 6), releaseMessage(2, common.Hash{2}, 7)}
	backend := &reserveRPC{head: head.Hash(), balance: 13, statuses: make(map[common.Hash]bridge.MessageStatus)}
	w := reserveWorker(t, backend)
	authorize := func(ctx context.Context, v txmanager.View, _ txmanager.Intent, tx *types.Transaction) (*txmanager.SpendingApproval, error) {
		if e := w.checkPendingReserves(ctx, v, tx, messages); e != nil {
			return nil, e
		}
		return testSpendingApproval(), nil
	}
	signer := awaitingSignature{signing.Transaction{Key: local}, func() {
		backend.statuses[messages[0].ID] = bridge.StatusDisabled
		backend.balance = 11
	}}
	w.manager, err = txmanager.Open(root, domain, chain, signer)
	check(err)
	defer func() { check(w.manager.Close()) }()
	intent := txmanager.Intent{Purpose: purpose, Authorization: common.Hash{1}, ProtocolVersion: 1, Messages: messageIDs(messages)}
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: domain.ChainID, To: &w.cfg.Dispatcher, Gas: params.TxGas, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(3 * params.GWei)})
	_, err = (txmanager.Submission{Manager: w.manager, Authorize: authorize}).Submit(ctx, view, intent, tx, false)
	if !errors.Is(err, errWaiting) || !strings.Contains(err.Error(), "insufficient native reserve") {
		t.Fatal("expected original 13 wei exposure", err)
	}
	r, err := w.manager.Record(0)
	check(err)
	if len(r.Versions) != 1 || len(r.Versions[0].Raw) == 0 || r.Versions[0].Attempts != 0 {
		t.Fatal("expected one stored signature and no broadcast")
	}
	n, err := node.Client().PendingNonceAt(ctx, sender)
	check(err)
	if n != 0 {
		t.Fatal("unexpected transaction in pool", n)
	}
}
