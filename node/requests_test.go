package node

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
	"github.com/pk910/dynamic-ssz/sszutils"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/prover"
	metisrpc "github.com/metisl2/metis/rpc"
	rolesigner "github.com/metisl2/metis/signer"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

type requestStep struct {
	UnusedMemberWitness    hexutil.Bytes                  `json:",omitempty"`
	KeyRevealObservation   *keyRevealObservation          `json:",omitempty"`
	AuthStatementRoots     []common.Hash                  `json:",omitempty"`
	Interval               *execution.TransactionInterval `json:",omitempty"`
	RequiredNode           *common.Hash                   `json:",omitempty"`
	Witness                hexutil.Bytes                  `json:",omitempty"`
	RetiredResultSignature hexutil.Bytes                  `json:",omitempty"`
	RetiredBidSignature    hexutil.Bytes                  `json:",omitempty"`
	FalseNormal            hexutil.Bytes                  `json:",omitempty"`
	WrongPayoutHeader      hexutil.Bytes                  `json:",omitempty"`
	CandidateHeader        hexutil.Bytes                  `json:",omitempty"`
	CandidateRequests      []hexutil.Bytes                `json:",omitzero"`
	FalseKeyRevealPenalty  hexutil.Bytes                  `json:",omitempty"`
	WrongKeyRevealFault    hexutil.Bytes                  `json:",omitempty"`
	Record, Header         hexutil.Bytes
	Requests               []hexutil.Bytes
	Withdrawals            types.Withdrawals
	AccessList             hexutil.Bytes   `json:",omitempty"`
	Receipts               []hexutil.Bytes `json:",omitempty"`
}
type requestHistory struct {
	publish         func(protocol.PublicAuction)
	Manifest        *genesis.Manifest
	steps           []requestStep
	t               *testing.T
	n, replica      *Node
	val, seq, other *rolesigner.Signer
	clock           testClock
	hub, escrow     abi.ABI
	nonce           map[byte]uint64
}

func newRequestHistory(t *testing.T, img *genesis.Image) *requestHistory {
	t.Helper()
	f := newRequestNodes(t, img)
	t.Cleanup(f.vector)
	return f
}

func newRequestNodes(t *testing.T, img *genesis.Image) *requestHistory {
	t.Helper()
	f := &requestHistory{t: t, n: installed(t, t.TempDir(), img), replica: installed(t, t.TempDir(), img), val: signerWithSource(t, t.TempDir(), 1, true, img.Schedule), seq: signerWithSource(t, t.TempDir(), 2, false, img.Schedule), other: signerWithSource(t, t.TempDir(), 3, false, img.Schedule), nonce: map[byte]uint64{}}
	f.clock = testClock(f.n.head.Time)
	for _, closer := range []interface{ Close() error }{f.n, f.replica, f.val, f.seq, f.other} {
		t.Cleanup(func() {
			if err := closer.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	f.hub = fixtureContractABI(t, "L2RequestHub")
	f.escrow = fixtureContractABI(t, "L2DepositEscrow")
	return f
}

func fixtureContractABI(t *testing.T, name string) abi.ABI {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("../contracts/out", name+".sol", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var art struct{ ABI json.RawMessage }
	if err = json.Unmarshal(data, &art); err != nil {
		t.Fatal(err)
	}
	contract, err := abi.JSON(bytes.NewReader(art.ABI))
	if err != nil {
		t.Fatal(err)
	}
	return contract
}

func (f *requestHistory) vector() {
	if f.t.Failed() {
		return
	}
	name := f.t.Name() + ".json"
	if f.t.Name() == "TestMaximumCountPenalty" {
		name += ".gz"
	}
	f.writeVector(name)
}
func (f *requestHistory) writeVector(name string) {
	if f.t.Failed() {
		return
	}
	data, err := json.Marshal(struct {
		Manifest         *genesis.Manifest `json:",omitempty"`
		Genesis          genesis.Commitments
		Steps            []requestStep
		ExecutionGenesis uint64 `json:",omitempty"`
	}{f.Manifest, f.n.image.Commitments, f.steps, f.n.image.Execution.Number})
	if err != nil {
		f.t.Fatal(err)
	}
	checkVector(f.t, "METIS_REQUEST_HISTORY_EXPORT", "requests", name, data)
}

func checkVector(t *testing.T, exportEnv, category, name string, data []byte) {
	t.Helper()
	if filepath.Ext(name) == ".json" {
		var formatted bytes.Buffer
		if err := json.Indent(&formatted, data, "", "  "); err != nil {
			t.Fatal(err)
		}
		formatted.WriteByte('\n')
		data = formatted.Bytes()
	}
	if dir := os.Getenv(exportEnv); dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if filepath.Ext(name) == ".gz" {
			var packed bytes.Buffer
			w := gzip.NewWriter(&packed)
			if _, err := w.Write(data); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			data = packed.Bytes()
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if !bytes.Equal(readVector(t, filepath.Join("../spec/testvectors", category, name)), data) {
		t.Fatalf("test vector %s differs", name)
	}
}

func readVector(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(path) == ".gz" {
		z, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		data, err = io.ReadAll(z)
		if err := errors.Join(err, z.Close()); err != nil {
			t.Fatal(err)
		}
	}
	return data
}

func (f *requestHistory) rpcClient() *rpc.Client {
	f.t.Helper()
	pool, err := txpool.New(f.replica.InstalledView, new(uint64(1)))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			f.t.Error(err)
		}
	})
	server, err := metisrpc.NewServer(f.replica.InstalledView, pool, &f.clock)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(server.Stop)
	client := rpc.DialInProc(server)
	f.t.Cleanup(client.Close)
	return client
}

// Tuple fields follow the typed Hub submission ABI, independently of the CL encoding.
type hubDAPricing struct {
	BlobWeight, ExecutionWeight, EthToMetisRate, MinPriceWei, MaxPriceWei uint64
}
type hubAuctionParameters struct {
	MinBondGwei, MaxBidGwei, SlashBPS, MaxBondGwei, MaxBondBoostBPS uint64
}
type hubRewardParameters struct {
	FixedRewardGwei, JailSeconds, WithdrawalDelaySeconds uint64
}
type hubExecutionLimits struct {
	TargetGasLimit, MaxTransactions, MaxCandidateBytes uint64
}
type hubKeyReveal struct {
	KeyID  [32]byte
	Refund common.Address
	TipWei *big.Int
}

func (f *requestHistory) revealPayment(payer byte, id protocol.Hash) hubKeyReveal {
	f.t.Helper()
	key, err := crypto.ToECDSA(common.Hash{31: payer}.Bytes())
	if err != nil {
		f.t.Fatal(err)
	}
	return hubKeyReveal{id, crypto.PubkeyToAddress(key.PublicKey), new(big.Int)}
}

func (f *requestHistory) tx(k byte, to common.Address, value uint64, method string, args ...any) []byte {
	f.t.Helper()
	wei := new(big.Int).Mul(new(big.Int).SetUint64(value), big.NewInt(params.GWei))
	switch method {
	case "createSequencer", "setSequencerKey", "appointValidator":
		wei.Add(wei, f.keyRevealCharge())
	}
	return f.txWei(k, to, wei, method, args...)
}

func (f *requestHistory) keyRevealCharge() *big.Int {
	word := f.el().GetState(f.n.frozen.Hub, common.Hash{31: execution.HubKeyRevealDAFeeSlot})
	return new(big.Int).SetBytes(word[:])
}

func (f *requestHistory) txWei(k byte, to common.Address, wei *big.Int, method string, args ...any) []byte {
	f.t.Helper()
	var data []byte
	var err error
	if method != "" {
		contract := f.hub
		if to == f.n.frozen.Escrow {
			contract = f.escrow
		}
		data, err = contract.Pack(method, args...)
		if err != nil {
			f.t.Fatal(err)
		}
	}
	return f.signedTxWei(k, to, wei, data)
}

func (f *requestHistory) signedTx(k byte, to common.Address, value uint64, data []byte) []byte {
	f.t.Helper()
	return f.signedTxWei(k, to, new(big.Int).Mul(new(big.Int).SetUint64(value), big.NewInt(params.GWei)), data)
}

func (f *requestHistory) signedTxWei(k byte, to common.Address, wei *big.Int, data []byte) []byte {
	return f.signedTxGas(k, to, wei, data, 8_000_000)
}
func (f *requestHistory) signedTxGas(k byte, to common.Address, wei *big.Int, data []byte, gas uint64) []byte {
	f.t.Helper()
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{k}, 32))
	if err != nil {
		f.t.Fatal(err)
	}
	signed, err := types.SignNewTx(key, types.LatestSigner(f.n.config), &types.DynamicFeeTx{ChainID: f.n.config.ChainID, Nonce: f.nonce[k], GasFeeCap: big.NewInt(2_000_000_000), GasTipCap: big.NewInt(1), Gas: gas, To: &to, Value: wei, Data: data})
	if err != nil {
		f.t.Fatal(err)
	}
	f.nonce[k]++
	raw, err := signed.MarshalBinary()
	if err != nil {
		f.t.Fatal(err)
	}
	return raw
}
func (f *requestHistory) block(offers ...consensus.Offer) {
	f.t.Helper()
	raw, err := f.n.ProduceBlock(f.t.Context(), &f.clock, f.val, Production{Offers: offers, OnPublicAuction: f.publish})
	if err != nil {
		if len(offers) == 1 && offers[0].Submit == nil {
			if open, e := f.n.open(f.clock.Now(), protocol.FirstAttempt); e == nil {
				_, e = f.n.PreExecuteNormal(f.t.Context(), &open, offers[0].Index, &offers[0].Input, offers[0].KeyRevealWitnesses...)
				f.t.Log("candidate", e)
			}
		}
		f.t.Fatal(err)
	}
	f.installRecord(raw)
}

func (f *requestHistory) installRecord(raw []byte) {
	f.t.Helper()
	if err := f.n.Import(f.t.Context(), raw); err != nil {
		f.t.Fatal(err)
	}
	history := f.n.History()
	input, err := history.Records().InstalledPublicReplay(history.Head().H)
	if err != nil {
		f.t.Fatal(err)
	}
	material, err := history.TransitionWitness(f.t.Context(), &input)
	w := material.Witness
	if err != nil {
		f.t.Fatal(err)
	}
	if (len(f.steps) == 3 || len(f.steps) == 4) && f.t.Name() == "TestFullPaymentPrefix" {
		var damaged consensus.Witness
		if err := rlp.DecodeBytes(w, &damaged); err != nil {
			f.t.Fatal(err)
		}
		first := requestAt(f.t, f.replica.native, 17)
		found := false
		for i := range damaged.Proof.Leaves {
			p := &damaged.Proof.Leaves[i]
			if bytes.HasPrefix(p.Data, first.ID[:]) {
				p.Data[0] ^= 1
				found = true
				break
			}
		}
		if !found {
			f.t.Fatal("expected principal preimage")
		}
		bad, err := rlp.EncodeToBytes(&damaged)
		if err != nil {
			f.t.Fatal(err)
		}
		if _, err = f.replica.VerifyWitness(f.t.Context(), raw, bad); err == nil || err.Error() != "invalid native ledger preimage" {
			f.t.Fatalf("altered maturity or FIFO principal witness: %v", err)
		}
	}
	verified, err := f.replica.VerifyWitness(f.t.Context(), raw, w)
	if err != nil || verified != f.n.head {
		f.t.Fatal("request witness", err)
	}
	if err = f.replica.Import(f.t.Context(), raw); err != nil || f.replica.head != f.n.head {
		f.t.Fatal("request replay", err)
	}
	// Repeat the exact signed record before observing the replica's settlement.
	f.replica.afterSync = func(stage string) { f.t.Fatalf("duplicate request record reached %s", stage) }
	if err := f.replica.Import(f.t.Context(), raw); err != nil || f.replica.head != verified {
		f.t.Fatal("duplicate request replay", err)
	}
	f.replica.afterSync = nil
	b := rawdb.ReadBlock(f.n.el, f.n.head.ExecutionHash, f.n.head.E)
	header, err := rlp.EncodeToBytes(b.Header())
	if err != nil {
		f.t.Fatal(err)
	}
	// Header and Requests in the vectors describe the installed head.
	// Only a NORMAL also uses them as execution input for this height.
	step := requestStep{Record: raw, Header: header, Withdrawals: b.Withdrawals(), Witness: w}
	var requests [][]byte
	if b.NumberU64() != f.n.image.Execution.Number {
		requests, err = f.n.readView().ExecutionRequests(b.Hash())
	}
	if err != nil {
		f.t.Fatal(err)
	}
	if types.CalcRequestsHash(requests) != *b.RequestsHash() {
		f.t.Fatal("installed EIP-7685 commitment")
	}
	switch o := material.Opening.(type) {
	case NormalOpening:
		if !bytes.Equal(o.Header, header) || len(o.BAL) == 0 || !slices.EqualFunc(o.Requests, requests, bytes.Equal) {
			f.t.Fatal("wrong installed NORMAL opening")
		}
	case PenaltyOpening:
		step.CandidateHeader = o.Header
		step.CandidateRequests = make([]hexutil.Bytes, len(o.Requests))
		for i, req := range o.Requests {
			step.CandidateRequests[i] = req
		}
	case nil:
		if input.Kind() == protocol.Normal {
			f.t.Fatal("missing NORMAL execution")
		}
	}
	for _, req := range requests {
		step.Requests = append(step.Requests, req)
	}
	if testing.Verbose() {
		size := 0
		for _, r := range requests {
			size += len(r)
		}
		f.t.Logf("H=%d E=%d withdrawals=%d requestBytes=%d witnessBytes=%d", f.n.head.H, f.n.head.E, len(step.Withdrawals), size, len(w))
	}
	f.steps = append(f.steps, step)

}

func (f *requestHistory) normal(txs ...[]byte) {
	f.block(consensus.Offer{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 1, Transactions: txs}})
}

func (f *requestHistory) el() *elstate.StateDB {
	f.t.Helper()
	db, err := elstate.New(f.replica.CurrentHeader().Root, f.replica.db)
	if err != nil {
		f.t.Fatal(err)
	}
	return db
}

func requestAt(t *testing.T, s *state.BidState, seq uint64) state.RequestRecord {
	t.Helper()
	r, ok := s.Request(seq)
	if !ok {
		t.Fatalf("missing request %d", seq)
	}
	return r
}

func (f *requestHistory) captureAccessList() {
	h := f.replica.Head()
	f.steps[len(f.steps)-1].AccessList = hexutil.Bytes(rawdb.ReadAccessListRLP(f.replica.el, h.ExecutionHash, h.E))
}

// Export the EL evidence for refunds, which do not appear in EIP-4895 withdrawals.
func (f *requestHistory) captureRefundExecution() {
	f.t.Helper()
	h := f.replica.Head()
	step := &f.steps[len(f.steps)-1]
	f.captureAccessList()
	receipts := rawdb.ReadReceipts(f.replica.el, h.ExecutionHash, h.E, f.replica.CurrentHeader().Time, f.replica.config)
	for _, receipt := range receipts {
		raw, err := receipt.MarshalBinary()
		if err != nil {
			f.t.Fatal(err)
		}
		step.Receipts = append(step.Receipts, raw)
	}
}

func (f *requestHistory) fundRewards(count int, amount, ownerGasGwei uint64) [][]byte {
	owner, err := crypto.ToECDSA(common.LeftPadBytes([]byte{5}, 32))
	if err != nil {
		f.t.Fatal(err)
	}
	txs := [][]byte{f.tx(3, crypto.PubkeyToAddress(owner.PublicKey), ownerGasGwei, ""), f.tx(3, f.n.frozen.Treasury, uint64(count)*amount, "")}
	data := append(crypto.Keccak256([]byte("fundRewardPool(uint64)"))[:4], common.BigToHash(new(big.Int).SetUint64(amount)).Bytes()...)
	for range count {
		txs = append(txs, f.signedTx(5, f.n.frozen.Treasury, 0, data))
	}
	return txs
}

func TestPrincipalWithdrawalIndices(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub := f.n.frozen.Hub
	f.normal(f.tx(3, common.Address(f.n.native.Members[1].Owner), 40_000_000, ""))
	expected := []types.Withdrawal{
		{Index: 0, Validator: 1, Address: common.HexToAddress("0xca01"), Amount: 11},
		{Index: 1, Validator: 0, Address: common.HexToAddress("0xca02"), Amount: 12},
		{Index: 2, Validator: 0, Address: common.HexToAddress("0xca03"), Amount: 13},
	}
	for i, w := range expected {
		f.clock += 5
		f.normal(f.tx([]byte{9, 3, 3}[i], hub, 0, "withdrawBond", w.Validator, w.Address, w.Amount))
	}
	f.clock += 5
	f.normal()
	f.normal()
	client := f.rpcClient()
	defer client.Close()
	for i, want := range expected {
		height := hexutil.Uint64(i + 4)
		var block struct {
			Withdrawals     types.Withdrawals
			WithdrawalsRoot common.Hash
		}
		if err := client.CallContext(t.Context(), &block, "eth_getBlockByNumber", height, false); err != nil || len(block.Withdrawals) != 1 || *block.Withdrawals[0] != want {
			t.Fatal(height, block, err)
		}
		// Each block has one entry at RLP(0), irrespective of its global index.
		root := func(w types.Withdrawal) common.Hash {
			data, err := rlp.EncodeToBytes(&w)
			if err != nil {
				t.Fatal(err)
			}
			tree := trie.NewStackTrie(nil)
			if err := tree.Update([]byte{0x80}, data); err != nil {
				t.Fatal(err)
			}
			return tree.Hash()
		}
		if block.WithdrawalsRoot != root(want) {
			t.Fatal("withdrawal root", height)
		}
		if i == 0 {
			want.Validator = 0 // Producer of H4, not the withdrawing member.
			if block.WithdrawalsRoot == root(want) {
				t.Fatal("producer substituted for withdrawing member")
			}
		}
	}
}

