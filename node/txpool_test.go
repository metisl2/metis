package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	gethnode "github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

func TestPooledFees(t *testing.T) {
	t.Parallel()

	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	defer func() { _ = n.Close() }()
	s := sequencerSigner(t, t.TempDir(), 2)
	defer func() { _ = s.Close() }()
	var viewReads, releases atomic.Uint64
	read := func() *chainview.View {
		viewReads.Add(1)
		return n.InstalledView()
	}
	p, err := txpool.New(read, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	input := workload(t, n)
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	// Contract creation loops until its execution gas runs out.
	oog, err := types.SignNewTx(key, types.LatestSigner(n.config), &types.DynamicFeeTx{ChainID: n.config.ChainID, Nonce: 4, Gas: 1000000, GasFeeCap: big.NewInt(2000000000), GasTipCap: big.NewInt(3), Data: common.FromHex("0x5b5f56")})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := oog.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	input.Transactions = append(input.Transactions, encoded)
	v := validatorSigner(t, t.TempDir(), 1)
	defer func() { _ = v.Close() }()
	clock := testClock(n.head.Time + 1)
	o, err := n.open(clock.Now(), 1)
	if err != nil {
		t.Fatal(err)
	}
	var first types.Transaction
	if err = first.UnmarshalBinary(input.Transactions[0]); err != nil {
		t.Fatal(err)
	}
	from, err := types.Sender(types.LatestSigner(n.config), &first)
	if err != nil {
		t.Fatal(err)
	}
	openState := func(context.Context) (metisrpc.InstalledView, func(), error) {
		return read(), func() { releases.Add(1) }, nil
	}
	server := rpc.NewServer()
	if err := gethnode.RegisterApis(metisrpc.APIs(read, openState, p, &clock, nil), nil, server); err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	client := rpc.DialInProc(server)
	defer client.Close()
	quote := func(raw []byte) (metisrpc.FeeEstimate, error) {
		t.Helper()
		beforeReads, beforeReleases := viewReads.Load(), releases.Load()
		var estimate metisrpc.FeeEstimate
		err := client.CallContext(t.Context(), &estimate, "metis_estimateTransactionFees", from, hexutil.Bytes(raw))
		reads, released := viewReads.Load()-beforeReads, releases.Load()-beforeReleases
		if reads != 1 || released != 1 {
			t.Fatalf("fee estimate used %d views and released %d pinned views, want one of each", reads, released)
		}
		return estimate, err
	}
	estimate, err := quote(input.Transactions[0])
	if err != nil || estimate.DAGasUsed != 128 || uint64(estimate.ExecutionTime) != o.ExecutionTime || estimate.Parent != o.Parent.BlockID || uint64(estimate.Height) != o.Height || uint64(estimate.ProtocolVersion) != uint64(o.ProtocolVersion) {
		t.Fatalf("estimate %+v: %v", estimate, err)
	}
	// A COINBASE mismatch reverts. Both outcomes must release the state view.
	for _, index := range []uint64{0, 1} {
		beneficiary := common.Address(n.native.Members[index].Beneficiary)
		code := append([]byte{0x41, 0x73}, beneficiary.Bytes()...)
		code = append(code, 0x14, 0x60, 0x1d, 0x57, 0x5f, 0x5f, 0xfd, 0x5b, 0x00)
		create := types.NewTx(&types.DynamicFeeTx{ChainID: n.config.ChainID, Gas: 500000,
			GasTipCap: first.GasTipCap(), GasFeeCap: first.GasFeeCap(), Data: code})
		initcode, err := create.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		_, err = quote(initcode)
		if index == 0 && err != nil || index == 1 && (err == nil || err.Error() != vm.ErrExecutionReverted.Error()) {
			t.Fatalf("estimate with beneficiary %d: %v", index, err)
		}
	}
	for _, raw := range input.Transactions {
		var hash common.Hash
		if err := client.CallContext(t.Context(), &hash, "eth_sendRawTransaction", hexutil.Bytes(raw)); err != nil || hash != crypto.Keccak256Hash(raw) {
			t.Fatal(err)
		}
	}
	var fields map[string]json.RawMessage
	firstHash := crypto.Keccak256Hash(input.Transactions[0])
	if err := client.CallContext(t.Context(), &fields, "eth_getTransactionByHash", firstHash); err != nil || string(fields["blockTimestamp"]) != "null" {
		t.Fatalf("pending timestamp %s: %v", fields["blockTimestamp"], err)
	}
	pending, err := n.Transactions(p, o, 0)
	if err != nil || len(pending) != len(input.Transactions) {
		t.Fatalf("pending %d: %v", len(pending), err)
	}
	_, candidateHeader, err := n.round().CandidateHeaders(o, 0)
	if err != nil {
		t.Fatal(err)
	}
	size, err := protocol.SizeSSZ(&protocol.CandidateInput{Transactions: pending})
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{size, size - 1} {
		selected, err := p.Select(o.Parent, candidateHeader, uint64(limit))
		if err != nil || (len(selected) == len(pending)) != (limit == size) {
			t.Fatalf("budget %d, selected %d: %v", limit, len(selected), err)
		}
	}
	checkPoolBidRetry(t, n, &clock, v, s, p)
	input.Transactions = pending
	raw, err := n.Produce(t.Context(), &clock, v, s, input)
	if err != nil {
		t.Fatal(err)
	}
	if err = n.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	if err := client.CallContext(t.Context(), &fields, "eth_getTransactionByHash", firstHash); err != nil || string(fields["blockTimestamp"]) != strconv.Quote(hexutil.EncodeUint64(n.CurrentHeader().Time)) {
		t.Fatalf("installed timestamp %s: %v", fields["blockTimestamp"], err)
	}
	// All included transactions paid the same execution tip, including failures.
	var tip, suggested hexutil.Big
	if err := client.CallContext(t.Context(), &tip, "eth_maxPriorityFeePerGas"); err != nil || tip.ToInt().Cmp(first.GasTipCap()) != 0 {
		t.Fatalf("installed-block tip %s, want %s: %v", &tip, first.GasTipCap(), err)
	}
	wantPrice := new(big.Int).Add(n.CurrentHeader().BaseFee, first.GasTipCap())
	if err := client.CallContext(t.Context(), &suggested, "eth_gasPrice"); err != nil || suggested.ToInt().Cmp(wantPrice) != 0 {
		t.Fatalf("installed-block gas price %s, want %s: %v", &suggested, wantPrice, err)
	}
	vaultFees := new(big.Int)
	senderSpent := big.NewInt(13)
	header := n.CurrentHeader()
	upstream := rawdb.ReadReceipts(n.el, header.Hash(), header.Number.Uint64(), header.Time, n.Config())
	if len(upstream) != len(pending) {
		t.Fatalf("geth receipts: got %d, want %d", len(upstream), len(pending))
	}
	for i, raw := range pending {
		rebuilt, err := n.ExecutionChain().TransactionReceipt(t.Context(), crypto.Keccak256Hash(raw))
		if err != nil || rebuilt == nil || !reflect.DeepEqual(rebuilt.Receipt, upstream[i]) {
			t.Fatalf("transaction %d differs from geth receipt: %+v, %v", i, rebuilt, err)
		}
		var r *metisrpc.FeeReceipt
		err = client.CallContext(t.Context(), &r, "eth_getTransactionReceipt", crypto.Keccak256Hash(raw))
		if err != nil || r == nil {
			t.Fatalf("receipt: %v", err)
		}
		want := new(big.Int).Mul(r.EffectiveGasPrice.ToInt(), new(big.Int).SetUint64(uint64(r.GasUsed)))
		var tx types.Transaction
		if err := tx.UnmarshalBinary(raw); err != nil {
			t.Fatal(err)
		}
		fee := new(big.Int).SetUint64(uint64(128+len(tx.Data())) * uint64(estimate.DAGasPrice))
		want.Add(want, fee)
		vaultFees.Add(vaultFees, fee)
		senderSpent.Add(senderSpent, want)
		if r.TotalNetworkFee.ToInt().Cmp(want) != 0 || r.DAFee.ToInt().Cmp(fee) != 0 || (r.Status == 0) != (i >= 3) {
			t.Fatalf("tx %d: %+v", i, r)
		}
	}
	db, err := n.ExecutionChain().StateAt(n.head.ExecutionRoot, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if vaultFees.Cmp(db.GetBalance(n.frozen.OperationsVault).ToBig()) != 0 {
		t.Fatal("vault balance differs from receipts")
	}
	if got := new(big.Int).Sub(n.image.FreshExecutionAccount(from).Balance, db.GetBalance(from).ToBig()); got.Cmp(senderSpent) != 0 {
		t.Fatalf("sender spent %s want %s", got, senderSpent)
	}
}

// Only the fixed envelope charge changes. V1 and V2 share the fork,
// parent balances, DA price and transaction encoding.
func meterSchedule(t *testing.T, start, activation uint64) protocol.Schedule {
	t.Helper()
	v2 := protocol.V1Rules()
	v2.DAEnvelopeUnits++
	plan, err := protocol.NewSchedule(1, start, []protocol.ProtocolUpgrade{{Timestamp: activation, Version: 2}},
		protocol.RuleTransition{From: 1, To: 2, Rules: v2})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestPoolRepricesAtCommonHead(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	const activation = math.MaxUint64 - 100
	img.Schedule = meterSchedule(t, img.Execution.Timestamp, activation)
	f := newRequestHistory(t, img)
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	from := crypto.PubkeyToAddress(key.PublicKey)
	f.normal(f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 100000000, ""), f.tx(3, from, 100000000, ""))
	n := f.n
	p, err := txpool.New(n.InstalledView, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	price := n.daPrice()
	const gas = 500000
	feeCap := big.NewInt(2000000000)
	// Leave just enough for two transactions, including both DA reservations.
	value := f.el().GetBalance(from).ToBig()
	value.Sub(value, new(big.Int).Mul(big.NewInt(2*gas), feeCap))
	value.Sub(value, new(big.Int).SetUint64(256*price))
	sign := func(nonce uint64, cap *big.Int, tip int64, value *big.Int) []byte {
		tx, err := types.SignNewTx(key, types.LatestSigner(n.config), &types.DynamicFeeTx{ChainID: n.config.ChainID, Nonce: nonce, GasFeeCap: cap, GasTipCap: big.NewInt(tip), Gas: gas, To: &from, Value: value})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	server, err := metisrpc.NewServer(n.InstalledView, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	client := rpc.DialInProc(server)
	defer client.Close()
	check := func(ready, queued int) {
		t.Helper()
		// Sample before RPC or selection can refresh the pool for this head.
		c, err := p.Capacity()
		if err != nil || c.Pending != uint64(ready) || c.Queued != uint64(queued) || c.LargestAccount != uint64(ready) || c.ExecutableSlots != uint64(ready) || c.Slots != uint64(ready+queued) || (ready > 0 && c.PendingSlots != 2) {
			t.Fatalf("capacity for %d/%d: %+v, %v", ready, queued, c, err)
		}
		pending := rpc.BlockNumberOrHashWithNumber(rpc.PendingBlockNumber)
		var next hexutil.Uint64
		err = client.CallContext(t.Context(), &next, "eth_getTransactionCount", from, pending)
		if err != nil || uint64(next) != f.el().GetNonce(from)+uint64(ready) {
			t.Fatalf("pending nonce %d for %d eligible entries: %v", next, ready, err)
		}
		var view map[string]map[string]map[string]json.RawMessage
		err = client.CallContext(t.Context(), &view, "txpool_contentFrom", from)
		if err != nil || len(view["pending"]) != ready || len(view["queued"]) != queued {
			t.Fatalf("pending/queued want %d/%d: %v %v", ready, queued, view, err)
		}
		o, err := n.open(n.head.Time+1, 1)
		if err != nil {
			t.Fatal(err)
		}
		txs, err := n.Transactions(p, o, 0)
		if err != nil || len(txs) != ready {
			t.Fatalf("selected %d want %d: %v", len(txs), ready, err)
		}
		for i, raw := range txs {
			var tx types.Transaction
			if err := tx.UnmarshalBinary(raw); err != nil || tx.Nonce() != uint64(i) {
				t.Fatalf("selected nonce %d: %v", i, err)
			}
			fields := view["pending"][strconv.FormatUint(tx.Nonce(), 10)]
			if string(fields["hash"]) != strconv.Quote(tx.Hash().Hex()) {
				t.Fatalf("pending transaction at nonce %d differs from selected %s", tx.Nonce(), tx.Hash())
			}
		}
	}
	// With an empty pool, the execution budget fits but the DA fee is short by one wei.
	singleValue := f.el().GetBalance(from).ToBig()
	singleValue.Sub(singleValue, new(big.Int).Mul(big.NewInt(gas), feeCap))
	singleValue.Sub(singleValue, new(big.Int).SetUint64(128*price-1))
	if _, err := p.Submit(sign(0, feeCap, 3, singleValue)); !errors.Is(err, core.ErrInsufficientFunds) {
		t.Fatalf("single transaction over balance by one wei: %v", err)
	}
	suffix := sign(1, feeCap, 3, value)
	if _, err := p.Submit(suffix); err != nil {
		t.Fatal(err)
	}
	check(0, 1)
	if _, err := p.Submit(sign(0, feeCap, 3, big.NewInt(1))); !errors.Is(err, core.ErrInsufficientFunds) {
		t.Fatalf("one wei over cumulative balance: %v", err)
	}
	first := sign(0, feeCap, 3, new(big.Int))
	if _, err := p.Submit(first); err != nil {
		t.Fatal(err)
	}
	check(2, 0)
	// V1 fits exactly. A V2 retry keeps only nonce zero. Selecting it
	// must neither discard the suffix nor affect a subsequent V1 estimate.
	for _, tc := range []struct {
		stamp, units uint64
		count        int
	}{{activation - 1, 128, 2}, {activation, 129, 1}, {activation - 1, 128, 2}} {
		open, estimate, err := p.Estimate(t.Context(), n.InstalledView(), from, first, tc.stamp)
		if err != nil || open.ExecutionTime != tc.stamp || estimate.DAGasUsed != tc.units || estimate.DAGasPrice != price || estimate.DAFee.Uint64() != tc.units*price {
			t.Fatalf("incorrect DA estimate at %d: %+v %v", tc.stamp, estimate, err)
		}
		header, err := execution.NormalHeader(n.config, n.CurrentHeader(), protocol.ConsensusHeight(n.head.H), n.head.BlockID, tc.stamp, common.Address(n.native.Members[0].Beneficiary), n.native.Execution)
		if err != nil {
			t.Fatal(err)
		}
		selected, err := p.Select(n.head, header, protocol.MaxCandidateBytes)
		if err != nil || len(selected) != tc.count || !bytes.Equal(selected[0], first) {
			t.Fatalf("same parent T=%d: %d transactions: %v", tc.stamp, len(selected), err)
		}
	}
	check(2, 0)
	// Increase both caps and reduce value by the execution reservation delta.
	higher := new(big.Int).Mul(feeCap, big.NewInt(2))
	replacementValue := new(big.Int).Sub(value, new(big.Int).Mul(feeCap, big.NewInt(gas)))
	if _, err := p.Submit(sign(1, higher, 6, new(big.Int).Add(replacementValue, big.NewInt(1)))); !errors.Is(err, core.ErrInsufficientFunds) {
		t.Fatalf("replacement budget: %v", err)
	}
	if p.PooledTransaction(crypto.Keccak256Hash(suffix)) == nil {
		t.Fatal("lost old transaction after failed replacement")
	}
	replacement := sign(1, higher, 6, replacementValue)
	if _, err := p.Submit(replacement); err != nil {
		t.Fatal(err)
	}
	if p.PooledTransaction(crypto.Keccak256Hash(suffix)) != nil {
		t.Fatal("old transaction survived replacement")
	}
	check(2, 0)
	// The same pending nonce becomes ineligible when the next base fee exceeds its fee cap.
	o, err := n.open(n.head.Time+1, 1)
	if err != nil {
		t.Fatal(err)
	}
	header, err := execution.NormalHeader(n.config, n.CurrentHeader(), protocol.ConsensusHeight(n.head.H), n.head.BlockID, o.ExecutionTime, common.Address(n.native.Members[0].Beneficiary), n.native.Execution)
	if err != nil {
		t.Fatal(err)
	}
	header.BaseFee = new(big.Int).Add(feeCap, big.NewInt(1))
	underpriced, err := p.Select(o.Parent, header, o.MaxCandidateBytes)
	if err != nil || len(underpriced) != 0 {
		t.Fatalf("selected %d underpriced transactions: %v", len(underpriced), err)
	}
	change := func(next uint64, parentPending hexutil.Uint64) {
		prev := n.daPrice()
		n.runtime.coordinator.Lock()
		defer n.runtime.coordinator.Unlock()
		n.afterSync = func(stage string) {
			if stage != "consensus" {
				return
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var got hexutil.Uint64
			if err := client.CallContext(ctx, &got, "eth_getTransactionCount", from, "pending"); err != nil || got != parentPending {
				t.Fatalf("pending during install: %d, want previous parent nonce %d (%v)", got, parentPending, err)
			}
		}
		defer func() { n.afterSync = nil }()
		raw := f.tx(4, n.frozen.Hub, 0, "proposeDAPricing", hubDAPricing{1, 1, 1, next, next})
		f.normal(raw)
		rc, err := metisrpc.ReadReceipt(t.Context(), n.ExecutionChain(), crypto.Keccak256Hash(raw))
		if err != nil || rc == nil || uint64(rc.DAGasPrice) != prev || n.daPrice() != next {
			t.Fatalf("frozen price: %+v %v", rc, err)
		}
		var quote protocol.DAFeeConfig
		if err := client.CallContext(t.Context(), &quote, "metis_getDAFeeConfig", hexutil.Uint64(n.head.H)); err != nil {
			t.Fatal(err)
		}
		if quote.Charged == nil || quote.Charged.PriceWei == nil || *quote.Charged.PriceWei != prev || quote.Charged.Source.Head.H+1 != n.head.H || quote.Source.Head != n.head || quote.PriceWei == nil || *quote.PriceWei != next || quote.Parameters.Minimum != next {
			t.Fatal("RPC mixed charged and successor configuration", quote)
		}

	}
	change(price+1, 2)
	check(1, 1)
	change(price, 1)
	check(2, 0)
	parent := n.head
	f.outcome(protocol.NoReveal, 1, f.other)
	check(2, 0)
	if _, ok := p.PooledTransactionAt(crypto.Keccak256Hash(first), n.head); !ok || n.head.H != parent.H+1 || n.head.ExecutionHash != parent.ExecutionHash {
		t.Fatal("pool did not observe CL-only installation")
	}
	var inherited protocol.DAFeeConfig
	if err := client.CallContext(t.Context(), &inherited, "metis_getDAFeeConfig"); err != nil || inherited.Charged != nil || inherited.PriceWei == nil || *inherited.PriceWei != price || inherited.Source.Head != n.head {
		t.Fatal("consensus-only height reported an execution charge", inherited, err)
	}

	next, err := n.open(n.head.Time+1, 1)
	if err != nil {
		t.Fatal(err)
	}
	txs, err := n.Transactions(p, next, 0)
	if err != nil || len(txs) != 2 || !bytes.Equal(txs[1], replacement) {
		t.Fatal("replacement missing after CL-only install", err)
	}
	var nextNumber hexutil.Uint64
	if err := client.CallContext(t.Context(), &nextNumber, "eth_blockNumber"); err != nil {
		t.Fatal(err)
	}
	if uint64(nextNumber) != parent.E {
		t.Fatal("CL-only height leaked as execution block number")
	}
	var nativeHead protocol.Head
	if err := client.CallContext(t.Context(), &nativeHead, "metis_getCommonHead"); err != nil || nativeHead != n.Head() || nativeHead.H != parent.H+1 || nativeHead.ExecutionHash != parent.ExecutionHash {
		t.Fatalf("CL-only native head: %+v, %v", nativeHead, err)
	}
	var byHash, latest json.RawMessage
	for _, query := range []struct {
		ref    map[string]string
		result *json.RawMessage
	}{
		{map[string]string{"blockHash": parent.ExecutionHash.Hex()}, &byHash},
		{map[string]string{"fromBlock": "latest", "toBlock": "latest"}, &latest},
	} {
		if err := client.CallContext(t.Context(), query.result, "eth_getLogs", query.ref); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(byHash, latest) {
		t.Fatal("CL-only changed visible execution logs")
	}
	unknown := rpc.BlockNumber(parent.E + 1)
	var block map[string]json.RawMessage
	err = client.CallContext(t.Context(), &block, "eth_getBlockByNumber", unknown, false)
	if err != nil || block != nil {
		t.Fatal("exposed future execution block", err)
	}
}

func checkPoolBidRetry(t *testing.T, n *Node, clock consensus.Clock, validator, sequencer *rolesigner.Signer, filled *txpool.Pool) {
	t.Helper()
	o, sig, err := n.auction().SignOpen(t.Context(), clock, validator, protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	invalid := o
	invalid.MaxCandidateBytes--
	if _, err := n.Transactions(nil, invalid, 0); err == nil || err.Error() != "Open differs from parent byte limit" {
		t.Fatalf("invalid Open reached transaction selection: %v", err)
	}
	prices := consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{EmptyGwei: 3, FundedGwei: 4}}
	original, err := n.BuildPoolBid(t.Context(), clock, sequencer, filled, o, sig, 0, prices)
	if err != nil || original.Bid.Amount != prices.Fixed.FundedGwei {
		t.Fatalf("funded bid: %v", err)
	}
	empty, err := txpool.New(n.InstalledView, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = empty.Close() }()
	repeated, err := n.BuildPoolBid(t.Context(), clock, sequencer, empty, o, sig, 0, consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{EmptyGwei: 1, FundedGwei: 2}})
	if err != nil || !reflect.DeepEqual(repeated, original) {
		t.Fatalf("changed signed bid after pool loss: %v", err)
	}
	// A second revision of the same Open supersedes the first on recovery.
	record := protocol.AuctionRecord{Open: o, OpenSignature: sig}
	prices.Fixed.FundedGwei++
	txs, err := n.Transactions(filled, o, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = n.auction().SignBid(t.Context(), clock, sequencer, &record, 0, protocol.Quote{BidGwei: prices.Fixed.FundedGwei, Transactions: txs})
	raised := record.Winner
	if err != nil || raised.Bid.Amount != prices.Fixed.FundedGwei {
		t.Fatalf("raised bid: %v", err)
	}
	recovered, err := n.BuildPoolBid(t.Context(), clock, sequencer, empty, o, sig, 0, prices)
	if err != nil || !reflect.DeepEqual(recovered, raised) {
		t.Fatalf("did not recover highest reserved revision: %v", err)
	}

}

// An EL install can have durable rows before the joint head is published.
func TestCommonHeadRPCVisibility(t *testing.T) {
	t.Parallel()

	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	defer func() { _ = n.Close() }()
	p, err := txpool.New(n.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	server, err := metisrpc.NewServer(n.InstalledView, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	client := rpc.DialInProc(server)
	defer client.Close()
	records := n.InstalledView().Records
	nextHeight := records.Head().H + 1
	for _, key := range [][]byte{storage.CommitKey(nextHeight), storage.WitnessKey(nextHeight)} {
		if err := n.cl.Put(key, []byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := records.BlockIDAt(nextHeight); err == nil {
		t.Fatal("unpublished consensus block ID visible")
	}
	if has, err := records.HasWitness(nextHeight); err != nil || has {
		t.Fatalf("unpublished witness visible: %v, %v", has, err)
	}
	staged := types.CopyHeader(n.CurrentHeader())
	staged.Number = new(big.Int).Add(staged.Number, big.NewInt(1))
	staged.Root = common.HexToHash("0xbad")
	staged.BlockAccessListHash = &types.EmptyBlockAccessListHash
	var stagedTx types.Transaction
	if err := stagedTx.UnmarshalBinary(workload(t, n).Transactions[0]); err != nil {
		t.Fatal(err)
	}
	block := types.NewBlockWithHeader(staged).WithBody(types.Body{Transactions: types.Transactions{&stagedTx}})
	staged.TxHash = types.DeriveSha(block.Transactions(), trie.NewStackTrie(nil))
	block = types.NewBlockWithHeader(staged).WithBody(*block.Body())
	rawdb.WriteBlock(n.el, block)
	rawdb.WriteTxLookupEntriesByBlock(n.el, block)
	rawdb.WriteCanonicalHash(n.el, block.Hash(), block.NumberU64())
	pinned := n.InstalledView()
	if b := pinned.ExecutionChain().GetBlock(block.Hash(), block.NumberU64()); b != nil {
		t.Fatal("unpublished block visible through pinned chain")
	}
	if _, err := pinned.ExecutionChain().StateAt(n.CurrentHeader().Root, block.Number(), block.Time()); err == nil {
		t.Fatal("state query accepted an unpublished height")
	}
	if _, err := pinned.VaultFlows(block.Header()); err == nil {
		t.Fatal("unpublished vault flows visible")
	}
	_, native, err := pinned.NativeStateAt(pinned.Head().H)
	if err != nil {
		t.Fatal(err)
	}
	delete(native.Members, 1)
	_, ledger, err := pinned.LedgerStateAt(t.Context(), pinned.Head().H)
	if err != nil || len(ledger.Members) != len(native.Members)+1 {
		t.Fatal("native state query shared the installed member map", err)
	}
	ref := rpc.BlockNumberOrHashWithHash(block.Hash(), true)
	var got map[string]json.RawMessage
	err = client.CallContext(t.Context(), &got, "eth_getBlockByHash", block.Hash(), true)
	if err != nil || got != nil {
		t.Fatalf("staged block visible: %v %v", got, err)
	}
	for _, method := range []string{"eth_getTransactionByHash", "eth_getTransactionReceipt", "eth_getRawTransactionByHash"} {
		var result json.RawMessage
		if err := client.CallContext(t.Context(), &result, method, stagedTx.Hash()); err != nil || string(result) != "null" {
			t.Fatalf("%s exposed staged transaction: %s (%v)", method, result, err)
		}
	}
	var balance hexutil.Big
	if err := client.CallContext(t.Context(), &balance, "eth_getBalance", n.frozen.OperationsVault, ref); err == nil {
		t.Fatal("staged state visible")
	}
	var logs []*types.Log
	logFilter := map[string]common.Hash{"blockHash": block.Hash()}
	if err := client.CallContext(t.Context(), &logs, "eth_getLogs", logFilter); err == nil || !strings.Contains(err.Error(), "unknown execution block") {
		t.Fatalf("staged log lookup: %v", err)
	}
	var trace json.RawMessage
	if err := client.CallContext(t.Context(), &trace, "debug_traceBlockByHash", block.Hash()); err == nil || !strings.Contains(err.Error(), "unknown execution block") {
		t.Fatalf("staged block trace lookup: %v", err)
	}
	// Publish the test head while leaving its trie absent.
	n.head.E = block.NumberU64()
	n.head.ExecutionHash = block.Hash()
	n.head.ExecutionRoot = staged.Root
	if err := n.publishInstalledView(); err != nil {
		t.Fatal(err)
	}
	if err := client.CallContext(t.Context(), &logs, "eth_getLogs", logFilter); err == nil || !strings.Contains(err.Error(), "receipts unavailable") {
		t.Fatalf("missing installed receipts: %v", err)
	}
	if err := client.CallContext(t.Context(), &trace, "debug_traceBlockByHash", block.Hash()); err == nil || !strings.Contains(err.Error(), "receipts unavailable") {
		t.Fatalf("missing installed trace receipts: %v", err)
	}
	err = client.CallContext(t.Context(), &got, "eth_getBlockByNumber", "latest", false)
	if err != nil || got == nil {
		t.Fatal("missing installed header", err)
	}
	if err := client.CallContext(t.Context(), &balance, "eth_getBalance", n.frozen.OperationsVault, ref); err == nil {
		t.Fatal("absent state returned a zero balance")
	}
	rawdb.DeleteBody(n.el, block.Hash(), block.NumberU64())
	orphan := types.CopyHeader(staged)
	orphan.Extra = []byte("noncanonical")
	rawdb.WriteHeader(n.el, orphan)
	rawdb.WriteAccessListRLP(n.el, orphan.Hash(), block.NumberU64(), rlp.EmptyList)
	for _, method := range []string{getBlockAccessListRPC, getBlockAccessListRawRPC} {
		var result json.RawMessage
		for _, ref := range []any{"earliest", "pending", block.Hash(), common.Hash{},
			orphan.Hash(), rpc.BlockNumberOrHashWithHash(orphan.Hash(), false), rpc.BlockNumberOrHashWithHash(orphan.Hash(), true)} {
			if err := client.CallContext(t.Context(), &result, method, ref); err != nil || string(result) != "null" {
				t.Fatalf("%s %v returned %s: %v", method, ref, result, err)
			}
		}
		for _, tag := range []string{"safe", "finalized"} {
			if err := client.CallContext(t.Context(), &result, method, tag); err == nil || !strings.Contains(err.Error(), tag+" execution anchor not reached") {
				t.Fatalf("%s %s: %v", method, tag, err)
			}
		}
	}
	// BAL reads need neither the block body nor the state trie.
	rawdb.WriteAccessListRLP(n.el, block.Hash(), block.NumberU64(), rlp.EmptyList)
	for _, query := range []struct{ method, want string }{
		{getBlockAccessListRPC, `[]`},
		{getBlockAccessListRawRPC, `"0xc0"`},
	} {
		for _, ref := range []rpc.BlockNumberOrHash{ref, rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(block.NumberU64()))} {
			var result json.RawMessage
			if err := client.CallContext(t.Context(), &result, query.method, ref); err != nil || string(result) != query.want {
				t.Fatalf("%s %v empty BAL returned %s: %v", query.method, ref, result, err)
			}
		}
	}
	for _, method := range []string{"eth_getTransactionByHash", "eth_getTransactionReceipt", "eth_getRawTransactionByHash"} {
		var result json.RawMessage
		if err := client.CallContext(t.Context(), &result, method, stagedTx.Hash()); err == nil || !strings.Contains(err.Error(), "indexed transaction unavailable") {
			t.Fatalf("%s lost published lookup: %s, %v", method, result, err)
		}
	}
	rawdb.DeleteHeader(n.el, block.Hash(), block.NumberU64())
	rawdb.WriteHeaderNumber(n.el, block.Hash(), block.NumberU64())
	for _, method := range []string{getBlockAccessListRPC, getBlockAccessListRawRPC} {
		for _, ref := range []string{hexutil.EncodeUint64(block.NumberU64()), block.Hash().Hex()} {
			var result json.RawMessage
			if err := client.CallContext(t.Context(), &result, method, ref); err == nil || err.Error() != "execution header unavailable" {
				t.Fatalf("%s %s lost the unavailable-header error: %v", method, ref, err)
			}
		}
	}
	for _, q := range []struct{ method, ref string }{
		{"eth_getBlockByNumber", "latest"}, {"eth_getBlockByHash", block.Hash().Hex()},
	} {
		if err := client.CallContext(t.Context(), &got, q.method, q.ref, false); err == nil || !strings.Contains(err.Error(), "execution header unavailable") {
			t.Fatalf("%s lost installed header: %v", q.method, err)
		}
	}

}

func TestPoolBidCandidateLimits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		count, want int
		gas         uint64
		targetBytes int
	}{
		{"transaction count", 4097, 4096, 50_000, 0},
		{"exact with reveal", 9, 9, 9_000_000, protocol.MinCandidateBytes},
		{"one over with reveal", 9, 8, 9_000_000, protocol.MinCandidateBytes + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRequestNodes(t, testgenesis.Approved(t))
			input := protocol.Quote{BidGwei: 1}
			if uint64(tc.count)*tc.gas > f.n.CurrentHeader().GasLimit {
				// At 64 gas per calldata byte the development gas limit binds
				// before 1 MiB. Give both test nodes the same larger Genesis limit.
				for _, n := range []*Node{f.n, f.replica} {
					genesis := n.CurrentHeader()
					genesis.GasLimit = uint64(tc.count) * tc.gas
					n.native.Execution.TargetGasLimit = genesis.GasLimit
					if err := n.native.RestoreCommitments(); err != nil {
						t.Fatal(err)
					}
					n.head.ConsensusRoot = common.Hash(n.native.Tree.Root())
					rawdb.WriteHeader(n.el, genesis)
					n.head.ExecutionHash = genesis.Hash()
					rawdb.WriteCanonicalHash(n.el, n.head.ExecutionHash, n.head.E)
					if err := n.publishInstalledView(); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.targetBytes != 0 {
				next := sequencerSigner(t, t.TempDir(), 9)
				defer func() { _ = next.Close() }()
				f.normal(f.tx(3, f.n.frozen.Hub, 0, "setSequencerKey", uint64(0), f.revealPayment(3, f.keyID(next.PublicKey()))))
				reveal := f.reveal(1, fixtureFor(next).key)
				if added, err := f.admitKeyReveal(reveal); err != nil || !added {
					t.Fatalf("queue reveal: %v", err)
				}
				input.KeyReveals, _ = revealInputs(t, f.n.image.NetworkInstanceID(), []revealFixture{reveal})
			}
			pool, err := txpool.New(f.n.InstalledView, new(uint64(0)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pool.Close() }()
			if uint64(tc.count)*tc.gas > f.n.CurrentHeader().GasLimit {
				t.Fatal("gas would limit selection")
			}
			to := common.HexToAddress("0xb001")
			size, err := protocol.SizeSSZ(&input.CandidateInput)
			if err != nil {
				t.Fatal(err)
			}
			for i := range tc.count {
				nonce := f.nonce[3] + uint64(i)
				var data []byte
				if tc.targetBytes != 0 {
					// Split the payload below geth's per-transaction size cap.
					data = make([]byte, 116_000)
				}
				raw := f.resourceTx(nonce, tc.gas, &to, data)
				if tc.targetBytes != 0 && i == tc.count-1 {
					// Include the SSZ transaction offset and the signed envelope.
					padding := tc.targetBytes - size - 4 - (len(raw) - len(data))
					raw = f.resourceTx(nonce, tc.gas, &to, make([]byte, padding))
				}
				if _, err := pool.Submit(raw); err != nil {
					t.Fatalf("transaction %d: %v", i, err)
				}
				size += 4 + len(raw)
				input.Transactions = append(input.Transactions, raw)
			}
			if tc.targetBytes != 0 && size != tc.targetBytes || tc.targetBytes == 0 && size >= protocol.MinCandidateBytes {
				t.Fatalf("unexpected input size %d", size)
			}
			if _, ready, _, err := pool.PendingAccount(fixtureAddress(f.other)); err != nil || len(ready) != tc.count {
				t.Fatalf("ready transactions %d: %v", len(ready), err)
			}
			o, sig, err := f.n.auction().SignOpen(t.Context(), &f.clock, f.val, protocol.FirstAttempt)
			if err != nil {
				t.Fatal(err)
			}
			bid, err := f.n.BuildPoolBid(t.Context(), &f.clock, f.seq, pool, o, sig, 0, consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{EmptyGwei: 1, FundedGwei: 1}})
			if err != nil {
				t.Fatal(err)
			}
			input.Transactions = input.Transactions[:tc.want]
			expected, err := protocol.MarshalSSZ(&input.CandidateInput)
			if err != nil {
				t.Fatal(err)
			}
			if bid.Descriptor != protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, expected) {
				t.Fatalf("bid commits to %d bytes, want %d with %d transactions", bid.Descriptor.OriginalByteLength, len(expected), tc.want)
			}
			if err := f.n.round().Admit(&protocol.Record{Open: o, Winner: bid}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAmsterdamTransactionGasLimit(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	h := f.n.CurrentHeader()
	h.GasLimit = 5_000_000_000
	h.BaseFee = big.NewInt(1) // Keep the full gas reservation affordable.
	f.installResourceParent(h)
	pool, err := txpool.New(f.n.InstalledView, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	o, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	to := fixtureAddress(f.seq)
	for _, gas := range []uint64{1 << 32, 1<<32 - 1} {
		tx, err := types.SignNewTx(fixtureFor(f.other).key, types.LatestSigner(f.n.config), &types.LegacyTx{To: &to, Gas: gas, GasPrice: big.NewInt(2)})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		_, admission := pool.Submit(raw)
		input := protocol.Quote{BidGwei: 2, Transactions: [][]byte{raw}}
		_, executionErr := f.n.PreExecuteNormal(t.Context(), &o, 0, &input)
		if gas == 1<<32 {
			if !errors.Is(admission, core.ErrGasLimitReached) || !errors.Is(executionErr, core.ErrGasLimitTooHigh) {
				t.Fatalf("above total gas cap: admission %v, execution %v", admission, executionErr)
			}
		} else if admission != nil || executionErr != nil {
			t.Fatalf("at total gas cap: admission %v, execution %v", admission, executionErr)
		}
	}
	var estimate hexutil.Uint64
	args := map[string]string{"to": to.Hex()}
	if err := f.rpcClient().CallContext(t.Context(), &estimate, "eth_estimateGas", args); err != nil || estimate == 0 || estimate >= 1<<32 {
		t.Fatal("uncapped default estimate", estimate, err)
	}
}

func TestExecutionGasProjection(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	// Revert unless both GASLIMIT and COINBASE match the calldata words.
	init := common.FromHex("0x6018600a5f3960185ff3455f35144160203514166010575f5ffd5b415f5260205ff3")
	probe := func(gas int64, beneficiary common.Address) []byte {
		return append(common.LeftPadBytes(big.NewInt(gas).Bytes(), 32), common.LeftPadBytes(beneficiary.Bytes(), 32)...)
	}
	latest := common.Address(f.n.native.Members[0].Beneficiary)
	member := common.Address(f.n.native.Members[1].Beneficiary)
	if latest == member {
		t.Fatal("probe needs two distinct beneficiaries")
	}
	addr := crypto.CreateAddress(fixtureAddress(f.other), 0)
	f.normal(f.resourceTx(0, 1_000_000, nil, init), f.resourceTx(1, 60_000, &addr, probe(60_000_000, latest)))
	f.nonce[3] = 2
	f.normal(f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, ""), f.tx(4, f.n.frozen.Hub, 0, "proposeExecutionLimits", hubExecutionLimits{TargetGasLimit: 90_000_000}))
	client := f.rpcClient()
	args := func(gas int64) map[string]string {
		return map[string]string{"to": addr.Hex(), "data": hexutil.Encode(probe(gas, latest))}
	}
	for _, tc := range []struct {
		ref  string
		want int64
	}{{"", 60_058_592}, {"latest", 60_000_000}, {"0x1", 60_000_000}} {
		for _, gas := range []int64{60_000_000, 60_058_592} {
			var estimate hexutil.Uint64
			var err error
			if tc.ref == "" {
				err = client.CallContext(t.Context(), &estimate, "eth_estimateGas", args(gas))
			} else {
				err = client.CallContext(t.Context(), &estimate, "eth_estimateGas", args(gas), tc.ref)
			}
			if (err == nil) != (gas == tc.want) || estimate > 60_000_000 {
				t.Fatalf("ref %q gas %d estimate %d: %v", tc.ref, gas, estimate, err)
			}
		}
	}
	var result hexutil.Bytes
	if err := client.CallContext(t.Context(), &result, "eth_call", args(60_000_000)); err != nil || len(result) != 32 || common.BytesToAddress(result) != f.n.CurrentHeader().Coinbase {
		t.Fatal("call environment", result, err)
	}
	pool, err := txpool.New(f.n.InstalledView, new(uint64(1)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	for _, tc := range []struct {
		gas   int64
		payee common.Address
		valid bool
	}{{60_058_592, member, true}, {60_058_592, latest, false}, {60_000_000, member, false}} {
		raw := f.resourceTx(3, 60_000, &addr, probe(tc.gas, tc.payee))
		_, _, err := pool.Estimate(t.Context(), f.n.InstalledView(), fixtureAddress(f.other), raw, f.clock.Now())
		if (err == nil) != tc.valid || !tc.valid && !errors.Is(err, vm.ErrExecutionReverted) {
			t.Fatal("wrong sequencer simulation environment", tc, err)
		}
	}
	raw := f.resourceTx(3, 60_050_000, &addr, nil)
	if _, _, err := pool.Estimate(t.Context(), f.n.InstalledView(), fixtureAddress(f.other), raw, f.clock.Now()); !errors.Is(err, core.ErrGasLimitReached) {
		t.Fatal("estimated a signed envelope above admission", err)
	}
	if _, err = pool.Submit(raw); err == nil {
		t.Fatal("admitted above current gas limit")
	}
	f.normal()
	if _, err = pool.Submit(raw); err != nil {
		t.Fatal("admission did not advance", err)
	}
}

func TestAdaptiveBidRecovery(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	pool, err := txpool.New(f.n.InstalledView, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	dir := t.TempDir()
	seq := sequencerSigner(t, dir, 2)
	t.Cleanup(func() {
		if err := seq.Close(); err != nil {
			t.Error(err)
		}
	})
	for i := range 2 {
		if i == 1 {
			to := fixtureAddress(f.seq)
			tx, err := types.SignNewTx(fixtureFor(f.other).key, types.LatestSigner(f.n.config), &types.DynamicFeeTx{ChainID: f.n.config.ChainID, To: &to, Gas: 50_000, GasFeeCap: big.NewInt(2_000_000_000), GasTipCap: big.NewInt(1_000_000)})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = pool.Admit(tx); err != nil {
				t.Fatal(err)
			}
		}
		o, sig, err := f.n.auction().SignOpen(t.Context(), &f.clock, f.val, protocol.FirstAttempt)
		if err != nil {
			t.Fatal(err)
		}
		bid, err := f.n.BuildPoolBid(t.Context(), &f.clock, seq, pool, o, sig, 0, consensus.DefaultPoolBidPrices())
		if err != nil || (bid.Bid.Amount == 0) != (i == 0) {
			t.Fatal("adaptive quote", bid.Bid.Amount, err)
		}
		if err := seq.Close(); err != nil {
			t.Fatal(err)
		}
		seq = sequencerSigner(t, dir, 2)
		recovered, err := f.n.BuildPoolBid(t.Context(), &f.clock, seq, nil, o, sig, 0, consensus.PoolBidPrices{Mode: "invalid"})
		if err != nil || !reflect.DeepEqual(bid, recovered) {
			t.Fatal("repriced signed input", err)
		}
		f.block(consensus.Offer{Signer: seq, Index: 0, Input: protocol.Quote{BidGwei: bid.Bid.Amount}})
		if f.replica.Head().ExecutionHash != bid.Bid.ExecutionHash {
			t.Fatal("replay differs from priced candidate")
		}
	}
}

func TestPoolAccountPriority(t *testing.T) {
	f := newRequestHistory(t, testgenesis.Approved(t))
	to := fixtureAddress(f.seq)
	f.normal(f.tx(3, to, 300_000_000, ""))
	signer := types.LatestSigner(f.n.config)
	pool, err := txpool.New(f.n.InstalledView, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	add := func(s *rolesigner.Signer, nonce uint64, tip int64, gas uint64) []byte {
		tx, err := types.SignNewTx(fixtureFor(s).key, signer, &types.DynamicFeeTx{ChainID: f.n.config.ChainID, Nonce: nonce, To: &to, Gas: gas, GasFeeCap: big.NewInt(2_000_000_000), GasTipCap: big.NewInt(tip)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Admit(tx); err != nil {
			t.Fatal(err)
		}
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	a1 := add(f.other, 1, 5, 50_000)
	a2 := add(f.other, 2, 20, 50_000)
	b1 := add(f.seq, 0, 10, 50_000)
	o, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := f.n.Transactions(pool, o, 0)
	if err != nil || !reflect.DeepEqual(selected, [][]byte{b1, a1, a2}) {
		t.Fatal("nonces or effective tip order", err)
	}
	// A's highest tip is too large for the remaining gas. B's lower tip still fits.
	a3 := add(f.other, 3, 30, 59_900_000)
	b2 := add(f.seq, 1, 1, 50_000)
	selected, err = f.n.Transactions(pool, o, 0)
	if err != nil || !reflect.DeepEqual(selected, [][]byte{b1, a1, a2, b2}) {
		t.Fatal("blocked account stopped selection", err)
	}
	// A legal proposer can use a different order and exceed the declared-gas sum.
	f.normal(a1, a2, b1, b2, a3)
	if f.n.CurrentHeader().GasUsed >= 60_000_000 {
		t.Fatal("unexpected charge for unused gas")
	}
}
