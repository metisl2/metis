package bridgeclient

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/bridgeview"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
)

type sendRPC struct {
	block                                            *types.Header
	sender, outbox, registry, escrow, spender, token common.Address
	source, id                                       common.Hash
	version, fee, allowance                          uint64
	balance                                          int64
}
type sendRead struct {
	To, From                                       common.Address
	Input                                          hexutil.Bytes
	Gas, Value, MaxFeePerGas, MaxPriorityFeePerGas hexutil.Uint64
}

func (r *sendRPC) GetTransactionCount(sender common.Address, at rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if sender != r.sender || at.BlockHash == nil || *at.BlockHash != r.block.Hash() {
		return 0, errors.New("bad nonce read")
	}
	return 14, nil
}
func (r *sendRPC) GetBlockByNumber(_ string, _ bool) *types.Header { return r.block }
func (r *sendRPC) GetBalance(sender common.Address, at rpc.BlockNumberOrHash) (*hexutil.Big, error) {
	if sender != r.sender || at.BlockHash == nil || *at.BlockHash != r.block.Hash() {
		return nil, errors.New("bad balance read")
	}
	return (*hexutil.Big)(big.NewInt(r.balance)), nil
}
func (r *sendRPC) Call(call sendRead, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if at.BlockHash == nil || *at.BlockHash != r.block.Hash() {
		return nil, errors.New("unpinned call")
	}
	word := func(n uint64) []byte { return common.LeftPadBytes(new(big.Int).SetUint64(n).Bytes(), 32) }
	address := func(a common.Address) []byte { return common.LeftPadBytes(a[:], 32) }
	is := func(sig string) bool { return bytes.HasPrefix(call.Input, crypto.Keccak256([]byte(sig))[:4]) }
	switch {
	case call.To == r.outbox && is("registry()"):
		return address(r.registry), nil
	case call.To == r.outbox && is("escrow()"):
		return address(r.escrow), nil
	case call.To == r.outbox && is("checkpoint()"):
		return bytes.Join([][]byte{word(123), word(7), word(300)}, nil), nil
	case call.To == r.outbox && is("quoteAsset((bytes32,uint256,address,address))"):
		return bytes.Join([][]byte{r.source[:], word(r.version), word(r.fee), word(r.fee), address(r.token), address(r.spender), word(1), word(0)}, nil), nil
	case call.To == r.registry && is("route(bytes32)"):
		return bytes.Join([][]byte{address(r.token), address(common.Address{6}), word(3), word(6), word(1), word(3)}, nil), nil
	case call.To == r.token && is("allowance(address,address)") && bytes.Equal(call.Input[4:], append(address(r.sender), address(r.escrow)...)):
		return word(r.allowance), nil
	}
	if call.From != r.sender || call.Gas != 100000 || call.MaxFeePerGas != 5 || call.MaxPriorityFeePerGas != 2 {
		return nil, errors.New("bad payer or typed simulation")
	}
	switch {
	case call.To == r.token && is("approve(address,uint256)") && bytes.Equal(call.Input[4:], append(address(r.escrow), word(20)...)) && call.Value == 0:
		return word(1), nil
	case call.To == r.outbox && is("sendAsset((bytes32,uint256,address,address),bytes32,uint64)") && bytes.Equal(call.Input[132:], append(r.source.Bytes(), word(r.version)...)) && uint64(call.Value) == r.fee:
		return r.id[:], nil
	}
	return nil, errors.New("wrong destination, value or calldata")
}