func TestNativePayments(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	recipient := common.HexToAddress("0xcafe")
	// The removed generic selector must reject both reserved revenue claim kinds.
	retired := func(kind byte) []byte {
		data := make([]byte, 4+4*32)
		copy(data[:4], crypto.Keccak256([]byte("request(uint8,uint64,address,uint64)")))
		data[35], data[len(data)-1] = kind, 1
		copy(data[4+3*32-common.AddressLength:], recipient[:])
		return f.signedTx(3, hub, 0, data)
	}
	f.normal(f.tx(3, hub, 100, "topUp", uint64(0)), f.tx(3, hub, 30, "topUpBid", uint64(0)), retired(3), retired(4))
	f.captureRefundExecution()
	if f.n.native.ConsumedSequence != 1 || f.n.native.Members[0].ActiveGwei != 21100 || !f.el().GetBalance(escrow).IsZero() {
		t.Fatal("topup admission, member slot or disabled kind")
	}
	txs := [][]byte{f.tx(3, hub, 30, "topUpBid", uint64(0)), f.tx(3, hub, 0, "withdrawBond", uint64(999), recipient, uint64(1))}
	f.normal(append(txs, f.fundRewards(1, 21, 80_000_000)...)...)
	if f.n.native.Custody.RewardPoolGwei != 51 || f.n.native.ConsumedSequence != 3 {
		t.Fatal("treasury funding", f.n.native.Custody, f.n.native.ConsumedSequence)
	}
	f.captureRefundExecution()
	f.normal(f.tx(3, hub, 0, "withdrawBond", uint64(0), recipient, uint64(1000)))
	readAtReservation := f.replica.InstalledView().LedgerStateAt
	acceptedAt := f.replica.CurrentHeader().Time
	if m := f.replica.native.Members[0]; m.BidBalanceGwei != 20027 || m.ActiveGwei != 20100 || m.PendingGwei != 1000 {
		t.Fatal(m)
	}
	f.clock += 5
	f.normal(f.tx(3, hub, 0, "withdrawBidBalance", uint64(0), recipient, uint64(10)))
	if len(f.steps[3].Withdrawals) != 0 {
		t.Fatal("maturity paid early")
	}
	f.clock += 5
	f.normal(f.tx(3, hub, 0, "withdrawBond", uint64(0), recipient, uint64(20101)))
	if requestAt(t, f.replica.native, 6).Status != state.Rejected {
		t.Fatal("excess principal")
	}
	f.normal()
	for i, want := range []uint64{1000, 10} {
		w := f.steps[i+4].Withdrawals
		if len(w) != 1 || *w[0] != (types.Withdrawal{Index: uint64(i), Validator: 0, Address: recipient, Amount: want}) || requestAt(t, f.replica.native, uint64(4+i)).Status != state.Paid {
			t.Fatal(w)
		}
	}
	if f.el().GetBalance(recipient).Uint64() != 1010*params.GWei || f.replica.native.Custody.UnpaidPrincipalGwei != 0 {
		t.Fatal("principal payment")
	}
	head, pinned, err := readAtReservation(t.Context(), 3)
	if err != nil || head.H != 3 || requestAt(t, &pinned, 4).Status != state.Reserved {
		t.Fatal("pinned ledger changed during installs", err)
	}
	if _, _, err := readAtReservation(t.Context(), 5); err == nil {
		t.Fatal("old ledger reader exposed later installation")
	}
	client := f.rpcClient()
	defer client.Close()
	for _, tc := range []struct {
		height, seq uint64
		status      uint8
	}{{2, 4, 0}, {3, 4, state.Reserved}, {4, 4, state.Reserved}, {5, 4, state.Paid}, {5, 6, state.Rejected}, {6, 5, state.Paid}} {
		var got *metisrpc.Request
		if err := client.CallContext(t.Context(), &got, "metis_getRequest", hexutil.Uint64(tc.seq), hexutil.Uint64(tc.height)); err != nil {
			t.Fatal(err)
		}
		if tc.status == 0 {
			if got != nil {
				t.Fatal("request visible before submission")
			}
			continue
		}
		if got == nil || got.Phase != "consumed" || got.Status != hexutil.Uint64(tc.status) || got.Head.H != tc.height || got.Recipient != recipient || got.Sequence != hexutil.Uint64(tc.seq) || got.Entity != 0 {
			t.Fatalf("historical request %+v", got)
		}
		if tc.seq == 4 && (got.AcceptedHeight != 3 || uint64(got.AcceptedTime) != acceptedAt || got.QueuePosition != 0) {
			t.Fatalf("historical principal acceptance %+v", got)
		}
		if tc.seq == 5 && (got.AcceptedHeight != 4 || got.QueuePosition != 1 || got.AmountGwei != 10) {
			t.Fatalf("historical bid withdrawal %+v", got)
		}
	}
	for i, amount := range []uint64{0, 1000, 1010} {
		number := hexutil.Uint64(4 + i)
		var balance hexutil.Big
		if err := client.CallContext(t.Context(), &balance, "eth_getBalance", recipient, number); err != nil || balance.ToInt().Cmp(new(big.Int).SetUint64(amount*params.GWei)) != 0 {
			t.Fatal("historical withdrawal balance", number, balance, err)
		}
		if i == 0 {
			continue
		}
		var block struct {
			Withdrawals []struct {
				ValidatorIndex string `json:"validatorIndex"`
			} `json:"withdrawals"`
		}
		if err := client.CallContext(t.Context(), &block, "eth_getBlockByNumber", number, false); err != nil || len(block.Withdrawals) != 1 || block.Withdrawals[0].ValidatorIndex != "0x0" {
			t.Fatal("member zero wire index", block, err)
		}
	}
	var result json.RawMessage
	if err := client.CallContext(t.Context(), &result, "metis_getBeneficiaryReward"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatal(err)
	}
	f.interruptInstall(f.n.image, nil)
}

func TestHubBacklogAcrossConsensusOnlyResults(t *testing.T) {
	t.Parallel()
	checkHubBacklog(t, newRequestHistory(t, testgenesis.Approved(t)))
}

func TestScheduledHubBacklog(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	start := img.Execution.Timestamp
	img.Schedule = upgradeSchedule(t, start, start+10, start+25)
	f := newRequestNodes(t, img)
	checkHubBacklog(t, f)
	var vector struct {
		Upgrades []protocol.ProtocolUpgrade
		Prefixes []common.Hash
		Rows     []json.RawMessage
		Heads    []protocol.Head
		Batches  []da.BatchManifest
	}
	vector.Upgrades = img.Schedule.Upgrades()
	type scheduledCarrier struct {
		Manifest, Stream hexutil.Bytes
		BatchID, Prefix  common.Hash
		Hashes           []common.Hash
	}
	var compact []scheduledCarrier
	store, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	parent := f.n.Records().GenesisHead()
	load := func(_ context.Context, h uint64) ([]byte, error) { return f.steps[h-1].Record, nil }
	for i, want := range []protocol.ProtocolVersion{1, 2, 3, 3, 3} {
		r, err := protocol.DecodeRecord(f.steps[i].Record)
		if err != nil || r.Open.ProtocolVersion != want || r.Header.ExecutionTime != r.Open.ExecutionTime {
			t.Fatalf("H%d want V%d: %v", i+1, want, err)
		}
		inputs, err := r.NativeReplay()
		if err != nil {
			t.Fatal(err)
		}
		var row bytes.Buffer
		if err := f.n.History().WriteTransition(t.Context(), &row, &inputs); err != nil {
			t.Fatal(err)
		}
		head, err := f.n.Records().InstalledHeadAt(r.Header.Height)
		if err != nil {
			t.Fatal(err)
		}
		vector.Rows = append(vector.Rows, row.Bytes())
		vector.Heads = append(vector.Heads, head)
	}
	for i, end := range []uint64{1, 2, 5} {
		prefix, err := prover.ScheduleCommitment(img.Schedule, protocol.ProtocolVersion(i+1))
		if err != nil {
			t.Fatal(err)
		}
		batch, err := da.SummarizeReplayRange(uint64(i+1), end, f.n.Records().InstalledPublicReplay, img.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		vector.Prefixes = append(vector.Prefixes, prefix)
		vector.Batches = append(vector.Batches, batch)
		p, err := store.Collect(t.Context(), parent, da.SettlementTarget{}, img.Schedule, da.CollectionPolicy{Opening: f.n.History().PublishedOpening, Anchor: f.n.History().PublicationAnchor, Through: 5, MaxWait: time.Minute}, load)
		if err != nil || p.Manifest.EndHeight != end || p.Manifest.CheckReplayCommitments(batch) != nil || len(p.BlobVersionedHashes) != 1 {
			t.Fatal("scheduled DA", end, err)
		}
		again, err := store.Collect(t.Context(), parent, da.SettlementTarget{}, img.Schedule, da.CollectionPolicy{Opening: f.n.History().PublishedOpening, Anchor: f.n.History().PublicationAnchor, Through: 5, MaxWait: time.Minute, Compress: true}, load)
		if err != nil || !reflect.DeepEqual(p, again) {
			t.Fatal("scheduled reuse", err)
		}
		blob, err := store.Blob(p.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		stream, err := da.Unpack([]kzg4844.Blob{blob}, int(p.Manifest.EncodedLength))
		if err != nil {
			t.Fatal(err)
		}
		abi, err := p.Manifest.ABIEncode()
		if err != nil {
			t.Fatal(err)
		}
		compact = append(compact, scheduledCarrier{abi, stream, p.ID, prefix, p.BlobVersionedHashes})
		parent = vector.Heads[end-1]
	}
	physical, err := json.Marshal(compact)
	if err != nil {
		t.Fatal(err)
	}
	checkVector(t, "METIS_COMPACT_EXPORT", "da", "scheduled.json", physical)
	data, err := json.Marshal(vector)
	if err != nil {
		t.Fatal(err)
	}
	checkVector(t, "METIS_EXECUTION_VECTOR_EXPORT", "execution-parameters", "scheduled-backlog.json.gz", data)
}

func checkHubBacklog(t *testing.T, f *requestHistory) {
	img := f.n.image
	f.normal(f.fundRewards(17, 1, 80_000_000)...)
	f.captureAccessList()
	hub := f.n.frozen.Hub
	cursorSlot := common.Hash{31: execution.HubCursorSlot} // exported and allocated are packed uint64 fields.
	prior := f.n.head
	checkSnapshot := func() {
		t.Helper()
		head := f.replica.Head()
		signed, err := f.replica.Records().SignedHeaderAt(head.H)
		if err != nil {
			t.Fatal(err)
		}
		base := chainsnapshot.Base{Header: signed.Header}
		anchor := head.Anchor(protocol.OutboxCheckpoint{})
		if opened, err := base.OpenHead(f.replica.image, anchor); err != nil || opened != head {
			t.Fatalf("snapshot head %+v, want %+v: %v", opened, head, err)
		}
		wrongHead := anchor
		wrongHead.BlockID[0] ^= 1
		if _, err := base.OpenHead(img, wrongHead); err == nil {
			t.Fatal("snapshot accepted wrong BlockID")
		}
		foreign := base
		foreign.Header.NetworkInstanceID[0] ^= 1
		root, err := protocol.HashTreeRoot(&foreign.Header)
		if err != nil {
			t.Fatal(err)
		}
		wrongHead.BlockID = common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root)))
		if _, err := foreign.OpenHead(img, wrongHead); err == nil {
			t.Fatal("snapshot accepted foreign network")
		}
		if err := base.CaptureNative(*f.replica.native); err != nil {
			t.Fatal(err)
		}
		rebuilt, err := base.NativeState(img, f.replica.source.parentRoot, head.ConsensusRoot, protocol.OutboxCheckpoint{})
		if err != nil || rebuilt.ConsumedSequence != f.replica.native.ConsumedSequence {
			t.Fatalf("snapshot at H%d: %v", head.H, err)
		}
	}
	checkSnapshot()
	checkBacklog := func() {
		t.Helper()
		db := f.el()
		cursor := db.GetState(hub, cursorSlot)
		if f.n.head.E != 1 || f.n.head.ExecutionHash != prior.ExecutionHash || f.n.head.ExecutionRoot != prior.ExecutionRoot ||
			db.GetCodeHash(hub) != protocol.V1Rules().HubCodeHash ||
			binary.BigEndian.Uint64(cursor[16:24]) != 17 || binary.BigEndian.Uint64(cursor[24:]) != 16 ||
			f.replica.native.ConsumedSequence != 16 || db.GetBalance(f.n.frozen.Escrow).CmpUint64(params.GWei) != 0 || f.replica.native.Custody.RewardPoolGwei != 47 {
			t.Fatal("initial Hub or queued deposit changed before first NORMAL")
		}
	}
	// Discarded candidates before and after CL-only results must export identical bytes.
	probe := func() []byte {
		t.Helper()
		o, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
		if err != nil {
			t.Fatal(err)
		}
		pre, err := f.n.PreExecuteNormal(t.Context(), &o, 0, &protocol.Quote{BidGwei: 2})
		if err != nil {
			t.Fatal(err)
		}
		if candidateState(t, f.n, pre.Execution).GetCodeHash(hub) != protocol.V1Rules().HubCodeHash || len(pre.Execution.ExecutionRequests) != 1 {
			t.Fatal("discarded candidate changed Hub identity or request count")
		}
		out := pre.Execution.ExecutionRequests[0]
		values, err := f.hub.Methods["dequeue"].Outputs.Unpack(out[1:])
		if err != nil {
			t.Fatal(err)
		}
		items := values[0].([][]byte)
		if len(items) != 1 || out[0] != protocol.HubRequestType {
			t.Fatal("expected only the stored request")
		}
		checkBacklog()
		return items[0]
	}
	approvedOpen, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	stale := protocol.Record{Open: approvedOpen}
	stale.Open.ProtocolVersion++
	digest, err := protocol.SigningDigest(protocol.OpenSigning, &stale.Open)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := testkeys.Sign(digest[:], fixtureFor(f.val).key)
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.VerifySignature(f.n.round().SignaturePolicyAt(stale.Open.ExecutionTime), protocol.OpenSigning, &stale.Open, sig, f.val.Key()); err != nil {
		t.Fatal(err)
	}
	if err := f.n.round().Admit(&stale); err == nil || !strings.Contains(err.Error(), "protocol schedule conflict") || f.n.Head() != prior {
		t.Fatalf("re-signed unapproved version: %v", err)
	}
	queued := probe()
	for range 2 {
		f.clock += 12
		f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1}, Deliver: func(ctx context.Context, s protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
			return consensus.Delivery{WindowClosed: true}, f.clock.WaitUntil(ctx, s.Selection.RevealDeadline)
		}})
		checkBacklog()
		checkSnapshot()
	}
	if !bytes.Equal(probe(), queued) {
		t.Fatal("CL-only results changed the queued request bytes")
	}
	f.normal(f.fundRewards(1, 2, 80_000_000)...)
	f.captureAccessList()
	checkSnapshot()
	want := protocol.V1Rules().HubCodeHash
	actual := f.el()
	if actual.GetCodeHash(f.n.frozen.Hub) != want || f.n.native.ConsumedSequence != 18 || f.n.native.Custody.RewardPoolGwei != 49 || !actual.GetBalance(f.n.frozen.Escrow).IsZero() {
		t.Fatal("unexpected runtime, backlog or funds after resumed execution")
	}
	requests := f.steps[3].Requests
	if len(requests) != 1 || requests[0][0] != protocol.HubRequestType {
		t.Fatal("missing mixed Hub prefix")
	}
	prefix, err := f.n.image.Schedule.DecodeRequestPrefix(requests[0][1:])
	if err != nil || len(prefix) != 2 {
		t.Fatal("invalid mixed prefix", err)
	}
	values, err := f.hub.Methods["dequeue"].Outputs.Unpack(requests[0][1:])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(values[0].([][]byte)[0], queued) {
		t.Fatal("published export changed the queued request")
	}
	for i, r := range prefix {
		wantHeight := []uint64{1, 4}[i]
		enqueued, err := protocol.DecodeRecord(f.steps[wantHeight-1].Record)
		if err != nil {
			t.Fatal(err)
		}
		if r.Sequence != uint64(17+i) || r.EnqueuedExecutionTime != enqueued.Open.ExecutionTime || r.EnqueuedHeight != wantHeight || r.GweiAmount != uint64(i+1) || requestAt(t, f.replica.native, r.Sequence).Status != state.Accepted {
			t.Fatalf("unexpected mixed prefix item %d", i)
		}
	}
	recovered := f.interruptInstall(img, nil)
	checkSettled := func(head protocol.Head, pool uint64) {
		t.Helper()
		db, err := elstate.New(recovered.CurrentHeader().Root, recovered.db)
		if err != nil {
			t.Fatal(err)
		}
		output, err := recovered.readView().ExecutionRequests(head.ExecutionHash)
		if err != nil {
			t.Fatal(err)
		}
		if head.H == 4 {
			if len(output) != 1 || !bytes.Equal(output[0], requests[0]) {
				t.Fatal("recovery changed mixed request export")
			}
		} else if len(output) != 0 {
			t.Fatal("recovery duplicated Hub export")
		}
		cursor := db.GetState(hub, cursorSlot)
		if recovered.Head() != head || recovered.native.ConsumedSequence != 18 || recovered.native.Custody.RewardPoolGwei != pool ||
			binary.BigEndian.Uint64(cursor[16:24]) != 18 || binary.BigEndian.Uint64(cursor[24:]) != 18 ||
			db.GetCodeHash(hub) != want || !db.GetBalance(f.n.frozen.Escrow).IsZero() {
			t.Fatal("recovered Hub cursor, pool, escrow or runtime differs")
		}
	}
	checkSettled(f.n.Head(), 49)
	nextOpen, err := recovered.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	e := recovered.head.E + 1
	trial, _, err := recovered.native.BeginNormal(e)
	if err != nil {
		t.Fatal(err)
	}
	ctx := state.RequestContext{SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Version), Instance: recovered.image.NetworkInstanceID(), Hub: hub, Height: nextOpen.Height, ExecutionHeight: e, Time: nextOpen.ExecutionTime, Parent: recovered.native}
	if _, err := trial.EndNormal(ctx, state.WinningBid(1, 1), prefix[:1]); err == nil || err.Error() != "hub request sequence mismatch" {
		t.Fatalf("resubmitted original sequence 17 after recovery: %v", err)
	}
	f.normal()
	f.captureAccessList()
	if len(f.steps[4].Requests) != 0 {
		t.Fatal("settled backlog exported again")
	}
	if err := recovered.Import(t.Context(), f.steps[4].Record); err != nil {
		t.Fatal(err)
	}
	checkSettled(f.n.Head(), 48)
}

func (f *requestHistory) interruptInstall(img *genesis.Image, source *l1source.History) *Node {
	f.t.Helper()
	dir := f.t.TempDir()
	n := installed(f.t, dir, img)
	if source != nil {
		if err := n.StageHistory(source); err != nil {
			f.t.Fatal(err)
		}
	}
	for _, step := range f.steps[:len(f.steps)-1] {
		if err := n.Import(f.t.Context(), step.Record); err != nil {
			f.t.Fatal(err)
		}
	}
	const stopped = "after execution sync"
	n.afterSync = func(stage string) {
		if stage == "execution" {
			panic(stopped)
		}
	}
	last := f.steps[len(f.steps)-1].Record
	func() {
		defer func() {
			if recover() != stopped {
				f.t.Fatal("missed execution interruption")
			}
		}()
		if err := n.Import(f.t.Context(), last); err != nil {
			f.t.Fatal(err)
		}
	}()
	if err := n.Close(); err != nil {
		f.t.Fatal(err)
	}
	recovered, err := OpenNode(dir, img)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		if err := recovered.Close(); err != nil {
			f.t.Error(err)
		}
	})
	if recovered.Head() != f.n.head {
		f.t.Fatal("incomplete shared install after restart")
	}
	recovered.afterSync = func(stage string) { f.t.Fatalf("duplicate installed record reached %s", stage) }
	if err = recovered.Import(f.t.Context(), last); err != nil || recovered.Head() != f.n.head {
		f.t.Fatal("duplicate settlement after restart", err)
	}
	recovered.afterSync = nil
	return recovered
}

func TestEndBlockBeneficiaryChange(t *testing.T) {
	f := newRequestHistory(t, testgenesis.Approved(t))
	old := fixtureAddress(f.seq)
	next := common.HexToAddress("0xac")
	hub := f.n.frozen.Hub
	f.normal(f.tx(3, hub, 0, "configurePayout", uint64(0), next))
	if f.n.CurrentHeader().Coinbase != old || f.el().GetBalance(old).CmpUint64(params.GWei) < 0 || !f.el().GetBalance(next).IsZero() {
		t.Fatal("same-block payout changed")
	}
	before := f.el().GetBalance(old).Clone()
	f.normal()
	if f.n.CurrentHeader().Coinbase != next || !before.Eq(f.el().GetBalance(old)) || f.el().GetBalance(next).CmpUint64(params.GWei) != 0 {
		t.Fatal("successor payment")
	}
	f.normal(f.tx(3, old, 30000000, ""), f.tx(3, hub, 0, "nominateOwner", uint64(0), old))
	f.normal(f.tx(3, hub, 0, "nominateOwner", uint64(0), old))
	f.normal(f.tx(2, hub, 0, "acceptOwner", uint64(0), uint64(2)), f.tx(2, hub, 0, "acceptOwner", uint64(0), uint64(3)), f.tx(3, hub, 0, "configurePayout", uint64(0), old))
	if m := f.n.native.Members[0]; m.Owner != state.Address(old) || m.Nominee != (state.Address{}) || m.Beneficiary != state.Address(next) || f.n.native.ConsumedSequence != 4 {
		t.Fatal(m)
	}
	f.normal(f.tx(2, hub, 0, "configurePayout", uint64(0), old))
	if f.n.native.Members[0].Beneficiary != state.Address(old) {
		t.Fatal("new owner rejected")
	}
	for _, amount := range []uint64{0, 1000} {
		if amount > 0 {
			f.normal(f.tx(2, hub, 0, "withdrawBond", uint64(0), next, amount))
		}
		var base chainsnapshot.Base
		if err := base.CaptureNative(*f.replica.native); err != nil {
			t.Fatal(err)
		}
		head := f.replica.Head()
		rebuilt, err := base.NativeState(f.n.image, f.replica.source.parentRoot, head.ConsensusRoot, protocol.OutboxCheckpoint{})
		if err != nil || rebuilt.Members[0].PendingGwei != amount || rebuilt.Members[0].Owner != state.Address(old) {
			t.Fatal("ownership and principal snapshot", err)
		}
	}
}

func checkRetiredSignature[T any](t *testing.T, verifier *Node, record *protocol.Record, kind protocol.SigningPurpose, object *T, signature *protocol.NativeSignature, retired *rolesigner.Signer) []byte {
	t.Helper()
	d, err := protocol.SigningDigest(kind, object)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := testkeys.Sign(d[:], fixtureFor(retired).key)
	if err != nil {
		t.Fatal(err)
	}
	original := *signature
	*signature = protocol.NativeSignature(stale)
	raw, err := protocol.MarshalSSZ(record)
	*signature = original
	if err != nil {
		t.Fatal(err)
	}
	parent := verifier.Head()
	if err := verifier.Import(t.Context(), raw); err == nil || err.Error() != kind.String()+": invalid signature values" || verifier.Head() != parent {
		t.Fatalf("retired signer for %s: %v", kind.String(), err)
	}
	return stale
}

func TestOperatorRotation(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	adminKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	admin := crypto.PubkeyToAddress(adminKey.PublicKey)
	next := validatorSigner(t, t.TempDir(), 6)
	defer func() {
		if err := next.Close(); err != nil {
			t.Error(err)
		}
	}()
	key := next.PublicKey()
	beneficiary := common.HexToAddress("0x123")
	hub := f.n.frozen.Hub
	operator := sequencerSigner(t, t.TempDir(), 9)
	created := sequencerSigner(t, t.TempDir(), 10)
	t.Cleanup(func() {
		if err := errors.Join(operator.Close(), created.Close()); err != nil {
			t.Error(err)
		}
	})
	owner := fixtureAddress(f.other)
	newOp := operator.PublicKey()
	createKey := created.PublicKey()
	oldValidator, oldOperator := f.val, f.seq
	parentAuthority := f.n.RouteAuthority()
	oldRoute, err := f.n.RouteAuthority().Sign(t.Context(), oldOperator, protocol.SequencerRoute(0), []byte("old-peer"), f.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.tx(3, admin, 30000000, ""),
		f.tx(4, hub, 0, "appointValidator", beneficiary, f.revealPayment(4, f.keyID(key))),
		f.tx(4, hub, 0, "appointValidator", beneficiary, f.revealPayment(4, f.keyID(key))),
		f.tx(3, hub, 0, "setSequencerKey", uint64(0), f.revealPayment(3, f.keyID(newOp))),
		f.tx(3, hub, 0, "setSequencerKey", uint64(0), f.revealPayment(3, f.keyID(newOp))),
		f.tx(4, hub, 0, "appointValidator", beneficiary, f.revealPayment(4, f.keyID(key))),
		f.tx(4, hub, 0, "authorizeSequencerCreation", owner),
		f.tx(3, f.n.frozen.Hub, 2000, "createSequencer", owner, uint64(2000), hubKeyReveal{f.keyID(createKey), owner, new(big.Int)}),
		f.tx(4, hub, 0, "authorizeSequencerCreation", owner),
		f.tx(3, f.n.frozen.Hub, 2000, "createSequencer", owner, uint64(2000), hubKeyReveal{f.keyID(createKey), owner, new(big.Int)}),
		f.tx(3, hub, 0, "configurePayout", uint64(2), beneficiary), f.tx(4, hub, 0, "restoreSequencer", uint64(0)))
	if f.n.native.ValidatorKey != oldValidator.Key().Record(protocol.NetworkInstanceID(f.n.image.NetworkInstanceID())) || f.n.native.Members[0].Key != oldOperator.Key().Record(protocol.NetworkInstanceID(f.n.image.NetworkInstanceID())) || len(f.n.native.Members) != 2 || f.el().GetBalance(f.n.frozen.Escrow).CmpUint64(4000*params.GWei) != 0 {
		t.Fatal("key commitments changed roles or consumed escrow")
	}
	for i := uint64(1); i <= 6; i++ {
		want := state.PendingKey
		if i%2 == 0 {
			want = state.Rejected
		}
		if requestAt(t, f.replica.native, i).Status != want {
			t.Fatal("unexpected key request status", i)
		}
	}
	reveals := []revealFixture{f.reveal(1, fixtureFor(next).key), f.reveal(3, fixtureFor(operator).key), f.reveal(5, fixtureFor(created).key)}
	sidecars := make([]protocol.KeyRevealSidecar, 0, len(reveals))
	for _, v := range reveals {
		sidecar, err := protocol.NewKeyRevealSidecar(protocol.NetworkInstanceID(f.n.image.NetworkInstanceID()), v.Sequence, v.Algorithm, v.PublicKey, v.Proof)
		if err != nil {
			t.Fatal(err)
		}
		sidecars = append(sidecars, sidecar)
		damaged := v
		damaged.Proof = bytes.Clone(v.Proof)
		damaged.Proof[0] ^= 1
		if _, err := f.admitKeyReveal(damaged); err == nil {
			t.Fatal("accepted damaged proof")
		}
		replay := v
		replay.Sequence--
		if _, err := f.admitKeyReveal(replay); err == nil {
			t.Fatal("accepted proof for different sequence")
		}
		if added, err := f.admitKeyReveal(v); err != nil || !added {
			t.Fatalf("initial key reveal admission: added=%t, err=%v", added, err)
		}
		if added, err := f.admitKeyReveal(v); err != nil || added {
			t.Fatalf("duplicate key reveal admission: added=%t, err=%v", added, err)
		}
	}
	pool, err := txpool.New(f.n.InstalledView, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	var checkedUnpublished bool
	f.replica.afterSync = func(stage string) {
		if stage == "consensus" {
			checkedUnpublished = true
			for _, sidecar := range sidecars {
				if _, ok := f.replica.KeyRevealSidecar(sidecar.Reveal); ok {
					t.Fatal("served archived proof before CommonHead publication")
				}
			}
		}
	}
	f.block(consensus.Offer{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 1}, Submit: func(ctx context.Context, o protocol.Open, sig protocol.NativeSignature) (protocol.SignedBid, error) {
		return f.n.BuildPoolBid(ctx, &f.clock, f.seq, pool, o, sig, 0, consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{EmptyGwei: 1, FundedGwei: 2}})
	}})
	f.replica.afterSync = nil
	if !checkedUnpublished {
		t.Fatal("replica did not reach the archive sync boundary")
	}
	block := f.steps[len(f.steps)-1]
	commitments := make([]protocol.KeyRevealCommitment, 0, len(sidecars))
	for _, sidecar := range sidecars {
		commitments = append(commitments, sidecar.Reveal)
	}
	encoded, err := protocol.MarshalSSZ(&commitments)
	if err != nil || len(block.Requests) != 1 || !bytes.Equal(block.Requests[0], append([]byte{protocol.KeyRevealRequestType}, encoded...)) {
		t.Fatal("execution block lacks ordered key reveals", err)
	}

	schedule := f.n.image.Schedule
	manifest, blobs, err := da.BuildBatch([][]byte{block.Record}, schedule, f.n.image.GenesisAnchorRoot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := da.RecoverBatch(manifest, blobs, schedule, f.n.image.GenesisAnchorRoot())
	if err != nil || len(restored) != 1 || !sameReplayBytes(restored[0], block.Record) {
		t.Fatal("DA failed to recover the block containing the exact reveal bytes", err)
	}

	if _, err := f.admitKeyReveal(reveals[0]); err == nil {
		t.Fatal("accepted terminal reveal")
	}
	if inventory := f.replica.KeyRevealInventory(protocol.KeyRevealCommitment{}, 16); len(inventory) != 0 {
		t.Fatal("terminal reveal appeared in pending inventory")
	}
	for _, sidecar := range sidecars {
		archived, ok := f.replica.KeyRevealSidecar(sidecar.Reveal)
		if !ok || !bytes.Equal(archived.Sidecar.PublicKey, sidecar.PublicKey) || !bytes.Equal(archived.Sidecar.Proof, sidecar.Proof) {
			t.Fatalf("missing exact committed sidecar at sequence %d", sidecar.Reveal.Sequence)
		}
	}
	after := f.replica.native
	verifyRetiredRoute(t, f.replica, oldRoute, f.clock.Now())
	verifyRotationPublication(t, parentAuthority, f.replica.RouteAuthority(), oldValidator, f.clock.Now())
	for i, want := range []uint8{state.Accepted, state.Rejected, state.Accepted, state.Rejected, state.Accepted, state.Rejected, state.Rejected} {
		if requestAt(t, after, uint64(i+1)).Status != want {
			t.Fatalf("role disposition %d", i+1)
		}
	}
	member := after.Members[2]
	if len(after.Members) != 3 || member.Key != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(createKey)}) || member.Owner != state.Address(owner) || member.Beneficiary != state.Address(owner) || member.ActiveGwei != 2000 || !member.Permission || member.CreationHeight != 2 || requestAt(t, after, 5).Entity != 2 || requestAt(t, after, 6).Entity != 0 || f.el().GetBalance(f.n.frozen.Escrow).CmpUint64(2000*params.GWei) != 0 {
		t.Fatal("creation allocated the wrong identity, permission or deposit")
	}
	if after.ValidatorKey != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(key)}) || after.Validator != state.Address(beneficiary) || after.Members[0].Key != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(newOp)}) || !after.Members[0].Permission {
		t.Fatal("wrong successor keys or permission")
	}
	client := f.rpcClient()
	for _, tc := range []struct {
		height, rotation, creation, validator, count hexutil.Uint64
	}{
		{0, 0, 0, 0, 0},
		{1, 3, 5, 1, 3},
		{2, 0, 0, 0, 0},
	} {
		var member metisrpc.Sequencer
		if err := client.CallContext(t.Context(), &member, "metis_getSequencer", "0x0", tc.height); err != nil ||
			member.Head.H != uint64(tc.height) || member.PendingKeySequence != tc.rotation {
			t.Fatalf("rotation index at H%d: %+v, %v", tc.height, member, err)
		}
		for _, binding := range []struct {
			pub    []byte
			active bool
			role   string
		}{{oldValidator.PublicKey(), tc.height < 2, "validator"}, {key, tc.height == 2, "validator"}, {oldOperator.PublicKey(), tc.height < 2, "sequencer"}, {newOp, tc.height == 2, "sequencer"}} {
			var usage metisrpc.KeyUsage
			id := common.Hash(f.keyID(binding.pub))
			if err := client.CallContext(t.Context(), &usage, "metis_getKeyUsage", id, tc.height); err != nil || usage.KeyID != id || usage.Head != member.Head || usage.InUse != binding.active {
				t.Fatal("incorrect historical binding", tc.height, usage, err)
			}
			index := binding.active && binding.role == "sequencer"
			if binding.active && (usage.Role == nil || *usage.Role != binding.role) || !binding.active && usage.Role != nil || index != (usage.SequencerIndex != nil) || index && *usage.SequencerIndex != 0 {
				t.Fatal("incorrect historical role or index", tc.height, usage)
			}
		}
		var admission metisrpc.KeyRevealAdmission
		if err := client.CallContext(t.Context(), &admission, "metis_getKeyRevealAdmission", owner, tc.height); err != nil ||
			admission.Head != member.Head || admission.CreationAuthorized || admission.PendingCreationSequence != tc.creation ||
			admission.PendingValidatorSequence != tc.validator || admission.PendingCount != tc.count {
			t.Fatalf("authenticated admission index at H%d: %+v, %v", tc.height, admission, err)
		}
	}
	for _, tc := range []struct {
		height   uint64
		operator []byte
		owner    common.Address
		members  uint64
	}{
		{0, oldValidator.PublicKey(), fixtureAddress(oldValidator), 2},
		{1, oldValidator.PublicKey(), fixtureAddress(oldValidator), 2},
		{2, key, beneficiary, 3},
	} {
		var cfg metisrpc.NativeConfig
		if err := client.CallContext(t.Context(), &cfg, "metis_getNativeConfig", hexutil.Uint64(tc.height)); err != nil {
			t.Fatal(err)
		}
		if cfg.Head.H != tc.height || !bytes.Equal(cfg.ValidatorOperator, tc.operator) || cfg.ValidatorBeneficiary != tc.owner || uint64(cfg.MemberCount) != tc.members {
			t.Fatalf("validator configuration at H%d: %+v", tc.height, cfg)
		}
	}
	var missing metisrpc.KeyUsage
	if err := client.CallContext(t.Context(), &missing, "metis_getKeyUsage", common.Hash(f.keyID(key)), "0x3"); err == nil {
		t.Fatal("future history returned as an available key")
	}
	parent := f.n.Head()
	if _, err = f.n.Produce(t.Context(), &f.clock, oldValidator, operator, protocol.Quote{BidGwei: 1}); err == nil || err.Error() != "wrong validator" || f.n.Head() != parent {
		t.Fatalf("old validator after rotation: %v", err)
	}
	if _, err = f.n.Produce(t.Context(), &f.clock, next, oldOperator, protocol.Quote{BidGwei: 1}); err == nil || err.Error() != "unknown sequencer signer" || f.n.Head() != parent {
		t.Fatalf("old operator after rotation: %v", err)
	}
	f.val, f.seq = next, operator
	f.normal(f.tx(3, hub, 2, "topUpBid", uint64(2)), f.tx(4, hub, 0, "authorizeSequencer", uint64(2), true),
		f.tx(4, hub, 0, "appointValidator", owner, f.revealPayment(4, f.keyID(key))))
	if requestAt(t, f.replica.native, 10).Status != state.Accepted || f.replica.native.Validator != state.Address(owner) || f.replica.native.ValidatorKey != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(key)}) {
		t.Fatal("beneficiary change did not retain the current Validator key")
	}
	if f.replica.native.Members[2].BidBalanceGwei != 2 || f.replica.native.Members[2].Beneficiary != state.Address(owner) || !f.replica.native.Members[2].Permission {
		t.Fatal("created member not activated for next height")
	}
	step := &f.steps[2]
	r2, err := protocol.DecodeRecord(step.Record)
	if err != nil {
		t.Fatal(err)
	}
	verifier := installed(t, t.TempDir(), f.n.image)
	t.Cleanup(func() {
		if err := verifier.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := verifier.Import(t.Context(), f.steps[0].Record); err != nil {
		t.Fatal(err)
	}
	if err := verifier.Import(t.Context(), f.steps[1].Record); err != nil {
		t.Fatal(err)
	}
	plan, err := verifier.PublicPlan(r2.Open.PublicationPlan)
	if err != nil {
		t.Fatal(err)
	}
	stale := protocol.PublicAuction{Open: r2.Open, Plan: plan, OpenSignature: auctionTestSignature(t, oldValidator, protocol.OpenSigning, &r2.Open)}
	if err := verifier.VerifyPublicAuction(&stale); !errors.Is(err, protocol.ErrInvalidSignatureValues) {
		t.Fatalf("accepted live Open signed by retired validator: %v", err)
	}
	step.RetiredResultSignature = checkRetiredSignature(t, verifier, r2, protocol.ResultSigning, &r2.Header, &r2.Signature, oldValidator)
	step.RetiredBidSignature = checkRetiredSignature(t, verifier, r2, protocol.BidSigning, &r2.Winner.Bid, &r2.Winner.Signature, oldOperator)
	if err := verifier.Import(t.Context(), step.Record); err != nil || verifier.Head() != f.n.Head() {
		t.Fatal("current keys after rejection", err)
	}
	f.block(consensus.Offer{Index: 2, Signer: created, Input: protocol.Quote{BidGwei: 2, Transactions: [][]byte{f.tx(3, hub, 0, "configurePayout", uint64(2), beneficiary)}}}, consensus.Offer{Index: 0, Signer: operator, Input: protocol.Quote{BidGwei: 1}})
	step = &f.steps[3]
	r3, err := protocol.DecodeRecord(step.Record)
	if err != nil {
		t.Fatal(err)
	}
	if f.n.native.Members[2].ActiveGwei != 2000 || f.n.native.Members[2].BidBalanceGwei != 0 || f.n.native.Members[2].Beneficiary != state.Address(beneficiary) || r3.Winner.Bid.SequencerIndex != 2 {
		t.Fatal("new sequencer did not win against the rotated operator")
	}
	receipts, err := f.val.BidReceipts(r3.Open)
	if err != nil || len(receipts) != 2 {
		t.Fatalf("rotated operator receipts: %d, %v", len(receipts), err)
	}
	var runnerUp protocol.SignedBid
	for _, entry := range receipts {
		if entry.Bid.SequencerIndex == 0 {
			runnerUp = entry
		}
	}
	round := verifier.round()
	if err := round.ValidateEntry(&r3.Open, r3.Selection.AuctionID, runnerUp); err != nil {
		t.Fatal("rotated operator's losing bid", err)
	}
	runnerUp.Signature = auctionTestSignature(t, oldOperator, protocol.BidSigning, &runnerUp.Bid)
	if err := round.ValidateEntry(&r3.Open, r3.Selection.AuctionID, runnerUp); !errors.Is(err, protocol.ErrInvalidSignatureValues) {
		t.Fatalf("accepted losing bid from retired operator: %v", err)
	}
	if err := verifier.Import(t.Context(), step.Record); err != nil || verifier.Head() != f.n.Head() {
		t.Fatal("valid winning bid after rotation", err)
	}
}

func TestConsecutiveKeyRotations(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	adminAddress := crypto.PubkeyToAddress(admin.PublicKey)
	transactions := [][]byte{f.tx(3, adminAddress, 30000000, "")}
	var keys [4]*ecdsa.PrivateKey
	for i := range keys {
		keys[i], err = crypto.ToECDSA(common.LeftPadBytes([]byte{byte(20 + i)}, 32))
		if err != nil {
			t.Fatal(err)
		}
		id := f.keyID(testkeys.PublicKey(keys[i]))
		if i < 2 {
			transactions = append(transactions, f.tx(4, f.n.frozen.Hub, 0, "appointValidator", adminAddress, f.revealPayment(4, id)))
		} else {
			transactions = append(transactions, f.tx(3, f.n.frozen.Hub, 0, "setSequencerKey", uint64(0), f.revealPayment(3, id)))
		}
	}
	f.normal(transactions...)
	var reveals []revealFixture
	for _, i := range []int{0, 2} {
		reveals = append(reveals, f.reveal(uint64(i+1), keys[i]))
	}
	if f.n.native.ConsumedSequence != 3 {
		t.Fatal("duplicate rotation queued")
	}
	for _, sequence := range []uint64{2} {
		if requestAt(t, f.replica.native, sequence).Status != state.Rejected {
			t.Fatalf("duplicate pending role request %d was admitted", sequence)
		}
	}
	newBeneficiary := fixtureAddress(f.other)
	f.withReveals(reveals,
		f.tx(4, f.n.frozen.Hub, 0, "appointValidator", adminAddress, f.revealPayment(4, f.keyID(f.val.PublicKey()))),
		f.tx(4, f.n.frozen.Hub, 0, "appointValidator", newBeneficiary, f.revealPayment(4, f.keyID(reveals[0].PublicKey))))
	after := f.replica.native
	if after.ValidatorKey != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(reveals[0].PublicKey)}) || after.Members[0].Key != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(reveals[1].PublicKey)}) {
		t.Fatal("last accepted reveal did not bind its role")
	}
	if requestAt(t, after, 4).Status != state.PendingKey || requestAt(t, after, 5).Status != state.Accepted || after.Validator != state.Address(newBeneficiary) {
		t.Fatal("beneficiary-only update did not use the sequential Validator binding")
	}
	stale := reveals[0]
	stale.Sequence = 5
	if _, err := f.admitKeyReveal(stale); err == nil || err.Error() != "no pending key request at sequence" {
		t.Fatalf("terminal beneficiary-only update accepted a reveal: %v", err)
	}
	registered := make(map[protocol.Hash]bool)
	for _, leaf := range after.Tree.LedgerLeaves() {
		if leaf.Namespace == state.KeyRecordNamespace {
			var key protocol.KeyRecord
			if err := protocol.UnmarshalSSZ(&key, leaf.Data); err != nil {
				t.Fatal(err)
			}
			registered[key.KeyID] = true
		}
	}
	for _, v := range reveals {
		if requestAt(t, after, v.Sequence).Status != state.Accepted || !registered[f.keyID(v.PublicKey)] {
			t.Fatalf("missing accepted key registration for sequence %d", v.Sequence)
		}
	}
}