func TestWalletApprovalRequoteAndSimulation(t *testing.T) {
	api := &sendRPC{block: &types.Header{Number: big.NewInt(41), Difficulty: big.NewInt(0)}, sender: common.Address{1}, outbox: common.Address{2}, registry: common.Address{3}, escrow: common.Address{4}, token: common.Address{5}, version: 1, fee: 11, balance: 500017}
	api.spender = api.escrow
	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("eth", api); err != nil {
		t.Fatal(err)
	}
	client := ethclient.NewClient(rpc.DialInProc(server))
	defer client.Close()
	v := walletView{client: client, profile: genesis.GenericBridge{Escrow: genesis.BridgeDeployment{Account: api.escrow}, EpochCapacity: 300}, block: api.block, outbox: api.outbox, registry: api.registry, domain: bridge.SourceDomain{SourceChainId: big.NewInt(1), TargetChainId: big.NewInt(3), SourceNetworkInstanceId: common.Hash{1}, TargetNetworkInstanceId: common.Hash{2}, BridgeVersion: 1, OutboxInstanceId: common.Hash{3}}}
	api.source, _ = v.domain.Hash()
	asset := bridge.AssetTransfer{MappingCommitment: common.Hash{8}, Amount: big.NewInt(20), Recipient: common.Address{9}, RefundRecipient: common.Address{10}}
	env, err := asset.Envelope(api.sender)
	if err != nil {
		t.Fatal(err)
	}
	api.id = env.Commitments(api.source, 7).MessageID
	prepare := func() (ActionPlan, error) {
		return v.prepareAsset(t.Context(), api.sender, asset, Terms{100000, big.NewInt(5), big.NewInt(2)})
	}
	approval, err := prepare()
	if err != nil || !approval.Approval || approval.Quote.FeeVersion != 1 || approval.Transaction.Value().Sign() != 0 || *approval.Transaction.To() != api.token || approval.DAFee != nil {
		t.Fatal("wrong approval", approval, err)
	}
	api.version, api.fee, api.allowance = 2, 17, 20
	send, err := prepare()
	if err != nil || send.Approval || send.Quote.FeeVersion != 2 || send.Transaction.Value().Uint64() != 17 || *send.Transaction.To() != api.outbox || send.Transaction.Nonce() != 14 || send.ExecutionBudget.Uint64() != 500000 || send.MessageIDs[0] != api.id {
		t.Fatal("wrong send", send, err)
	}
	api.escrow[0] ^= 1
	if _, err := prepare(); err == nil {
		t.Fatal("trusted changed escrow")
	}
	api.escrow[0] ^= 1
	api.spender = common.Address{11}
	if _, err := prepare(); err == nil {
		t.Fatal("trusted changed spender")
	}
	api.spender = api.escrow
	api.balance--
	if _, err := prepare(); err == nil {
		t.Fatal("missing service fee coverage")
	}
	api.balance++
	api.id[0] ^= 1
	if _, err := prepare(); err == nil {
		t.Fatal("accepted changed message ID")
	}
}

func TestWalletMetisBudget(t *testing.T) {
	header := protocol.Head{H: 8, BlockID: common.Hash{1}, Time: 100}
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(3), Gas: 100000, GasFeeCap: big.NewInt(7), GasTipCap: big.NewInt(2), To: &common.Address{1}, Value: big.NewInt(15), Data: []byte{5, 6, 7}})
	units, err := execution.MeterDA(tx, protocol.V1Rules().DAEnvelopeUnits)
	if err != nil {
		t.Fatal(err)
	}
	value := func(n int64) *hexutil.Big { return (*hexutil.Big)(big.NewInt(n)) }
	fee := int64(5 * units)
	q := metisrpc.FeeEstimate{EstimatedOpenTime: 100, ExecutionTime: 101, ProductionSource: "auction", Coinbase: common.Address{3}, Parent: header.BlockID, Height: 9, ProtocolVersion: 1, Gas: 60000, ExecutionBudget: value(700000), DAGasUsed: hexutil.Uint64(units), DAGasPrice: 5, DAFee: value(fee), Total: value(300000 + fee), Required: value(700015 + fee)}
	if charge, err := bridgeview.EstimatedDA(header, 1, tx, units, q); err != nil || charge.Int64() != fee {
		t.Fatal(charge, err)
	}
	for _, mutate := range []func(*metisrpc.FeeEstimate){func(q *metisrpc.FeeEstimate) { q.Parent = common.Hash{} }, func(q *metisrpc.FeeEstimate) { q.Required = value(700015 + fee + fee) }, func(q *metisrpc.FeeEstimate) { q.ExecutionBudget = value(700015) }, func(q *metisrpc.FeeEstimate) { q.DAGasUsed++ }, func(q *metisrpc.FeeEstimate) { q.ExecutionTime++ }} {
		changed := q
		mutate(&changed)
		if _, err := bridgeview.EstimatedDA(header, 1, tx, units, changed); err == nil {
			t.Fatal("inconsistent payment estimate accepted")
		}
	}
}