func (f *requestHistory) keyID(pub []byte) protocol.Hash {
	return protocol.ConsensusKeyID(protocol.NetworkInstanceID(f.n.image.NetworkInstanceID()), protocol.MLDSA65Algorithm, pub)
}

type revealFixture struct {
	Sequence         uint64
	Algorithm        uint16
	PublicKey, Proof []byte
}

func (f *requestHistory) reveal(seq uint64, key *ecdsa.PrivateKey) revealFixture {
	f.t.Helper()
	r, err := f.n.native.PendingKeyRequest(seq)
	if err != nil {
		f.t.Fatal(err)
	}
	d := r.ProofDigest(f.n.frozen.Hub)
	sig, err := testkeys.Sign(d[:], key)
	if err != nil {
		f.t.Fatal(err)
	}
	return revealFixture{Sequence: seq, Algorithm: protocol.MLDSA65Algorithm, PublicKey: testkeys.PublicKey(key), Proof: sig}
}
func (f *requestHistory) withReveals(reveals []revealFixture, txs ...[]byte) {
	f.t.Helper()
	refs, sidecars := revealInputs(f.t, f.n.image.NetworkInstanceID(), reveals)
	f.block(consensus.Offer{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 1, KeyReveals: refs, Transactions: txs}, KeyRevealWitnesses: sidecars})
}
func revealInputs(t *testing.T, network common.Hash, reveals []revealFixture) ([]protocol.KeyRevealCommitment, []protocol.KeyRevealSidecar) {
	t.Helper()
	var refs []protocol.KeyRevealCommitment
	var sidecars []protocol.KeyRevealSidecar
	for _, reveal := range reveals {
		sidecar, err := protocol.NewKeyRevealSidecar(protocol.NetworkInstanceID(network), reveal.Sequence, reveal.Algorithm, reveal.PublicKey, reveal.Proof)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, sidecar.Reveal)
		sidecars = append(sidecars, sidecar)
	}
	return refs, sidecars
}

func (f *requestHistory) admitKeyReveal(v revealFixture) (bool, error) {
	sidecar, err := protocol.NewKeyRevealSidecar(protocol.NetworkInstanceID(f.n.image.NetworkInstanceID()), v.Sequence, v.Algorithm, v.PublicKey, v.Proof)
	if err != nil {
		return false, err
	}
	return f.n.AdmitKeyRevealSidecar(sidecar)
}

func (f *requestHistory) creationReveals(firstSeq uint64, count int) []revealFixture {
	f.t.Helper()
	var reveals []revealFixture
	for i := range count {
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(10 + i)}, 32))
		if err != nil {
			f.t.Fatal(err)
		}
		reveals = append(reveals, f.reveal(firstSeq+uint64(i), key))
	}
	return reveals
}

// Creation batches use distinct applicants to exercise each independent pending slot.
func (f *requestHistory) creationTransactions(count int, bond uint64) [][]byte {
	f.t.Helper()
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		f.t.Fatal(err)
	}
	txs := [][]byte{f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, "")}
	for i := range count {
		txs = append(txs, f.createSequencer(byte(40+i), byte(10+i), bond)...)
	}
	return txs
}

func (f *requestHistory) createSequencer(applicant, operator byte, bond uint64) [][]byte {
	f.t.Helper()
	payerKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{applicant}, 32))
	if err != nil {
		f.t.Fatal(err)
	}
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{operator}, 32))
	if err != nil {
		f.t.Fatal(err)
	}
	owner := crypto.PubkeyToAddress(payerKey.PublicKey)
	return [][]byte{
		f.tx(3, owner, 20_000_000+bond, ""),
		f.tx(4, f.n.frozen.Hub, 0, "authorizeSequencerCreation", owner),
		f.tx(applicant, f.n.frozen.Hub, bond, "createSequencer", fixtureAddress(f.other), bond, hubKeyReveal{f.keyID(testkeys.PublicKey(key)), fixtureAddress(f.other), new(big.Int)}),
	}
}

func TestPrincipalRequestOrder(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub := f.n.frozen.Hub
	principal := common.HexToAddress("0xbeef")
	f.normal(f.creationTransactions(2, 1000)...)
	f.withReveals(f.creationReveals(1, 2))
	withdraw := func(i uint64) []byte {
		return f.tx(byte(38+i), hub, 0, "withdrawBond", i, principal, uint64(150))
	}
	topup := func(i uint64) []byte { return f.tx(byte(38+i), hub, 100, "topUp", i) }
	f.normal(withdraw(2), topup(2), topup(3), withdraw(3))
	f.captureRefundExecution()
	s := f.replica.native
	if s.ConsumedSequence != 4 || s.Members[2].ActiveGwei != 850 || s.Members[3].ActiveGwei != 1100 || !s.IsRegistered(2) || s.ValidateBid(2, 0) == nil || !f.el().GetBalance(f.n.frozen.Escrow).IsZero() {
		t.Fatal("member request slot or qualification")
	}
	f.clock += 5
	f.normal(topup(2), withdraw(3), f.tx(4, hub, 0, "proposeAuctionParameters", hubAuctionParameters{900, 200, 100, 10000, 2000}))
	f.captureAccessList()
	s = f.replica.native
	for _, i := range []uint64{2, 3} {
		m := s.Members[i]
		if m.ActiveGwei != 950 || m.Exiting || m.PendingGwei != 150 || s.ValidateBid(i, 0) != nil {
			t.Fatal(m)
		}
	}
	if s.Custody.UnpaidPrincipalGwei != 300 || !f.el().GetBalance(principal).IsZero() {
		t.Fatal("wrong principal reserve")
	}
	f.clock += 5
	for i, seq := range []uint64{3, 6} {
		f.normal()
		w := f.steps[4+i].Withdrawals
		if len(w) != 1 || *w[0] != (types.Withdrawal{Index: uint64(i), Validator: uint64(2 + i), Address: principal, Amount: 150}) || requestAt(t, f.replica.native, seq).Status != state.Paid {
			t.Fatal(w)
		}
	}
	if f.el().GetBalance(principal).CmpUint64(300*params.GWei) != 0 || f.replica.native.Custody.UnpaidPrincipalGwei != 0 {
		t.Fatal("principal settlement")
	}
}

func TestPermanentSequencers(t *testing.T) {
	t.Parallel()
	permanentSequencers(t, protocol.Normal)
}
func TestPermanentSequencersNoReveal(t *testing.T) {
	t.Parallel()
	permanentSequencers(t, protocol.NoReveal)
}
func TestPermanentSequencersInvalidPayload(t *testing.T) {
	t.Parallel()

	permanentSequencers(t, protocol.InvalidPayload)
}

func permanentSequencers(t *testing.T, kind protocol.CommitResult) {
	f := newRequestHistory(t, testgenesis.Approved(t))
	f.normal(f.creationTransactions(14, 1000)...)
	f.withReveals(f.creationReveals(1, 14))
	for seq := uint64(1); seq <= 14; seq++ {
		r := requestAt(t, f.replica.native, seq)
		if r.Status != state.Accepted || r.Entity != seq+1 || f.n.native.Members[seq+1].ActiveGwei != 1000 {
			t.Fatal(r)
		}
	}
	paramsTx := func(minimum, slash uint64) []byte {
		return f.tx(4, f.n.frozen.Hub, 0, "proposeAuctionParameters", hubAuctionParameters{minimum, 200, slash, 30000, 2000})
	}
	check := func(minimum uint64, count int) {
		t.Helper()
		s := f.replica.native
		if s.MinBond != minimum || len(s.Registered) != 16 || len(s.ActiveSequencerIndices(math.MaxUint64)) != count {
			t.Fatalf("H%d min=%d registered=%v active=%v", f.n.head.H, s.MinBond, s.Registered, s.ActiveSequencerIndices(math.MaxUint64))
		}
	}
	f.normal(paramsTx(1000, 1), paramsTx(1001, 1), paramsTx(1001, 10001))
	check(1001, 2)
	f.normal(paramsTx(25000, 1), paramsTx(1000, 1), paramsTx(1000, 10001), f.tx(4, f.n.frozen.Hub, 0, "proposeRewardParameters", hubRewardParameters{0, state.MaxDurationSeconds + 1, 0}))
	check(1000, 16)
	for j, want := range []uint8{state.Accepted, state.Accepted, state.Rejected, state.Rejected, state.Accepted, state.Rejected, state.Rejected} {
		if got := requestAt(t, f.n.native, uint64(15+j)); got.Status != want {
			t.Fatal(got)
		}
	}
	f.outcome(kind, 1, f.other)
	count := 2
	if kind == protocol.InvalidPayload {
		count--
	}
	check(1000, count+14)
	f.normal(paramsTx(1001, 1))
	check(1001, count)
	if kind == protocol.Normal {
		f.normal(paramsTx(1000, 1))
		check(1000, 16)
	} else {
		f.outcome(kind, 0, f.seq)
		if kind == protocol.InvalidPayload {
			count--
		}
		check(1001, count)
	}
}

func TestFullPaymentPrefix(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	recipient := common.HexToAddress("0xc0ffee")
	other := common.HexToAddress("0xbabe")
	f.normal(f.creationTransactions(16, 1000)...)
	f.withReveals(f.creationReveals(1, 16))
	var secondAcceptanceTime uint64
	for batch := range 3 {
		var txs [][]byte
		for i := range protocol.MaxRequestPrefix {
			to, amount := recipient, uint64(1)
			if batch == 1 {
				to, amount = other, uint64(i+1)
			}
			txs = append(txs, f.tx(byte(40+i), f.n.frozen.Hub, 0, "withdrawBond", uint64(2+i), to, amount))
		}
		f.clock += 5
		f.normal(txs...)
		if batch == 1 {
			secondAcceptanceTime = f.n.CurrentHeader().Time
		}
	}
	b := rawdb.ReadBlock(f.n.el, f.n.head.ExecutionHash, f.n.head.E)
	meta := f.n.native.Ledger.Meta
	if len(b.Withdrawals()) != state.PaymentLimit || meta.Head != 16 || meta.Tail != 32 || f.n.native.Ledger.HeapSize != 16 || f.n.native.ConsumedSequence != 64 || f.el().GetBalance(recipient).Uint64() != 16*params.GWei {
		t.Fatal("combined maturity, payment and request budgets")
	}
	f.clock += 5
	f.normal()
	for i, w := range f.steps[5].Withdrawals {
		want := types.Withdrawal{Index: uint64(16 + i), Validator: uint64(2 + i), Address: other, Amount: uint64(i + 1)}
		r := requestAt(t, f.replica.native, uint64(33+i))
		if *w != want || r.Status != state.Paid || r.AcceptedHeight != 4 || r.AcceptedTime != secondAcceptanceTime || r.EnqueueE != 5 || r.QueuePosition != uint64(16+i) {
			t.Fatalf("FIFO payment %d: %+v", i, w)
		}
	}
	if len(f.steps[5].Withdrawals) != 16 || f.el().GetBalance(other).CmpUint64(136*params.GWei) != 0 {
		t.Fatal("second FIFO prefix")
	}
	f.normal()
	final := *f.replica.native
	if len(f.steps[6].Withdrawals) != 16 || final.Ledger.Meta != (state.PaymentMeta{Head: 48, Tail: 48, NextIndex: 48}) || final.Custody.UnpaidPrincipalGwei != 0 || final.Members[2].PendingGwei != 0 || f.el().GetBalance(recipient).CmpUint64(32*params.GWei) != 0 {
		t.Fatal("principal settlement did not drain the parent queues")
	}
}

func TestRequestAuthorityAndExit(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	hub := f.n.frozen.Hub
	owner := fixtureAddress(f.other)
	adminKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	admin := crypto.PubkeyToAddress(adminKey.PublicKey)
	newKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	op := testkeys.PublicKey(newKey)
	f.normal(f.tx(3, admin, 40000000, ""), f.tx(3, hub, 0, "setSequencerKey", uint64(0), f.revealPayment(3, f.keyID(op))), f.tx(3, hub, 0, "setSequencerKey", uint64(0), f.revealPayment(3, f.keyID(op))), f.tx(4, hub, 0, "authorizeSequencer", uint64(0), false))
	invalid := f.reveal(1, newKey)
	invalid.Sequence = 2
	if _, err := f.admitKeyReveal(invalid); err == nil || requestAt(t, f.n.native, 1).Status != state.PendingKey || f.n.native.Members[0].Permission || f.n.native.ConsumedSequence != 2 {
		t.Fatal("premature activation or invalid proof")
	}
	advance := func(txs ...[]byte) {
		f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1, Transactions: txs}})
		f.captureAccessList()
	}
	advance(f.tx(4, hub, 0, "authorizeSequencer", uint64(0), true), f.tx(3, hub, 0, "exitSequencer", uint64(0)), f.tx(3, hub, 3, "topUp", uint64(0)))
	if f.n.native.IsRegistered(0) || requestAt(t, f.n.native, 1).Status != state.Cancelled || f.n.native.ConsumedSequence != 4 {
		t.Fatal("exit did not cancel pending rotation")
	}
	advance(f.tx(3, hub, 3, "topUp", uint64(0)), f.tx(4, hub, 0, "restoreSequencer", uint64(0)), f.tx(3, hub, 0, "withdrawBond", uint64(0), owner, uint64(21000)))
	f.clock += 5
	advance(f.tx(3, hub, 0, "withdrawBidBalance", uint64(0), owner, uint64(19999)))
	m, ok, err := f.replica.native.MemberAt(0)
	if !ok || err != nil || !m.Exiting || m.Exited || m.PendingGwei != 40999 || f.n.native.ConsumedSequence != 7 || requestAt(t, f.n.native, 5).Status != state.Rejected {
		t.Fatal("retired principal", m, err, f.n.native.ConsumedSequence)
	}
	before := f.el().GetBalance(owner).Clone()
	f.clock += 5
	for i, amount := range []uint64{21000, 19999} {
		advance()
		w := f.steps[4+i].Withdrawals
		if len(w) != 1 || *w[0] != (types.Withdrawal{Index: uint64(i), Validator: 0, Address: owner, Amount: amount}) || requestAt(t, f.replica.native, uint64(6+i)).Status != state.Paid {
			t.Fatal(w)
		}
	}
	m, ok, err = f.replica.native.MemberAt(0)
	if !ok || err != nil || !m.Exiting || !m.Exited || m.Bond != (state.Bond{}) || !f.el().GetBalance(owner).Eq(before.AddUint64(before, 40999*params.GWei)) {
		t.Fatal("exit settlement", m, err)
	}
}

func TestEndBlockRaisedBid(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	beneficiary := fixtureAddress(f.val)
	txs := [][]byte{f.tx(3, f.n.frozen.Hub, 0, "withdrawBidBalance", uint64(0), beneficiary, uint64(19989))}
	first := protocol.Quote{BidGwei: 10, Transactions: txs}
	raise := protocol.Quote{BidGwei: 12, Transactions: txs}
	open, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	low, err := f.n.PreExecuteNormal(t.Context(), &open, 0, &first)
	if err != nil {
		t.Fatal(err)
	}
	high, err := f.n.PreExecuteNormal(t.Context(), &open, 0, &raise)
	if err != nil {
		t.Fatal(err)
	}
	if requestAt(t, &low.Native, 1).Status != state.Reserved || requestAt(t, &high.Native, 1).Status != state.Rejected ||
		low.Native.Tree.Root() == high.Native.Tree.Root() || low.Execution.Block.Hash() == high.Execution.Block.Hash() {
		t.Fatal("raised bid must reduce available principal and change the execution hash")
	}
	parent := f.n.Head()
	raisedBytes, err := protocol.MarshalSSZ(&raise.CandidateInput)
	if err != nil {
		t.Fatal(err)
	}
	stale := protocol.Record{Open: open, Winner: protocol.SignedBid{Bid: protocol.Bid{SequencerIndex: 0, Amount: raise.BidGwei, ExecutionHash: low.Execution.Block.Hash()},
		Descriptor: protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, raisedBytes)}, OriginalInput: raisedBytes}
	if _, predicate, err := f.n.round().CheckCandidate(t.Context(), &stale); err != nil || predicate != consensus.InvalidExecutionHash {
		t.Fatalf("raised reveal with stale execution hash: %v", err)
	}
	if f.n.Head() != parent || f.n.native.ConsumedSequence != 0 {
		t.Fatal("pre-execution changed parent")
	}
	f.block(consensus.Offer{Index: 0, Signer: f.seq, Input: first}, consensus.Offer{Index: 0, Signer: f.seq, Input: raise})
	if f.n.head.ExecutionHash != high.Execution.Block.Hash() || f.n.head.ConsensusRoot != common.Hash(high.Native.Tree.Root()) || requestAt(t, f.n.native, 1).Status != state.Rejected {
		t.Fatal("installed result differs from raised candidate")
	}
	for _, tc := range []struct {
		input protocol.Quote
		hash  common.Hash
	}{{first, low.Execution.Block.Hash()}, {raise, high.Execution.Block.Hash()}} {
		body, raw, err := f.seq.Intent(1, protocol.BidSigning, protocol.FirstAttempt, tc.input.BidGwei)
		if err != nil {
			t.Fatal(err)
		}
		want, err := protocol.MarshalSSZ(&tc.input.CandidateInput)
		if err != nil {
			t.Fatal(err)
		}
		var bid protocol.Bid
		if err := protocol.UnmarshalSSZ(&bid, body); err != nil {
			t.Fatal(err)
		}
		desc := protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, want)
		delivery, decodeErr := protocol.DecodeCandidateDelivery(raw, desc)
		if decodeErr != nil || !bytes.Equal(delivery.OriginalInput, want) || bid.Amount != tc.input.BidGwei || bid.ExecutionHash != tc.hash || bid.Payload != protocol.PayloadCommitment(protocol.Hash(bid.AuctionID), desc, nil) {
			t.Fatalf("wrong durable bid at %d Gwei", tc.input.BidGwei)
		}
	}
	if f.el().GetBalance(beneficiary).CmpUint64(12*params.GWei) != 0 || len(f.steps[0].Withdrawals) != 0 || f.n.native.Members[0].BidBalanceGwei != 19988 {
		t.Fatal("raised bid settlement")
	}
	f.block(consensus.Offer{Index: 0, Signer: f.seq})
	if f.el().GetBalance(beneficiary).CmpUint64(12*params.GWei) != 0 || len(f.steps[1].Withdrawals) != 0 {
		t.Fatal("delayed bid payout")
	}
}

func TestRecommittedBeneficiary(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	f.normal()
	parent := f.n.Head()
	open, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	input := protocol.Quote{BidGwei: 1, Transactions: [][]byte{f.tx(3, common.HexToAddress("0xb001"), 1, "")}}
	raw, err := protocol.MarshalSSZ(&input.CandidateInput)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.n.PreExecuteNormal(t.Context(), &open, 1, &input)
	if err != nil {
		t.Fatal(err)
	}
	// Member 1 signs the actual execution result for member 2. Keep the bid,
	// selection and original input identical for both validator judgments.
	offer := f.committedCandidate(0, f.seq, raw, other.Execution.Block.Hash())
	penalty, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: []consensus.Offer{offer}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(penalty)
	if err != nil {
		t.Fatal(err)
	}
	if r.Open != open || r.Header.Kind != uint8(protocol.InvalidPayload) || r.Decision.Predicate != consensus.InvalidExecutionHash {
		t.Fatal("expected an execution hash penalty for the original Open")
	}
	actual, err := f.n.PreExecuteNormal(t.Context(), &open, 0, &input)
	if err != nil {
		t.Fatal(err)
	}
	if actual.Execution.Block.Coinbase() == other.Execution.Block.Coinbase() || actual.Execution.Block.Root() == other.Execution.Block.Root() {
		t.Fatal("distinct tip recipients must produce different execution states")
	}
	r.Header.Kind = uint8(protocol.Normal)
	r.Decision.Predicate = 0
	r.Header.ExecutionHash = other.Execution.Block.Hash()
	r.Header, err = f.n.round().Finalize(r, actual.Native, other.Execution, r.Decision, r.Header.Time)
	if err != nil {
		t.Fatal(err)
	}
	r.Signature = auctionTestSignature(t, f.val, protocol.ResultSigning, &r.Header)
	falseNormal, err := protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.replica.Import(t.Context(), falseNormal); err == nil || err.Error() != "signed candidate violates registered predicate" || f.replica.Head() != parent {
		t.Fatalf("recommitted NORMAL: %v", err)
	}
	f.installRecord(penalty)
	head := f.replica.Head()
	if head.H != parent.H+1 || head.E != parent.E || head.ExecutionHash != parent.ExecutionHash || head.ExecutionRoot != parent.ExecutionRoot || !f.replica.native.Members[0].SlashRestricted {
		t.Fatal("execution hash penalty must discipline member 1 and preserve the EL anchor")
	}
	step := &f.steps[1]
	step.FalseNormal = falseNormal
	step.WrongPayoutHeader, err = rlp.EncodeToBytes(other.Execution.Block.Header())
	if err != nil {
		t.Fatal(err)
	}
	// Reopen installed history before exporting the disputed execution.
	dir := t.TempDir()
	archive := installed(t, dir, f.n.image)
	for _, entry := range f.steps {
		if err := archive.Import(t.Context(), entry.Record); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenNode(dir, f.n.image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	material, err := reopened.ExportArchive(t.Context(), head.H)
	if err != nil || material.Candidate == nil || len(material.Header) != 0 || len(material.BAL) != 0 || crypto.Keccak256Hash(material.Candidate.Header) != actual.Execution.Block.Hash() {
		t.Fatal("missing isolated candidate after restart", err)
	}
	if !bytes.Equal(step.CandidateHeader, material.Candidate.Header) {
		t.Fatal("reopened penalty header differs")
	}
}

func TestRetainedPenaltyArchive(t *testing.T) {
	t.Parallel()
	f := newRequestNodes(t, testgenesis.Approved(t))
	for range 12 {
		f.normal()
	}
	parent := f.n.Head()
	raw, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: f.creationTransactions(1, 1000)})
	if err != nil {
		t.Fatal(err)
	}
	f.block(attributedOffer(f, raw, common.Hash{1}))
	penalty := f.n.Head()
	before, err := f.n.History().ExportArchive(t.Context(), penalty.H)
	if err != nil || before.Candidate == nil || len(before.Candidate.Requests) == 0 {
		t.Fatal("missing penalty requests", err)
	}
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1}})
	dir := t.TempDir()
	n := installed(t, dir, f.n.image)
	for _, entry := range f.steps[:penalty.H] {
		if err := n.Import(t.Context(), entry.Record); err != nil {
			t.Fatal(err)
		}
	}
	// Export from the published parent while the successor is being installed.
	view := n.History()
	done := make(chan error, 1)
	go func() {
		n.runtime.coordinator.Lock()
		defer n.runtime.coordinator.Unlock()
		done <- n.Import(t.Context(), f.steps[penalty.H].Record)
	}()
	during, err := view.ExportArchive(t.Context(), penalty.H)
	if installErr := <-done; installErr != nil || err != nil || !reflect.DeepEqual(before, during) || n.Head() != f.n.Head() {
		t.Fatal("archive and successor installation diverged", installErr, err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(dir, f.n.image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	// Model the post-rotation reader with a later base and no path state.
	// TestFinalizedStateRotation exercises the finalized checkpoint publication.
	view = n.History()
	backend := *view.installedBackend
	backend.base = &installedBase{Head: n.Head()}
	backend.trie, backend.db, backend.stateDB = nil, nil, nil
	view.installedBackend = &backend
	after, err := view.ExportArchive(t.Context(), penalty.H)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("retained penalty depends on reclaimed parent", err)
	}
	// With a nonzero import the parent has no local Replay.
	backend.historyBase = &installedBase{Head: parent, Source: sourceState{parentRoot: n.image.GenesisAnchorRoot()}}
	if got, err := view.ExportArchive(t.Context(), penalty.H); err != nil || !reflect.DeepEqual(before, got) {
		t.Fatal("retained penalty lost its imported publication", err)
	}
	if n.Head() != f.n.Head() || n.Head().E != penalty.E+1 || rawdb.ReadCanonicalHash(n.el, penalty.E+1) != n.Head().ExecutionHash || rawdb.HasHeader(n.el, crypto.Keccak256Hash(before.Candidate.Header), penalty.E+1) {
		t.Fatal("penalty candidate entered canonical history")
	}
	if err := n.PruneWitnesses(penalty.H, penalty.H); err != nil {
		t.Fatal(err)
	}
	if _, err := view.ExportArchive(t.Context(), penalty.H); err == nil {
		t.Fatal("exported a pruned penalty archive")
	}
	if found, err := n.cl.Has(storage.CandidateKey(penalty.H)); err != nil || found {
		t.Fatal("candidate outlived its Witness", err)
	}
}

func (f *requestHistory) committedCandidate(index uint64, signer *rolesigner.Signer, raw []byte, executionHash common.Hash, witnesses ...protocol.KeyRevealSidecar) consensus.Offer {
	offer := consensus.Offer{Index: index, Signer: signer}
	offer.Submit = func(_ context.Context, o protocol.Open, _ protocol.NativeSignature) (protocol.SignedBid, error) {
		d := protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, raw)
		id, err := o.AuctionID()
		if err != nil {
			return protocol.SignedBid{}, err
		}
		b := protocol.Bid{SequencerKeyID: f.n.native.Members[index].Key.KeyID, AuctionID: id, SequencerIndex: index, Amount: 1, Payload: protocol.PayloadCommitment(protocol.Hash(id), d, nil), ExecutionHash: executionHash}
		plan, err := f.n.PublicPlan(o.PublicationPlan)
		if err != nil {
			return protocol.SignedBid{}, err
		}
		sig, err := signer.SignBid(f.t.Context(), &o, plan, &b, raw, &f.clock)
		return protocol.SignedBid{Bid: b, Signature: sig, Descriptor: d}, err
	}
	offer.Deliver = func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
		return consensus.Delivery{OriginalInput: raw, KeyRevealWitnesses: witnesses}, nil
	}
	return offer
}

func (f *requestHistory) outcome(kind protocol.CommitResult, index uint64, signer *rolesigner.Signer, txs ...[]byte) {
	t := f.t
	t.Helper()
	offer := consensus.Offer{Index: index, Signer: signer, Input: protocol.Quote{BidGwei: 1, Transactions: txs}}
	switch kind {
	case protocol.NoReveal:
		offer.Deliver = func(ctx context.Context, s protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
			return consensus.Delivery{WindowClosed: true}, f.clock.WaitUntil(ctx, s.Selection.RevealDeadline)
		}
	case protocol.InvalidPayload:
		raw := []byte{0xff}
		offer = f.committedCandidate(index, signer, raw, common.Hash{})
	}
	parent := *f.replica.native
	members := maps.Clone(parent.Members)
	f.block(offer)
	if !reflect.DeepEqual(members, parent.Members) {
		t.Fatal("qualification modified parent members")
	}
	r, err := protocol.DecodeRecord(f.steps[len(f.steps)-1].Record)
	if err != nil {
		t.Fatal(err)
	}
	if protocol.CommitResult(r.Header.Kind) != kind {
		t.Fatalf("H=%d kind=%d, want %d", r.Header.Height, r.Header.Kind, kind)
	}
	switch kind {
	case protocol.NoReveal:
		if len(r.OriginalInput) != 0 || r.Header.Time < r.Selection.RevealDeadline || r.Decision.Predicate != 0 {
			t.Fatal("expected absence at the closed reveal window")
		}
	case protocol.InvalidPayload:
		if err := protocol.UnmarshalSSZ(new(protocol.CandidateInput), r.OriginalInput); !errors.Is(err, sszutils.ErrUnexpectedEOF) || !bytes.Equal(r.OriginalInput, []byte{0xff}) || r.Decision.Predicate != consensus.InvalidCandidateSSZ {
			t.Fatalf("expected truncated SSZ candidate: %v", err)
		}
	}
}

func TestSlashAndRestore(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	hub := f.n.frozen.Hub
	adminKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	minimum := func(amount uint64) []byte {
		return f.tx(4, hub, 0, "proposeAuctionParameters", hubAuctionParameters{amount, 200, 1000, 30000, 2000})
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(adminKey.PublicKey), 40000000, ""), minimum(18900))
	restore := func(index uint64) []byte { return f.tx(4, hub, 0, "restoreSequencer", index) }
	check := func(index, bond uint64, restricted, exiting bool) {
		t.Helper()
		m := f.replica.native.Members[index]
		if m.ActiveGwei != bond || m.SlashRestricted != restricted || m.Exiting != exiting || m.Exited || !m.Permission {
			t.Fatalf("H=%d member %d: %+v", f.n.head.H, index, m)
		}
	}
	f.outcome(protocol.InvalidPayload, 1, f.other)
	check(1, 18900, true, false)
	f.normal(restore(1), restore(1), minimum(18901), f.tx(3, common.HexToAddress("0xf7edc8fa1ecc32967f827c9043fcae6ba73afa5c"), 30000000, ""), f.tx(9, hub, 1, "topUp", uint64(1)))
	check(1, 18901, false, false)
	if requestAt(t, f.replica.native, 2).Status != state.Accepted || requestAt(t, f.replica.native, 3).Status != state.Rejected || f.n.native.MinBond != 18901 {
		t.Fatal("restoration or governance")
	}
	f.outcome(protocol.InvalidPayload, 0, f.seq)
	check(0, 18900, true, false)
	if !f.n.native.IsRegistered(0) || f.replica.native.Custody.PendingPenaltyGwei != 2101 {
		t.Fatal("lost registration")
	}
	f.outcome(protocol.Normal, 1, f.other, restore(0))
	check(0, 18900, false, false)
	if f.n.native.ValidateBid(0, 0) == nil {
		t.Fatal("underfunded member eligible")
	}
	f.outcome(protocol.Normal, 1, f.other, minimum(18900))
	if f.n.native.ValidateBid(0, 0) != nil {
		t.Fatal("restored member did not requalify")
	}
}

func TestPrincipalMaturityOrder(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	hub := f.n.frozen.Hub
	adminKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	delay := func(seconds uint64) []byte {
		return f.tx(4, hub, 0, "proposeRewardParameters", hubRewardParameters{1, 10, seconds})
	}
	recipient := common.HexToAddress("0xcafe")
	withdraw := func(amount uint64) []byte {
		return f.tx(3, hub, 0, "withdrawBond", uint64(0), recipient, amount)
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(adminKey.PublicKey), 40000000, ""), delay(60))
	f.normal(withdraw(11), delay(10))
	late := f.replica.CurrentHeader().Time + 60
	f.normal(withdraw(7))
	early := f.replica.CurrentHeader().Time + 10
	s := f.replica.native
	if requestAt(t, s, 2).MatureAt != late || requestAt(t, s, 4).MatureAt != early || early >= late {
		t.Fatal("maturity did not freeze at acceptance")
	}
	// Commit the second maturity at equality. Its sibling candidate ends one second earlier.
	open, err := f.replica.open(early-1, protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.replica.PreExecuteNormal(t.Context(), &open, 0, &protocol.Quote{BidGwei: 1})
	if err != nil || candidate.Native.Ledger.HeapSize != 2 || candidate.Native.Ledger.Meta.Tail != 0 {
		t.Fatal("premature maturity", err)
	}
	for _, step := range []struct {
		at, heap, tail, head, balance uint64
		seq, amount                   uint64
	}{
		{early, 1, 1, 0, 0, 0, 0}, {late - 1, 1, 1, 1, 7, 4, 7}, {late + 1, 0, 2, 1, 7, 0, 0}, {late + 4, 0, 2, 2, 18, 2, 11},
	} {
		f.clock = testClock(step.at)
		f.normal()
		f.captureAccessList()
		s := f.replica.native
		meta := s.Ledger.Meta
		if s.Ledger.HeapSize != step.heap || meta.Head != step.head || meta.Tail != step.tail || f.el().GetBalance(recipient).CmpUint64(step.balance*params.GWei) != 0 {
			t.Fatalf("at %d: heap=%d meta=%+v", step.at, s.Ledger.HeapSize, meta)
		}
		w := f.steps[len(f.steps)-1].Withdrawals
		if step.seq == 0 {
			if len(w) != 0 {
				t.Fatal("paid newly matured item")
			}
		} else if len(w) != 1 || w[0].Amount != step.amount || w[0].Address != recipient || requestAt(t, s, step.seq).Status != state.Paid {
			t.Fatal("wrong parent FIFO payment")
		}
	}
}

func verifyRetiredRoute(t *testing.T, n *Node, route protocol.SignedRoute, now uint64) {
	t.Helper()
	if err := n.RouteAuthority().VerifyRoute(route, route.Record.Peer, now); err == nil {
		t.Fatal("retired key still grants a current route")
	}
	raw, _, err := n.Export(n.head.H)
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	id, err := r.Selection.SelectionID()
	if err != nil {
		t.Fatal(err)
	}
	req := protocol.RecoveryRequest{Height: n.head.H, Auction: r.Winner.Bid.AuctionID, Selection: id, Route: route}
	original, err := n.RecoveryRecord(req, route.Record.Peer, now)
	if err != nil || !bytes.Equal(original, raw) {
		t.Fatalf("original responsibility: %v", err)
	}
	req.Selection[0] ^= 1
	if _, err = n.RecoveryRecord(req, route.Record.Peer, now); err == nil {
		t.Fatal("retired route authorized unrelated selection")
	}
}

func verifyRotationPublication(t *testing.T, parent, successor consensus.RouteAuthority, old *rolesigner.Signer, now uint64) {
	t.Helper()
	id := []byte("returning-validator")
	route, err := consensus.SignPeerRecord(t.Context(), old, parent.Instance, protocol.ValidatorRoute(), id, now+protocol.RouteLifetimeSeconds)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		at      uint64
		allowed bool
	}{
		{route.Record.Issued - 1, false}, {route.Record.Issued, true}, {route.Record.Expires - 1, true}, {route.Record.Expires, false},
	} {
		if got := parent.AllowsRegisteredRoute(&route.Record, tc.at); got != tc.allowed {
			t.Fatalf("registered route at %d: got %v, want %v", tc.at, got, tc.allowed)
		}
	}
	if err = parent.VerifyRoute(route, id, route.Record.Issued); err != nil {
		t.Fatalf("lagging gateway rejected rotation publisher: %v", err)
	}
	if successor.VerifyRoute(route, id, route.Record.Issued) == nil {
		t.Fatal("caught-up gateway authorized retired publisher")
	}
}

// Exercise each non-dynamic-fee envelope accepted by MeterDA against the signed replay.
func TestReplayTransactionEnvelopes(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	sender, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	authority, err := crypto.ToECDSA(common.LeftPadBytes([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	addr := crypto.PubkeyToAddress(authority.PublicKey)
	chain := f.n.config.ChainID
	price := big.NewInt(2_000_000_000)
	sign := func(tx types.TxData) []byte {
		t.Helper()
		signed, err := types.SignNewTx(sender, types.LatestSigner(f.n.config), tx)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := signed.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	setCode := func(nonce, authNonce uint64, target common.Address) []byte {
		t.Helper()
		auth, err := types.SignSetCode(authority, types.SetCodeAuthorization{ChainID: *uint256.MustFromBig(chain), Address: target, Nonce: authNonce})
		if err != nil {
			t.Fatal(err)
		}
		return sign(&types.SetCodeTx{ChainID: uint256.MustFromBig(chain), Nonce: nonce, GasFeeCap: uint256.MustFromBig(price), GasTipCap: uint256.NewInt(1), Gas: 8_000_000, To: addr, Value: uint256.NewInt(0), AuthList: []types.SetCodeAuthorization{auth}})
	}
	initial := new(uint256.Int).Set(f.el().GetBalance(addr))
	target := crypto.PubkeyToAddress(sender.PublicKey)
	f.normal(sign(&types.LegacyTx{To: &addr, Gas: 8_000_000, GasPrice: price, Value: big.NewInt(1)}),
		sign(&types.AccessListTx{ChainID: chain, Nonce: 1, To: &addr, Gas: 8_000_000, GasPrice: price, Value: big.NewInt(1), AccessList: types.AccessList{{Address: addr}}}),
		setCode(2, 0, target))
	if got := f.el().GetCode(addr); !bytes.Equal(got, types.AddressToEIP7702Delegation(target)) {
		t.Fatalf("delegated code %x", got)
	}
	f.normal(setCode(3, 1, common.Address{}))
	db := f.el()
	if len(db.GetCode(addr)) != 0 || db.GetNonce(addr) != 2 || !db.GetBalance(addr).Eq(new(uint256.Int).AddUint64(initial, 2)) {
		t.Fatalf("delegation clear: code %x, nonce %d, balance delta %s", db.GetCode(addr), db.GetNonce(addr), new(uint256.Int).Sub(db.GetBalance(addr), initial))
	}
	// A legal zero DA price preserves the Vault balance while geth still reads its account.
	f.nonce[3] = 4
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40000000, ""),
		f.tx(4, f.n.frozen.Hub, 0, "proposeDAPricing", hubDAPricing{1, 1, 1, 0, 0}))
	vault := f.n.frozen.OperationsVault
	before := new(uint256.Int).Set(f.el().GetBalance(vault))
	f.normal(f.tx(3, addr, 1, ""))
	if f.n.daPrice() != 0 || !before.Eq(f.el().GetBalance(vault)) {
		t.Fatal("zero DA price changed vault balance")
	}

}

func TestFinalizedKeyRotationRecovery(t *testing.T) {
	t.Parallel()
	f := newRequestNodes(t, testgenesis.Approved(t))
	next := validatorSigner(t, t.TempDir(), 7)
	t.Cleanup(func() { _ = next.Close() })
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 30000000, ""),
		f.tx(4, f.n.frozen.Hub, 0, "appointValidator", fixtureAddress(next), f.revealPayment(4, f.keyID(next.PublicKey()))))
	reveal := f.reveal(1, fixtureFor(next).key)
	f.withReveals([]revealFixture{reveal})
	f.val = next
	f.normal()
	last := validatorSigner(t, t.TempDir(), 8)
	t.Cleanup(func() { _ = last.Close() })
	f.normal(f.tx(4, f.n.frozen.Hub, 0, "appointValidator", fixtureAddress(last), f.revealPayment(4, f.keyID(last.PublicKey()))))
	second := f.reveal(2, fixtureFor(last).key)
	f.withReveals([]revealFixture{second})
	f.val = last
	f.normal()
	recovered := checkCommitmentOnlyKeyReplay(t, f, []revealFixture{reveal, second})
	retired := next.Key().Record(protocol.NetworkInstanceID(f.n.image.NetworkInstanceID()))
	if _, err := recovered.PublicKey(retired); !errors.Is(err, protocol.ErrPublicKeyUnavailable) {
		t.Fatalf("active-key recovery unexpectedly included the intermediate Validator: %v", err)
	}
	underRetired, err := protocol.DecodeRecord(f.steps[2].Record)
	if err != nil {
		t.Fatal(err)
	}
	if err := recovered.CheckInstalledRecordHeader(underRetired); err != nil {
		t.Fatalf("verify the retired Validator's header using the signed archive: %v", err)
	}
	missing, err := recovered.History().MissingReplayPublicKeys()
	if err != nil || !slices.Contains(missing, retired) {
		t.Fatalf("historical replay recovery did not find the retired Validator: %v, %v", missing, err)
	}
	for _, key := range missing {
		raw, err := f.replica.PublicKey(key)
		if err != nil {
			t.Fatal(err)
		}
		if err := recovered.RetainPublicKey(key, raw); err != nil {
			t.Fatal(err)
		}
	}
	if missing, err := recovered.History().MissingReplayPublicKeys(); err != nil || len(missing) != 0 {
		t.Fatalf("registered keys still missing after exact recovery: %v, %v", missing, err)
	}
	var snap chainsnapshot.Snapshot
	if err := snap.CaptureNative(*recovered.native); err != nil {
		t.Fatal(err)
	}
	var original chainsnapshot.Snapshot
	if err := original.CaptureNative(*f.replica.native); err != nil {
		t.Fatal(err)
	}
	want, err := original.RegisteredKeys()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := snap.RegisteredKeys()
	if err != nil || !slices.Equal(keys, want) || !slices.Contains(keys, retired) {
		t.Fatal("snapshot omitted a registered or retired key", err)
	}
	for _, ref := range keys {
		raw, err := recovered.PublicKey(ref)
		if err != nil {
			t.Fatal(err)
		}
		snap.PublicKeys = append(snap.PublicKeys, chainsnapshot.PublicKeyOpening{Key: ref, PublicKey: raw})
	}
	if err := recovered.restoreSnapshotPublicKeys(&snap); err != nil {
		t.Fatal(err)
	}
	snap.PublicKeys = slices.DeleteFunc(snap.PublicKeys, func(o chainsnapshot.PublicKeyOpening) bool { return o.Key == retired })
	if err := recovered.restoreSnapshotPublicKeys(&snap); err == nil {
		t.Fatal("snapshot missing a retired validator key passed import")
	}
	if err := recovered.CheckInstalledHeader(protocol.SignedHeader{Header: underRetired.Header, Signature: underRetired.Signature}); err != nil {
		t.Fatalf("verify a historical result from the recovered retired Validator: %v", err)
	}
}

func TestTransactionCountBeforeDeliveryWitnesses(t *testing.T) {
	for _, count := range []int{4096, 4097} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			f := newRequestNodes(t, testgenesis.Approved(t))
			f.normal(f.creationTransactions(1, 1000)...)
			refs, _ := revealInputs(t, f.n.image.NetworkInstanceID(), f.creationReveals(1, 1))
			raw, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: make([][]byte, count), KeyReveals: refs})
			if err != nil {
				t.Fatal(err)
			}
			parent := f.n.Head()
			offer := f.committedCandidate(0, f.seq, raw, common.Hash{})
			signed, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: []consensus.Offer{offer}})
			_, stored, readErr := f.val.ReceivedDelivery(parent.H+1, 0)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if count == 4096 {
				if !errors.Is(err, protocol.ErrKeyRevealUnavailable) || stored != nil {
					t.Fatalf("missing sidecar at limit: stored %t, err %v", stored != nil, err)
				}
				return
			}
			if err != nil || stored == nil {
				t.Fatalf("over-count delivery not persisted: %v", err)
			}
			r, err := protocol.DecodeRecord(signed)
			if err != nil || r.Decision.Predicate != consensus.InvalidTransactionCount || len(r.KeyRevealWitnesses) != 0 {
				t.Fatal("wrong penalty for missing sidecar above limit", err)
			}
			f.installRecord(signed)
			if f.n.Head().ExecutionHash != parent.ExecutionHash || requestAt(t, f.n.native, 1).Status != state.PendingKey {
				t.Fatal("count penalty changed execution or consumed pending request")
			}
		})
	}
}

func TestUnavailableKeyRevealCannotSettleDelivery(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	next, err := crypto.ToECDSA(common.Hash{31: 9}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 30000000, ""),
		f.tx(4, f.n.frozen.Hub, 0, "appointValidator", fixtureAddress(f.other), f.revealPayment(4, f.keyID(testkeys.PublicKey(next)))))
	refs, witnesses := revealInputs(t, f.n.image.NetworkInstanceID(), []revealFixture{f.reveal(1, next)})
	raw, err := protocol.MarshalSSZ(&protocol.CandidateInput{KeyReveals: refs})
	if err != nil {
		t.Fatal(err)
	}
	parent := f.n.Head()
	substitute := witnesses[0]
	substitute.Proof = bytes.Clone(substitute.Proof)
	substitute.Proof[0] ^= 1
	for _, sidecars := range [][]protocol.KeyRevealSidecar{nil, {substitute}} {
		offer := f.committedCandidate(0, f.seq, raw, common.Hash{}, sidecars...)
		if _, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: []consensus.Offer{offer}}); !errors.Is(err, protocol.ErrKeyRevealUnavailable) {
			t.Fatalf("unavailable witness produced a delivery judgment: %v", err)
		}
		_, received, err := f.val.ReceivedDelivery(parent.H+1, 0)
		if err != nil || received != nil || f.n.Head() != parent || requestAt(t, f.n.native, 1).Status != state.PendingKey {
			t.Fatalf("unavailable witness changed history or durably closed the round: %v", err)
		}
	}
}

func TestInvalidKeyReveal(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	count := protocol.MaxKeyRevealsPerCandidate
	f.normal(f.creationTransactions(count, 1000)...)
	queued := f.n.Head()
	escrow := f.n.frozen.Escrow
	unit := big.NewInt(1000 * params.GWei)
	deposits := uint256.MustFromBig(new(big.Int).Mul(unit, big.NewInt(int64(count))))
	f.normal() // No preimages delivered at H2.
	parent := f.n.Head()
	if parent.H != queued.H+1 || parent.E != queued.E+1 || !f.el().GetBalance(escrow).Eq(deposits) {
		t.Fatal("omitted reveals did not produce a NORMAL height retaining escrow")
	}
	for i := range count {
		if requestAt(t, f.replica.native, uint64(i+1)).Status != state.PendingKey {
			t.Fatalf("omitted reveal resolved request %d", i+1)
		}
	}
	good := f.creationReveals(1, count)
	custody := f.n.native.Custody
	member := f.n.native.Members[1]
	bad := slices.Clone(good)
	last := &bad[len(bad)-1]
	last.Proof = bytes.Clone(last.Proof)
	last.Proof[0] ^= 1
	refs, witnesses := revealInputs(t, f.n.image.NetworkInstanceID(), bad)
	input := protocol.Quote{BidGwei: 1, KeyReveals: refs, Transactions: [][]byte{{}}}
	size, err := protocol.SizeSSZ(&input.CandidateInput)
	if err != nil {
		t.Fatal(err)
	}
	input.Transactions[0] = make([]byte, protocol.MinCandidateBytes-size)
	raw, err := protocol.MarshalSSZ(&input.CandidateInput)
	if err != nil || len(raw) != protocol.MinCandidateBytes {
		t.Fatalf("maximum candidate size %d: %v", len(raw), err)
	}
	f.block(f.committedCandidate(1, f.other, raw, common.Hash{}, witnesses...))
	step := f.steps[2]
	r, err := protocol.DecodeRecord(step.Record)
	if err != nil {
		t.Fatal(err)
	}
	if protocol.CommitResult(r.Header.Kind) != protocol.InvalidPayload || r.Decision.Predicate != consensus.InvalidKeyReveal || !bytes.Equal(r.OriginalInput, raw) {
		t.Fatal("missing attributed KeyReveal penalty")
	}
	if fault, _ := r.Decision.KeyRevealFault(); fault == nil || *fault != (protocol.KeyRevealFaultLocator{Index: 15, Stage: protocol.KeyRevealFaultPoP}) {
		t.Fatalf("incorrect first KeyReveal fault: %+v", fault)
	}
	inputs, err := r.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	archived, err := storage.ReadSignedRecord(f.replica.cl, r.Header.Height)
	if err != nil || !bytes.Equal(archived, step.Record) {
		t.Fatalf("penalty did not preserve the exact invalid opening: %v", err)
	}
	network := protocol.NetworkInstanceID(f.n.image.NetworkInstanceID())
	for _, ref := range refs {
		if _, err := storage.ReadArchivedKeyRevealPoP(f.replica.cl, network, ref, r.Header.Height); !errors.Is(err, protocol.ErrKeyRevealUnavailable) {
			t.Fatalf("penalty witness entered the NORMAL PoP archive: %v", err)
		}
	}
	f.steps[2].AuthStatementRoots, err = inputs.Public().AuthRoots()
	if err != nil || len(f.steps[2].AuthStatementRoots) != protocol.MaxReplaySignatures+16 {
		t.Fatalf("incorrect authentication for predicate 3: %v", err)
	}
	archive, err := f.replica.ExportArchive(t.Context(), r.Header.Height)
	if err != nil {
		t.Fatal(err)
	}
	var sidecars []protocol.KeyRevealSidecar
	if err := protocol.UnmarshalSSZ(&sidecars, archive.KeyRevealWitnesses); err != nil || len(sidecars) != len(bad) {
		t.Fatalf("archived PoP witnesses: %v", err)
	}
	for i, sidecar := range sidecars {
		if !bytes.Equal(sidecar.PublicKey, bad[i].PublicKey) || !bytes.Equal(sidecar.Proof, bad[i].Proof) || sidecar.Reveal.Sequence != bad[i].Sequence {
			t.Fatalf("changed witness for reveal index %d", i)
		}
	}
	after := f.replica.native
	slash := (member.ActiveGwei*after.SlashBPS + 9999) / 10000
	custody.BidBalanceGwei--
	custody.BondGwei -= slash
	custody.PendingPenaltyGwei += slash + 1
	if f.replica.Head().H != parent.H+1 || f.replica.Head().E != parent.E || f.replica.Head().ExecutionHash != parent.ExecutionHash ||
		f.replica.Head().ExecutionRoot != parent.ExecutionRoot || after.Custody != custody ||
		after.Members[1].ActiveGwei != member.ActiveGwei-slash || !after.Members[1].SlashRestricted ||
		!f.el().GetBalance(escrow).Eq(deposits) {
		t.Fatal("penalty changed execution or failed to charge the winner exactly once")
	}
	for _, reveal := range good {
		if requestAt(t, after, reveal.Sequence).Status != state.PendingKey {
			t.Fatal("penalty consumed pending request", reveal.Sequence)
		}
	}

	manifest, blobs, err := da.BuildBatch([][]byte{step.Record}, f.n.image.Schedule, f.n.image.GenesisAnchorRoot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := da.RecoverBatch(manifest, blobs, f.n.image.Schedule, f.n.image.GenesisAnchorRoot())
	if err != nil || len(restored) != 1 || !sameReplayBytes(restored[0], step.Record) {
		t.Fatal("Proven Replay lost committed penalty evidence", err)
	}
	treasury := f.n.frozen.Treasury
	settled := new(uint256.Int).AddUint64(f.el().GetBalance(treasury), (slash+1)*params.GWei)
	f.withReveals(good[:1])
	deposits.Sub(deposits, uint256.MustFromBig(unit))
	if requestAt(t, f.replica.native, 1).Status != state.Accepted || requestAt(t, f.replica.native, 2).Status != state.PendingKey ||
		f.replica.native.Custody.PendingPenaltyGwei != 0 || !f.el().GetBalance(treasury).Eq(settled) || !f.el().GetBalance(escrow).Eq(deposits) {
		t.Fatal("next NORMAL failed to settle or resolve the pending request independently")
	}
	active := state.RequestContext{SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Version), Parent: f.replica.native, Hub: f.n.frozen.Hub, Instance: f.n.image.NetworkInstanceID()}
	goodRefs, goodWitnesses := revealInputs(t, f.n.image.NetworkInstanceID(), good[:1])
	if err := active.AuthenticateKeyRevealCommitments(goodRefs, goodWitnesses); !errors.Is(err, state.ErrInvalidKeyReveal) {
		t.Fatalf("repeated terminal sequence: %v", err)
	}
	verifier := installed(t, t.TempDir(), f.n.image)
	t.Cleanup(func() {
		if err := verifier.Close(); err != nil {
			t.Error(err)
		}
	})
	for i := range f.steps {
		switch i + 1 {
		case 2, 4:
			checkFalseKeyRevealPenalty(t, verifier, &f.steps[i])
		case 3:
			checkKeyRevealEvidence(t, verifier, r, step, good)
			altered := *r
			altered.Decision.Evidence = protocol.DecisionEvidence{Variant: protocol.KeyRevealFaultEvidenceSelector, Data: protocol.KeyRevealFaultLocator{Index: 14, Stage: protocol.KeyRevealFaultPoP}}
			altered.Header.BodyRoot, err = altered.BodyRoot()
			if err != nil {
				t.Fatal(err)
			}
			altered.Signature = auctionTestSignature(t, f.val, protocol.ResultSigning, &altered.Header)
			f.steps[i].WrongKeyRevealFault, err = protocol.MarshalSSZ(&altered)
			if err != nil {
				t.Fatal(err)
			}
			before := verifier.Head()
			if err := verifier.Import(t.Context(), f.steps[i].WrongKeyRevealFault); err == nil || err.Error() != "result body differs from replay" || before != verifier.Head() {
				t.Fatalf("import with incorrect fault locator: %v", err)
			}
			uncommitted := altered
			uncommitted.Header = r.Header
			if _, err := uncommitted.NativeReplay(); err == nil {
				t.Fatal("accepted mismatched fault locator commitment")
			}
			// A committed PoP outcome is checked by the independent signature
			// relation. Sequence order is observable in conditional State replay.
			altered.Decision.Evidence.Data = protocol.KeyRevealFaultLocator{Index: 14, Stage: protocol.KeyRevealFaultSequence}
			altered.Header.BodyRoot, err = altered.BodyRoot()
			if err != nil {
				t.Fatal(err)
			}
			inputs, err := altered.NativeReplay()
			if err != nil {
				t.Fatal(err)
			}

			if _, err := verifier.working().verificationRound().ReplayConditional(t.Context(), &inputs); err == nil {
				t.Fatalf("finalized replay with incorrect fault locator: %v", err)
			}
		}
		if err := verifier.Import(t.Context(), f.steps[i].Record); err != nil {
			t.Fatalf("valid history at H=%d after rejected alternatives: %v", i+1, err)
		}
	}

	checkPrunedKeyRevealPenalty(t, verifier, f.steps, goodRefs[0], f.replica.native.Custody)

	// Its proof is still valid, but the request accepted at H4 is terminal.
	terminal, err := protocol.MarshalSSZ(&protocol.CandidateInput{KeyReveals: goodRefs})
	if err != nil {
		t.Fatal(err)
	}
	installed := f.replica.Head()
	activeBond := f.replica.native.Members[0].ActiveGwei
	f.block(f.committedCandidate(0, f.seq, terminal, common.Hash{}))
	repeated, err := protocol.DecodeRecord(f.steps[4].Record)
	if err != nil {
		t.Fatal(err)
	}
	if protocol.CommitResult(repeated.Header.Kind) != protocol.InvalidPayload || repeated.Decision.Predicate != consensus.InvalidKeyReveal ||
		f.replica.Head().E != installed.E || f.replica.Head().ExecutionHash != installed.ExecutionHash ||
		f.replica.native.Members[0].ActiveGwei != activeBond-slash || f.replica.native.Custody.PendingPenaltyGwei != slash+1 ||
		requestAt(t, f.replica.native, 1).Status != state.Accepted || requestAt(t, f.replica.native, 2).Status != state.PendingKey ||
		!f.el().GetBalance(escrow).Eq(deposits) {
		t.Fatal("repeating a terminal reveal did not preserve execution and request dispositions")
	}
	checkCommitmentOnlyKeyReplay(t, f, bad)

}

// The range has been authenticated by the native fixture. This covers the
// deterministic half of finalized replay independently of Ethereum finality.
func checkCommitmentOnlyKeyReplay(t *testing.T, f *requestHistory, detached []revealFixture) *Node {
	t.Helper()
	destination := t.TempDir()
	recovered := installed(t, destination, f.n.image)
	schedule := f.n.image.Schedule
	clearKeys := func(n *Node) {
		t.Helper()
		rows := n.cl.NewIterator([]byte("public-key/"), nil)
		var keys [][]byte
		for rows.Next() {
			keys = append(keys, bytes.Clone(rows.Key()))
		}
		err := rows.Error()
		rows.Release()
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range keys {
			if err := n.cl.Delete(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	clearKeys(recovered)
	signedRecovery := installed(t, t.TempDir(), f.n.image)
	t.Cleanup(func() { _ = signedRecovery.Close() })
	clearKeys(signedRecovery)
	for i, step := range f.steps {
		manifest, blobs, err := da.BuildBatch([][]byte{step.Record}, schedule, f.n.image.GenesisAnchorRoot(), nil)
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := da.RecoverBatch(manifest, blobs, schedule, f.n.image.GenesisAnchorRoot())
		if err != nil || len(inputs) != 1 {
			t.Fatalf("open commitment-only DA carrier: %v", err)
		}
		input := &inputs[0]
		raw, err := input.MarshalSSZ()
		if err != nil {
			t.Fatal(err)
		}
		for _, reveal := range detached {
			if bytes.Contains(raw, reveal.PublicKey) || bytes.Contains(raw, reveal.Proof) {
				t.Fatalf("raw key or proof published at H%d", input.Header().Height)
			}
		}
		record, err := protocol.DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
		}
		var original []byte
		if input.Kind() == protocol.InvalidPayload {
			before := recovered.Head()
			if err := recovered.ApplyPublishedReplay(t.Context(), input, publication.PenaltyRange{}, nil); !errors.Is(err, protocol.ErrMissingCandidate) || recovered.Head() != before {
				t.Fatalf("public penalty without approval at H%d: %v", input.Header().Height, err)
			}
			// Restore only the unsigned candidate. Public keys and PoP sidecars
			// stay detached throughout conditional replay.
			original = record.OriginalInput
		}
		full, err := input.OpenNative(original)
		if err != nil {
			t.Fatal(err)
		}
		if err := recovered.ApplyAcceptedReplay(t.Context(), &full); err != nil {
			t.Fatalf("replay H%d without key preimages: %v", input.Header().Height, err)
		}
		if i == 0 || i == len(f.steps)-1 {
			if err := signedRecovery.Import(t.Context(), step.Record); err != nil {
				t.Fatalf("import signed H%d through its attached role keys: %v", input.Header().Height, err)
			}
		} else if err := signedRecovery.ApplyAcceptedReplay(t.Context(), &full); err != nil {
			t.Fatalf("replay unsigned prefix H%d before signed successor: %v", input.Header().Height, err)
		}
		if _, err := recovered.History().VerifyInstalledRecord(input.Header().Height, step.Record); err != nil {
			t.Fatalf("verify signed carrier over recovered H%d: %v", input.Header().Height, err)
		}
		if len(record.KeyRevealWitnesses) != 0 {
			for _, tc := range []struct {
				name   string
				mutate func(*protocol.Record)
			}{
				{"missing Sidecar", func(r *protocol.Record) { r.KeyRevealWitnesses = nil }},
				{"substituted key", func(r *protocol.Record) { r.KeyRevealWitnesses[0].PublicKey[0] ^= 1 }},
				{"substituted PoP", func(r *protocol.Record) { r.KeyRevealWitnesses[0].Proof[0] ^= 1 }},
				{"substituted signer key", func(r *protocol.Record) { r.SignerKeys[0].PublicKey[0] ^= 1 }},
			} {
				bad, err := protocol.DecodeRecord(step.Record)
				if err != nil {
					t.Fatal(err)
				}
				tc.mutate(bad)
				wire, err := protocol.MarshalSSZ(bad)
				if err != nil {
					t.Fatal(err)
				}
				for _, existing := range []*Node{signedRecovery, recovered} {
					if _, err := existing.History().VerifyInstalledRecord(input.Header().Height, wire); err == nil {
						t.Fatalf("verified %s over installed H%d", tc.name, input.Header().Height)
					}
				}
			}
		}
	}
	if recovered.Head() != f.replica.Head() || signedRecovery.Head() != f.replica.Head() {
		t.Fatal("unsigned replay did not reproduce both roots and block identities")
	}
	for _, row := range recovered.native.Tree.LedgerLeaves() {
		if row.Namespace == state.KeyRecordNamespace && len(row.Data) != 34 {
			t.Fatal("non-commitment key record stored in CL")
		}
	}
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
	if reopened, err := OpenNode(destination, f.n.image); err == nil {
		_ = reopened.Close()
		t.Fatal("reopened a bare commitment without range authentication")
	}
	// The fixture has no Ethereum finality. Install the same unsigned inputs
	// under the independently derived test signature journal, then withhold
	// key preimages before restart. The proof must not replace live keys.
	destination = t.TempDir()
	proven := installed(t, destination, f.n.image)
	verifier, artifact, load := installedTestRange(t, f.replica, 1, f.replica.Head().H)
	if err := proven.InstallSignatureRange(t.Context(), verifier, &artifact, func(h uint64) (EvidenceHeight, error) {
		input, err := load(h)
		if err != nil || protocol.CommitResult(input.Record.Public().Header().Kind) != protocol.Normal {
			return input, err
		}
		claims, err := input.Record.Public().KeyRevealAuthStatements()
		if err != nil {
			return input, err
		}
		input.Keys = make(map[protocol.Hash]protocol.SigningKey)
		for _, claim := range claims {
			ref := protocol.KeyRecord{Algorithm: claim.Algorithm, KeyID: claim.Context.KeyID}
			raw, err := f.replica.PublicKey(ref)
			if err != nil {
				return input, err
			}
			input.Keys[ref.KeyID] = protocol.SigningKey{Algorithm: ref.Algorithm, PublicKey: raw}
		}
		return input, nil
	}); err != nil {
		t.Fatal(err)
	}
	clearKeys(proven)
	if err := proven.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := OpenNode(destination, f.n.image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recovered.Close() })
	if recovered.Head() != f.replica.Head() {
		t.Fatal("commitment-only history could not reopen")
	}
	if _, err := recovered.Produce(t.Context(), &f.clock, f.val, f.seq, protocol.Quote{BidGwei: 1}); !errors.Is(err, storage.ErrPublicKeyUnavailable) {
		t.Fatalf("live production without key material: %v", err)
	}
	for _, ref := range recovered.MissingActivePublicKeys() {
		key, err := f.replica.PublicKey(ref)
		if err != nil {
			t.Fatal(err)
		}
		if err := recovered.RetainPublicKey(ref, key); err != nil {
			t.Fatal(err)
		}
	}
	if len(recovered.MissingActivePublicKeys()) != 0 {
		t.Fatal("restoring exact public keys did not open the live gate")
	}
	open, err := recovered.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	signed := protocol.SignedOpen{Open: open, Signature: auctionTestSignature(t, f.val, protocol.OpenSigning, &open)}
	if err := recovered.round().VerifyOpen(&signed); err != nil {
		t.Fatalf("recovered parent could not verify its current Validator: %v", err)
	}
	return recovered
}

func TestRejectedKeyRevealReplay(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	const sequence = 2
	const winner = 1
	const depositGwei = 1000
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	transactions := [][]byte{f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, "")}
	transactions = append(transactions, f.createSequencer(40, 10, depositGwei)...)
	transactions = append(transactions, f.createSequencer(41, 10, depositGwei)...)
	f.normal(transactions...)
	for _, seq := range []uint64{1, sequence} {
		if requestAt(t, f.replica.native, seq).Status != state.PendingKey {
			t.Fatalf("creation %d did not enter PendingKey", seq)
		}
	}
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{10}, 32))
	if err != nil {
		t.Fatal(err)
	}
	reveal := f.reveal(sequence, key)
	roles := len(f.replica.native.Members)
	f.withReveals([]revealFixture{f.reveal(1, key), reveal})
	resolved, err := protocol.DecodeRecord(f.steps[1].Record)
	if err != nil {
		t.Fatal(err)
	}
	network := protocol.NetworkInstanceID(f.n.image.NetworkInstanceID())
	if len(resolved.KeyRevealWitnesses) != 2 {
		t.Fatal("missing accepted or rejected opening")
	}
	for _, sidecar := range resolved.KeyRevealWitnesses {
		ref := sidecar.Reveal
		key, err := storage.NewPublicKeyStore(f.replica.cl, network).Get(ref.Algorithm, ref.KeyID)
		if err != nil || !bytes.Equal(key, sidecar.PublicKey) {
			t.Fatalf("missing stored key for request %d: %v", ref.Sequence, err)
		}
		pop, err := storage.ReadArchivedKeyRevealPoP(f.replica.cl, network, ref, resolved.Header.Height)
		if err != nil || !bytes.Equal(pop, sidecar.Proof) {
			t.Fatalf("missing stored proof for request %d: %v", ref.Sequence, err)
		}
		if _, err := storage.ReadArchivedKeyRevealPoP(f.replica.cl, network, ref, resolved.Header.Height-1); !errors.Is(err, protocol.ErrKeyRevealUnavailable) {
			t.Fatalf("PoP available before installation: %v", err)
		}
	}
	archived, err := storage.ReadSignedRecord(f.replica.cl, resolved.Header.Height)
	if err != nil || !bytes.Equal(archived, f.steps[1].Record) {
		t.Fatalf("NORMAL reconstruction omitted the rejected request: %v", err)
	}
	rejected := requestAt(t, f.replica.native, sequence)
	deposit := uint256.NewInt(depositGwei * params.GWei)
	if protocol.CommitResult(resolved.Header.Kind) != protocol.Normal || rejected.Status != state.Rejected ||
		requestAt(t, f.replica.native, 1).Status != state.Accepted || len(f.replica.native.Members) != roles+1 ||
		f.replica.native.Custody.PendingPenaltyGwei != 0 || !f.el().GetBalance(f.n.frozen.Escrow).Eq(deposit) {
		t.Fatal("valid second reveal did not produce a business rejection with refundable principal")
	}

	parent := f.replica.Head()
	prior := f.replica.native.Members[winner]
	slash := (prior.ActiveGwei*f.replica.native.SlashBPS + 9999) / 10000
	repeatedRefs, _ := revealInputs(t, f.n.image.NetworkInstanceID(), []revealFixture{reveal})
	replayed, err := protocol.MarshalSSZ(&protocol.CandidateInput{KeyReveals: repeatedRefs})
	if err != nil {
		t.Fatal(err)
	}
	f.block(f.committedCandidate(winner, f.other, replayed, common.Hash{}))
	step := f.steps[2]
	repeated, err := protocol.DecodeRecord(step.Record)
	if err != nil {
		t.Fatal(err)
	}
	after := f.replica.Head()
	if protocol.CommitResult(repeated.Header.Kind) != protocol.InvalidPayload || repeated.Decision.Predicate != consensus.InvalidKeyReveal ||
		!bytes.Equal(repeated.OriginalInput, replayed) || after.H != parent.H+1 || after.E != parent.E ||
		after.ExecutionHash != parent.ExecutionHash || after.ExecutionRoot != parent.ExecutionRoot ||
		f.replica.native.Members[winner].ActiveGwei != prior.ActiveGwei-slash || f.replica.native.Custody.PendingPenaltyGwei != slash+1 ||
		requestAt(t, f.replica.native, sequence) != rejected || !f.el().GetBalance(f.n.frozen.Escrow).Eq(deposit) {
		t.Fatal("replay of Rejected request did not yield the attributed slash and preserve the request")
	}

	var witness consensus.Witness
	if err := rlp.DecodeBytes(step.Witness, &witness); err != nil {
		t.Fatal(err)
	}
	var domain [32]byte
	copy(domain[:], "METIS_STATE_KEY")
	requestPath := func(namespace uint16) protocol.Hash {
		return protocol.Hash(crypto.Keccak256Hash(domain[:], f.n.image.NetworkInstanceID().Bytes(),
			binary.LittleEndian.AppendUint16(nil, namespace), binary.LittleEndian.AppendUint64(nil, sequence)))
	}
	statusPath, pendingPath := requestPath(state.RequestRecordNamespace), requestPath(state.PendingKeyNamespace)
	status := slices.IndexFunc(witness.Proof.Leaves, func(leaf state.OpenedLeaf) bool { return leaf.Path == statusPath })
	if status < 0 || slices.ContainsFunc(witness.Proof.Leaves, func(leaf state.OpenedLeaf) bool { return leaf.Path == pendingPath }) {
		t.Fatal("penalty witness must open the rejected status without the pending-request path")
	}
	witness.Proof.Leaves[status].Data = nil
	opened, err := witness.NativeParent(f.n.image)
	if err != nil {
		t.Fatal(err)
	}
	request := state.RequestContext{SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Version), Parent: &opened, Hub: f.n.frozen.Hub, Instance: f.n.image.NetworkInstanceID()}
	refs, witnesses := revealInputs(t, f.n.image.NetworkInstanceID(), []revealFixture{reveal})
	if err := request.AuthenticateKeyRevealCommitments(refs, witnesses); !errors.Is(err, sszutils.ErrUnexpectedEOF) {
		t.Fatalf("withheld rejected status did not stop verification: %v", err)
	}
}

func checkFalseKeyRevealPenalty(t *testing.T, verifier *Node, step *requestStep) {
	t.Helper()
	r, err := protocol.DecodeRecord(step.Record)
	if err != nil {
		t.Fatal(err)
	}
	parent := verifier.Head()
	native, err := verifier.native.ApplyDiscipline(r.Winner.Bid.SequencerIndex, r.Winner.Bid.Amount, r.Header.Time, protocol.InvalidPayload)
	if err != nil {
		t.Fatal(err)
	}
	// Retain the valid candidate and winning Bid. Give the false judgment a
	// valid Validator signature and the roots of the claimed slash transition.
	r.Decision.Predicate = consensus.InvalidKeyReveal
	r.Decision.Evidence = protocol.DecisionEvidence{Variant: protocol.KeyRevealFaultEvidenceSelector, Data: protocol.KeyRevealFaultLocator{Stage: protocol.KeyRevealFaultPoP}}
	r.Header.ExecutionHash = parent.ExecutionHash
	r.Header.Kind = uint8(protocol.InvalidPayload)
	r.Header.ExecutionHash = parent.ExecutionHash
	r.Header.ConsensusRoot = common.Hash(native.Tree.Root())
	r.Header.BodyRoot, err = r.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	digest, err := protocol.SigningDigest(protocol.ResultSigning, &r.Header)
	if err != nil {
		t.Fatal(err)
	}
	r.Signature, err = (testkeys.Key{Private: key}).SignDigest(t.Context(), common.Hash(digest))
	if err != nil {
		t.Fatal(err)
	}
	step.FalseKeyRevealPenalty, err = protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	var witness consensus.Witness
	if err := rlp.DecodeBytes(step.Witness, &witness); err != nil {
		t.Fatal(err)
	}
	// A false KeyReveal ruling needs no candidate execution or EL state proof.
	// Retain the parent headers that authenticate the Open and its execution time.
	witness.EL.Codes = nil
	witness.EL.State = nil
	parentOnly, err := rlp.EncodeToBytes(&witness)
	if err != nil {
		t.Fatal(err)
	}
	const reason = "key reveal penalty lacks an invalid reveal"
	if _, err = verifier.VerifyWitness(t.Context(), step.FalseKeyRevealPenalty, parentOnly); err == nil || err.Error() != reason {
		t.Fatalf("false predicate 3 witness at H=%d: %v", r.Header.Height, err)
	}
	if err = verifier.Import(t.Context(), step.FalseKeyRevealPenalty); err == nil || err.Error() != reason || verifier.Head() != parent {
		t.Fatalf("false predicate 3 import at H=%d: %v", r.Header.Height, err)
	}
}

func checkKeyRevealEvidence(t *testing.T, verifier *Node, r *protocol.Record, step requestStep, good []revealFixture) {
	t.Helper()
	var witness consensus.Witness
	if err := rlp.DecodeBytes(step.Witness, &witness); err != nil {
		t.Fatal(err)
	}
	parent, err := witness.NativeParent(verifier.image)
	if err != nil {
		t.Fatal(err)
	}
	context := state.RequestContext{SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Version), Parent: &parent, Hub: verifier.frozen.Hub, Instance: verifier.image.NetworkInstanceID(), Height: r.Header.Height}
	valid := good[0]
	wrongAlgorithm := valid
	wrongAlgorithm.Algorithm++
	wrongKey := valid
	wrongKey.PublicKey = good[1].PublicKey
	wrongProof := valid
	wrongProof.Proof = good[1].Proof
	shortProof := valid
	shortProof.Proof = valid.Proof[:len(valid.Proof)-1]
	for _, tc := range []struct {
		name    string
		reveals []revealFixture
		invalid bool
	}{
		{"omitted", nil, false}, {"valid", good, false},
		{"duplicate", []revealFixture{valid, valid}, true},
		{"descending", []revealFixture{good[1], valid}, true},
		{"unknown sequence", []revealFixture{{Sequence: 17}}, true},
		{"zero sequence", []revealFixture{{}}, true},
		{"algorithm", []revealFixture{wrongAlgorithm}, true},
		{"key", []revealFixture{wrongKey}, true},
		{"proof", []revealFixture{wrongProof}, true},
		{"proof length", []revealFixture{shortProof}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs, witnesses := revealInputs(t, verifier.image.NetworkInstanceID(), tc.reveals)
			err := context.AuthenticateKeyRevealCommitments(refs, witnesses)
			if tc.invalid && !errors.Is(err, state.ErrInvalidKeyReveal) || !tc.invalid && err != nil {
				t.Fatalf("objective invalidity %t, got %v", tc.invalid, err)
			}
		})
	}
	// Keep the parent root and leaf hashes while withholding or corrupting the
	// last request's status record and immutable request separately.
	request, err := parent.PendingKeyRequest(good[len(good)-1].Sequence)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := request.Encode()
	if err != nil {
		t.Fatal(err)
	}
	rec := requestAt(t, &parent, request.Sequence)
	statusBytes, err := protocol.MarshalSSZ(&rec)
	if err != nil {
		t.Fatal(err)
	}
	pendingBytes, err := protocol.MarshalSSZ(&state.PendingKeyRecord{Request: encoded, PendingSinceH: rec.PendingSinceH, ExpiresAtH: rec.ExpiresAtH})
	if err != nil {
		t.Fatal(err)
	}
	for _, evidence := range []struct {
		name string
		data []byte
	}{{"status", statusBytes}, {"pending request", pendingBytes}} {
		idx := slices.IndexFunc(witness.Proof.Leaves, func(leaf state.OpenedLeaf) bool {
			return bytes.Equal(leaf.Data, evidence.data)
		})
		if idx < 0 {
			t.Fatalf("missing expected %s opening", evidence.name)
		}
		leaf := &witness.Proof.Leaves[idx]
		original := leaf.Data
		leaf.Data = nil
		damaged, err := rlp.EncodeToBytes(&witness)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := verifier.VerifyWitness(t.Context(), step.Record, damaged); !errors.Is(err, sszutils.ErrUnexpectedEOF) {
			t.Fatalf("withheld %s preimage: %v", evidence.name, err)
		}
		leaf.Data = bytes.Clone(original)
		leaf.Data[0] ^= 1
		damaged, err = rlp.EncodeToBytes(&witness)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := verifier.VerifyWitness(t.Context(), step.Record, damaged); err == nil || err.Error() != "invalid native ledger preimage" {
			t.Fatalf("corrupt %s preimage: %v", evidence.name, err)
		}
		leaf.Data = original
	}
	changed := *r
	changed.Winner.Signature = bytes.Clone(changed.Winner.Signature)
	changed.Winner.Signature[0] ^= 1
	if _, _, _, err := verifier.round().Evaluate(t.Context(), &changed); !errors.Is(err, protocol.ErrInvalidSignatureValues) {
		t.Fatalf("unauthenticated winner: %v", err)
	}
	changed = *r
	changed.OriginalInput = bytes.Clone(r.OriginalInput)
	changed.OriginalInput[len(changed.OriginalInput)-1] ^= 1
	if _, _, _, err := verifier.round().Evaluate(t.Context(), &changed); err == nil || err.Error() != "unattributable reveal bytes" {
		t.Fatalf("substituted delivery: %v", err)
	}
}

func sameReplayBytes(input protocol.PublicReplay, signed []byte) bool {
	r, err := protocol.DecodeRecord(signed)
	if err != nil {
		return false
	}
	expected, err := r.PublicReplay()
	return err == nil && input.Equal(expected)
}

func TestBusinessRejectedKeyAvailability(t *testing.T) {
	t.Parallel()
	img, _ := auctionGenesis(t, 50)
	f := newRequestNodes(t, img)
	const sequence = protocol.MaxKeyRevealsPerCandidate
	f.normal(f.creationTransactions(sequence, 100)...)
	reveals := f.creationReveals(1, sequence)
	pub := reveals[sequence-1].PublicKey
	ref := protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(pub)}
	f.withReveals(reveals)
	keys, err := f.replica.native.RegisteredKeyRecords()
	if err != nil || slices.Contains(keys, ref) || requestAt(t, f.replica.native, sequence).Status != state.Rejected {
		t.Fatal("creation beyond capacity must remain unregistered", err)
	}
	raw, err := f.replica.PublicKey(ref)
	if err != nil || !bytes.Equal(raw, pub) {
		t.Fatal("native history lost a business-rejected key", err)
	}
	schedule := f.n.image.Schedule
	m, blobs, err := da.BuildBatch([][]byte{f.steps[0].Record, f.steps[1].Record}, schedule, f.n.image.GenesisAnchorRoot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	records, dict, err := da.RecoverBatchWithKeys(m, blobs, nil, schedule, f.n.image.GenesisAnchorRoot())
	if err != nil || len(dict) != sequence || !bytes.Equal(dict[ref.KeyID].PublicKey, pub) {
		t.Fatal("Genesis DA recovery lost the only opening", err)
	}
	dst := installed(t, t.TempDir(), f.n.image)
	defer func() { _ = dst.Close() }()
	for _, r := range records {
		f, err := r.OpenNative(nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := dst.ApplyAcceptedReplay(t.Context(), &f); err != nil {
			t.Fatal(err)
		}
	}
	if dst.Head() != f.replica.Head() || requestAt(t, dst.native, sequence).Status != state.Rejected {
		t.Fatal("DA changed NORMAL business rejection")
	}
}

// TestExecutionGovernance exports the same signed transitions and parent openings to both Rust replayers.
func TestExecutionGovernance(t *testing.T) {
	f := newRequestHistory(t, testgenesis.Approved(t))
	update := func(limits hubExecutionLimits) []byte {
		return f.tx(4, f.n.frozen.Hub, 0, "proposeExecutionLimits", limits)
	}
	validator := common.Address(f.n.native.Validator)
	startPool := f.n.native.Custody.RewardPoolGwei
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	input0 := protocol.Quote{Transactions: [][]byte{
		f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, ""),
		update(hubExecutionLimits{TargetGasLimit: 90_000_000}),
		update(hubExecutionLimits{MaxTransactions: 8192}),
		update(hubExecutionLimits{TargetGasLimit: 120_000_000, MaxTransactions: 8192, MaxCandidateBytes: 2 << 20}),
		update(hubExecutionLimits{MaxCandidateBytes: 2 << 20}),
	}}
	f.block(consensus.Offer{Index: 0, Signer: f.seq, Input: input0})
	if !f.el().GetBalance(validator).IsZero() || f.n.native.Custody.RewardPoolGwei != startPool-f.n.native.FixedReward {
		t.Fatal("zero bid created credit or skipped reward", err)
	}
	// Both accepted and rejected proposals have successful receipts. The event
	// connects the transaction to its own CL outcome even within one block.
	client := f.rpcClient()
	applicant := crypto.PubkeyToAddress(admin.PublicKey)
	event := crypto.Keccak256Hash([]byte("RequestQueued(uint64,address,uint8)"))
	for i, want := range []uint8{state.Accepted, state.Accepted, state.Rejected, state.Accepted} {
		hash := crypto.Keccak256Hash(input0.Transactions[i+1])
		var receipt metisrpc.FeeReceipt
		if err := client.CallContext(t.Context(), &receipt, "eth_getTransactionReceipt", hash); err != nil {
			t.Fatal(err)
		}
		if uint64(receipt.Status) != types.ReceiptStatusSuccessful || len(receipt.Logs) != 1 {
			t.Fatalf("proposal %d: status %d, logs %v", i, receipt.Status, receipt.Logs)
		}
		log := receipt.Logs[0]
		topics := []common.Hash{event, {31: byte(i + 1)}, common.BytesToHash(applicant.Bytes()), {31: protocol.SetParameters}}
		if log.Address != f.n.frozen.Hub || !slices.Equal(log.Topics, topics) || len(log.Data) != 0 {
			t.Fatalf("proposal %d: unexpected RequestQueued log %+v", i, log)
		}
		sequence := hexutil.Uint64(log.Topics[1].Big().Uint64())
		var result metisrpc.Request
		if err := client.CallContext(t.Context(), &result, "metis_getRequest", sequence); err != nil {
			t.Fatal(err)
		}
		if result.Sequence != sequence || result.Phase != "consumed" || result.Status != hexutil.Uint64(want) || result.Applicant != applicant {
			t.Fatalf("proposal %d: disposition %+v", i, result)
		}
		if got := requestAt(t, f.n.native, uint64(i+1)); uint8(got.Status) != want {
			t.Fatalf("request %d: %+v", i+1, got)
		}
	}
	if f.n.CurrentHeader().GasLimit != 60_000_000 || f.n.native.Execution != (protocol.ExecutionParameters{TargetGasLimit: 90_000_000, MaxTransactions: 8192, MaxCandidateBytes: 2 << 20}) {
		t.Fatal("non-atomic update or early activation")
	}
	parent := f.n.Head()
	f.block(consensus.Offer{Index: 1, Signer: f.other, Deliver: func(ctx context.Context, s protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
		return consensus.Delivery{WindowClosed: true}, f.clock.WaitUntil(ctx, s.Selection.RevealDeadline)
	}})
	if f.n.Head().ExecutionHash != parent.ExecutionHash || f.n.Head().E != parent.E {
		t.Fatal("CL-only advanced execution")
	}
	f.normal(update(hubExecutionLimits{TargetGasLimit: 200_000_000}))
	before := f.el().GetBalance(validator).Clone()
	if before.CmpUint64(params.GWei) != 0 || f.n.CurrentHeader().GasLimit != 60_058_592 {
		t.Fatal("first ramp step", err)
	}
	f.block(consensus.Offer{Index: 0, Signer: f.seq})
	if !f.el().GetBalance(validator).Eq(before) || f.n.CurrentHeader().GasLimit != 60_117_241 {
		t.Fatal("zero bid changed existing credit or gas step", err)
	}
	recovered := f.interruptInstall(f.n.image, nil)
	var snap chainsnapshot.Base
	if err := snap.CaptureNative(*f.replica.native); err != nil {
		t.Fatal(err)
	}
	restore := func() (state.BidState, error) {
		return snap.NativeState(f.replica.image, f.replica.source.parentRoot, f.replica.head.ConsensusRoot, protocol.OutboxCheckpoint{})
	}
	restored, err := restore()
	if err != nil || restored.Execution != f.n.native.Execution || recovered.native.Execution != f.n.native.Execution {
		t.Fatal("lost execution policy during recovery", err)
	}
	f.replica.native = &restored
	if err := f.replica.publishInstalledView(); err != nil {
		t.Fatal(err)
	}
	snap.Config.Execution.TargetGasLimit++
	if _, err := restore(); err == nil || !strings.Contains(err.Error(), "snapshot consensus root mismatch") {
		t.Fatal("snapshot did not authenticate target", err)
	}
	for _, h := range []uint64{1, 2, 3, 4} {
		var cfg metisrpc.NativeConfig
		if err := client.CallContext(t.Context(), &cfg, "metis_getNativeConfig", hexutil.Uint64(h)); err != nil {
			t.Fatal(err)
		}
		got := cfg.Execution
		if got.CurrentGasLimit != []hexutil.Uint64{60_000_000, 60_000_000, 60_058_592, 60_117_241}[h-1] || got.NextGasLimit != []hexutil.Uint64{60_058_592, 60_058_592, 60_117_241, 60_175_948}[h-1] || got.MaxTransactions != 8192 || got.MaxCandidateBytes != 2<<20 || uint64(got.Limits.MaxGasLimit) != params.MaxGasLimit || got.TargetGasLimit != []hexutil.Uint64{90_000_000, 90_000_000, 200_000_000, 200_000_000}[h-1] {
			t.Fatalf("H%d: %+v", h, got)
		}
	}
	input := protocol.Quote{BidGwei: 2, Transactions: make([][]byte, 8193), KeyReveals: []protocol.KeyRevealCommitment{{Sequence: 99}}}
	raw, err := protocol.MarshalSSZ(&input.CandidateInput)
	if err != nil {
		t.Fatal(err)
	}
	parent = f.n.Head()
	f.block(malformedResourceOffer(f, raw))
	if err := recovered.Import(t.Context(), f.steps[4].Record); err != nil || recovered.Head() != f.n.Head() {
		t.Fatal("restarted node diverged", err)
	}
	r, err := protocol.DecodeRecord(f.steps[4].Record)
	if err != nil || r.Decision.Predicate != consensus.InvalidTransactionCount || len(r.KeyRevealWitnesses) != 0 || parent.ExecutionHash != f.n.Head().ExecutionHash {
		t.Fatal("count penalty must precede reveal and execution", err)
	}
	var witness consensus.Witness
	if err := rlp.DecodeBytes(f.steps[4].Witness, &witness); err != nil {
		t.Fatal(err)
	}
	var cfg state.NativeConfig
	if err := rlp.DecodeBytes(witness.NativeValues[0], &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Execution.TargetGasLimit++
	witness.NativeValues[0], err = rlp.EncodeToBytes(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = witness.NativeParent(f.n.image); err == nil || err.Error() != "native witness root differs" {
		t.Fatal("unbound target", err)
	}
	f.recordKeyRevealAuthRoots()
}

func TestBidReserveRaiseAndResume(t *testing.T) {
	m, err := genesis.ReadManifest("../spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	m.LiquidGwei += m.Sequencers[0].BidBalanceGwei - 100
	m.Sequencers[0].BidBalanceGwei = 100
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	if err = os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	img := testgenesis.FreshPackage(t, file)
	f := newRequestNodes(t, img)
	wantBond := f.n.native.Members[0].Bond
	wantBond.BidBalanceGwei = 30
	dir := t.TempDir()
	seq := sequencerSigner(t, dir, 2)
	defer func() { _ = seq.Close() }()
	pool, err := txpool.New(f.n.InstalledView, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	o, sig, err := f.n.auction().SignOpen(t.Context(), &f.clock, f.val, protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	prices := consensus.PoolBidPrices{Mode: "fixed", MaxBidGwei: 200, BidReserveGwei: 30, Fixed: consensus.FixedBidPrices{EmptyGwei: 10, FundedGwei: 10}}
	bid, err := f.n.BuildPoolBid(t.Context(), &f.clock, seq, pool, o, sig, 0, prices)
	if err != nil || bid.Bid.Amount != 10 {
		t.Fatal("initial", bid.Bid.Amount, err)
	}
	open := protocol.SignedOpen{Open: o, Signature: sig}
	for _, price := range []uint64{50, 70} {
		bid, err = f.n.RaisePoolBid(t.Context(), &f.clock, seq, open, bid, price, prices)
		if err != nil || bid.Bid.Amount != price {
			t.Fatal("raise", price, err)
		}
	}
	seq.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if p == protocol.BidSigning {
			t.Fatal("over-limit bid reached signer", stage)
		}
	}
	if _, err := f.n.RaisePoolBid(t.Context(), &f.clock, seq, open, bid, 90, prices); err == nil || err.Error() != "bid update exceeds local limit" {
		t.Fatal("over-limit raise", err)
	}
	if intent, _, err := seq.Intent(o.Height, protocol.BidSigning, o.Attempt, 90); err != nil || intent != nil {
		t.Fatal("unexpected intent", err)
	}
	_, original, err := seq.Intent(o.Height, protocol.BidSigning, o.Attempt, 70)
	if err != nil || len(original) == 0 {
		t.Fatal(err)
	}
	if err := seq.Close(); err != nil {
		t.Fatal(err)
	}
	seq = sequencerSigner(t, dir, 2)
	prices.BidReserveGwei = 80
	resumed, err := f.n.BuildPoolBid(t.Context(), &f.clock, seq, nil, o, sig, 0, prices)
	if err != nil || !reflect.DeepEqual(resumed, bid) {
		t.Fatal("lost signed quote", err)
	}
	_, saved, err := seq.Intent(o.Height, protocol.BidSigning, o.Attempt, 70)
	if err != nil || !bytes.Equal(saved, original) {
		t.Fatal("lost delivery", err)
	}
	f.block(consensus.Offer{Signer: seq, Input: protocol.Quote{BidGwei: 70}})
	if got := f.replica.native.Members[0]; got.Bond != wantBond || f.el().GetBalance(fixtureAddress(f.val)).CmpUint64(70*params.GWei) != 0 {
		t.Fatal("incorrect raised settlement", got.Bond, f.el().GetBalance(fixtureAddress(f.val)))
	}
	// A different operator policy may authorize 90 on the same parent.
	other := newRequestNodes(t, img)
	other.block(consensus.Offer{Signer: other.seq, Input: protocol.Quote{BidGwei: 90}})
	if other.replica.native.Members[0].BidBalanceGwei != 10 {
		t.Fatal("local reserve changed replay")
	}
}
