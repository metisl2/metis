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
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/pk910/dynamic-ssz/sszutils"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	rolesigner "github.com/metisl2/metis/signer"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

type requestStep struct {
	KeyRevealObservation   *keyRevealObservation          `json:",omitempty"`
	AuthStatementRoots     []common.Hash                  `json:",omitempty"`
	Interval               *execution.TransactionInterval `json:",omitempty"`
	RequiredNode           *common.Hash                   `json:",omitempty"`
	Witness                hexutil.Bytes                  `json:",omitempty"`
	ReleaseCode            []hexutil.Bytes                `json:",omitempty"`
	RetiredResultSignature hexutil.Bytes                  `json:",omitempty"`
	RetiredBidSignature    hexutil.Bytes                  `json:",omitempty"`
	FalseNormal            hexutil.Bytes                  `json:",omitempty"`
	WrongPayoutHeader      hexutil.Bytes                  `json:",omitempty"`
	CandidateHeader        hexutil.Bytes                  `json:",omitempty"`
	FalseKeyRevealPenalty  hexutil.Bytes                  `json:",omitempty"`
	WrongKeyRevealFault    hexutil.Bytes                  `json:",omitempty"`
	Record, Header         hexutil.Bytes
	Requests               []hexutil.Bytes
	Withdrawals            types.Withdrawals
	AccessList             hexutil.Bytes   `json:",omitempty"`
	Receipts               []hexutil.Bytes `json:",omitempty"`
}
type requestHistory struct {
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
	f := &requestHistory{t: t, n: installed(t, t.TempDir(), img), replica: installed(t, t.TempDir(), img), val: validatorSigner(t, t.TempDir(), 1), seq: sequencerSigner(t, t.TempDir(), 2), other: sequencerSigner(t, t.TempDir(), 3), nonce: map[byte]uint64{}}
	f.clock = testClock(f.n.head.Time)
	for _, closer := range []interface{ Close() error }{f.n, f.replica, f.val, f.seq, f.other} {
		t.Cleanup(func() {
			if err := closer.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	for name, dst := range map[string]*abi.ABI{"L2RequestHub": &f.hub, "L2DepositEscrow": &f.escrow} {
		data, err := os.ReadFile(filepath.Join("../contracts/out", name+".sol", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var art struct{ ABI json.RawMessage }
		if err = json.Unmarshal(data, &art); err != nil {
			t.Fatal(err)
		}
		*dst, err = abi.JSON(bytes.NewReader(art.ABI))
		if err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *requestHistory) vector() {
	if f.t.Failed() {
		return
	}
	name := f.t.Name() + ".json.gz"
	data, err := json.Marshal(struct {
		Genesis          genesis.Commitments
		HubUpgrades      [2]uint64
		Steps            []requestStep
		ExecutionGenesis uint64 `json:",omitempty"`
	}{f.n.image.Commitments, f.n.frozen.Forks.Heights, f.steps, f.n.image.Execution.Number})
	if err != nil {
		f.t.Fatal(err)
	}
	checkGzipVector(f.t, "METIS_REQUEST_HISTORY_EXPORT", "requests", name, data)
}

func checkGzipVector(t *testing.T, exportEnv, category, name string, data []byte) {
	t.Helper()
	if dir := os.Getenv(exportEnv); dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		out, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		w := gzip.NewWriter(out)
		if _, err = w.Write(data); err != nil {
			t.Fatal(err)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		if err = out.Close(); err != nil {
			t.Fatal(err)
		}
		return
	}
	in, err := os.Open(filepath.Join("../spec/testvectors", category, name))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := in.Close(); err != nil {
			t.Error(err)
		}
	}()
	z, err := gzip.NewReader(in)
	if err != nil {
		t.Fatal(err)
	}
	want, err := io.ReadAll(z)
	if err != nil || !bytes.Equal(want, data) {
		t.Fatal("compressed test vector differs", err)
	}
}
func (f *requestHistory) rpcClient() *rpc.Client {
	f.t.Helper()
	pool, err := txpool.New(f.replica.InstalledView, 2)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			f.t.Error(err)
		}
	})
	server, err := metisrpc.NewServer(f.replica.InstalledView, pool, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(server.Stop)
	client := rpc.DialInProc(server)
	f.t.Cleanup(client.Close)
	return client
}

func (f *requestHistory) tx(k byte, to common.Address, value uint64, method string, args ...any) []byte {
	f.t.Helper()
	wei := new(big.Int).Mul(new(big.Int).SetUint64(value), big.NewInt(params.GWei))
	switch method {
	case "createSequencer":
		args = append(args, value, new(big.Int))
		wei.Add(wei, f.keyRevealCharge())
	case "setSequencerKey", "appointValidator":
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{k}, 32))
		if err != nil {
			f.t.Fatal(err)
		}
		args = append(args, crypto.PubkeyToAddress(key.PublicKey), new(big.Int))
		wei.Add(wei, f.keyRevealCharge())
	}
	return f.txWei(k, to, wei, method, args...)
}

func (f *requestHistory) keyRevealCharge() *big.Int {
	word := f.el().GetState(f.n.frozen.Hub, common.Hash{31: 8}) // Hub keyRevealDAFee, checked against compiler layout.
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
	f.t.Helper()
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{k}, 32))
	if err != nil {
		f.t.Fatal(err)
	}
	signed, err := types.SignNewTx(key, types.LatestSigner(f.n.config), &types.DynamicFeeTx{ChainID: f.n.config.ChainID, Nonce: f.nonce[k], GasFeeCap: big.NewInt(2_000_000_000), GasTipCap: big.NewInt(1), Gas: 8_000_000, To: &to, Value: wei, Data: data})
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
	raw, err := f.n.ProduceAuction(f.t.Context(), &f.clock, f.val, offers)
	if err != nil {
		f.t.Fatal(err)
	}
	f.installRecord(raw)
}

func (f *requestHistory) installRecord(raw []byte) {
	f.t.Helper()
	if err := f.n.Import(f.t.Context(), raw); err != nil {
		f.t.Fatal(err)
	}
	_, w, err := f.n.Export(f.n.head.H)
	if err != nil {
		f.t.Fatal(err)
	}
	if (len(f.steps) == 1 || len(f.steps) == 2) && f.t.Name() == "TestFullPaymentPrefix" {
		var damaged consensus.Witness
		if err := rlp.DecodeBytes(w, &damaged); err != nil {
			f.t.Fatal(err)
		}
		first := requestAt(f.t, f.replica.native, 1)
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
	step := requestStep{Record: raw, Header: header, Withdrawals: b.Withdrawals(), Witness: w}
	requests, err := f.n.readView().ExecutionRequests(b.Hash())
	if err != nil {
		f.t.Fatal(err)
	}
	if types.CalcRequestsHash(requests) != *b.RequestsHash() {
		f.t.Fatal("installed EIP-7685 commitment")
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
	f.block(consensus.Offer{Index: 1, Signer: f.seq, Input: protocol.Input{BidGwei: 1, Transactions: txs}})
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

func TestNativePayments(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	recipient := common.HexToAddress("0xcafe")
	f.normal(
		f.tx(3, hub, 100, "deposit", protocol.TopUp, uint64(1), recipient),
		f.tx(3, hub, 30, "deposit", protocol.TopUp, uint64(3), recipient),
		f.tx(3, hub, 20, "deposit", protocol.FundRewards, uint64(0), recipient),
		f.tx(3, hub, 0, "request", protocol.WithdrawPrincipal, uint64(1), recipient, uint64(1000)),
		f.tx(3, hub, 0, "request", protocol.ClaimReward, uint64(2), recipient, uint64(1)),
	)
	f.captureRefundExecution()
	n := f.replica
	readAtFirst := n.InstalledView().LedgerStateAt
	acceptanceTime := n.CurrentHeader().Time
	count := n.native.ConsumedSequence
	if count != 5 {
		t.Fatalf("received %d requests", count)
	}
	for i, want := range []uint8{state.Accepted, state.Rejected, state.Accepted, state.Reserved, state.Rejected} {
		if requestAt(t, n.native, uint64(i+1)).Status != want {
			t.Fatalf("request %d: got %d", i+1, requestAt(t, n.native, uint64(i+1)).Status)
		}
	}
	if n.native.Members[1].ActiveGwei != 20099 || n.native.Members[1].PendingGwei != 1000 || n.native.Custody.RewardPoolGwei != 51 || f.el().GetBalance(escrow).Uint64() != 30*params.GWei {
		t.Fatal("deposit or reserve accounting")
	}
	f.clock += 5
	otherRecipient := common.HexToAddress("0xbeef")
	f.normal(
		f.tx(3, hub, 30, "deposit", protocol.TopUp, uint64(3), otherRecipient),
		f.tx(3, escrow, 0, "claimRefund", uint64(2)),
		f.tx(3, escrow, 0, "claimRefund", uint64(2)),
	)
	f.captureRefundExecution()
	receipts := rawdb.ReadReceipts(n.el, n.head.ExecutionHash, n.head.E, n.CurrentHeader().Time, n.config)
	if len(receipts) != 3 || receipts[0].Status != 1 || receipts[1].Status != 1 || receipts[2].Status != 0 || f.el().GetBalance(escrow).Uint64() != 30*params.GWei || f.el().GetBalance(recipient).Uint64() != 30*params.GWei || n.native.Ledger.Meta.Tail-n.native.Ledger.Meta.Head != 1 {
		t.Fatal("refund or premature withdrawal")
	}
	f.normal(f.tx(3, escrow, 0, "claimRefund", uint64(6)))
	f.captureRefundExecution()
	if !f.el().GetBalance(escrow).IsZero() || f.el().GetBalance(otherRecipient).Uint64() != 30*params.GWei {
		t.Fatal("second deposit refund")
	}
	b := rawdb.ReadBlock(n.el, n.head.ExecutionHash, n.head.E)
	w := b.Withdrawals()
	if len(w) != 1 || *w[0] != (types.Withdrawal{Index: 0, Validator: 1, Address: recipient, Amount: 1000}) || requestAt(t, n.native, 4).Status != state.Paid || f.el().GetBalance(recipient).Uint64() != 1030*params.GWei || n.native.Members[1].PendingGwei != 0 {
		t.Fatal("parent FIFO payment")
	}
	pinnedHead, pinnedState, err := readAtFirst(t.Context(), 1)
	if err != nil || pinnedHead.H != 1 || requestAt(t, &pinnedState, 4).Status != state.Reserved {
		t.Fatal("pinned ledger changed during installs", err)
	}
	if _, _, err := readAtFirst(t.Context(), 3); err == nil {
		t.Fatal("old ledger reader exposed later installation")
	}
	client := f.rpcClient()
	for _, tc := range []struct {
		height, seq uint64
		status      uint8
	}{{0, 4, 0}, {1, 2, state.Rejected}, {1, 4, state.Reserved}, {3, 4, state.Paid}} {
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
		if got == nil || got.Status != hexutil.Uint64(tc.status) || got.Head.H != tc.height || got.Recipient != recipient || got.Sequence != hexutil.Uint64(tc.seq) {
			t.Fatalf("historical request %+v", got)
		}
		if tc.seq == 4 && (got.AcceptedHeight != 1 || uint64(got.AcceptedTime) != acceptanceTime || got.QueuePosition != 0) {
			t.Fatalf("historical withdrawal acceptance %+v", got)
		}
	}
	for _, index := range []uint64{0, 1} {
		beneficiary := n.native.Validator
		if index != 0 {
			beneficiary = n.native.Members[index].Beneficiary
		}
		for _, height := range []uint64{0, 1, 3} {
			var got metisrpc.BeneficiaryReward
			if err := client.CallContext(t.Context(), &got, "metis_getBeneficiaryReward", hexutil.Uint64(index), common.Address(beneficiary), hexutil.Uint64(height)); err != nil {
				t.Fatal(err)
			}
			if got.Head.H != height || got.TotalGwei.ToInt().Uint64() != height || got.AvailableGwei.ToInt().Uint64() != height || got.ReservedGwei.ToInt().Sign() != 0 {
				t.Fatalf("beneficiary ledger at H%d: %+v", height, got)
			}
		}
	}
	f.interruptInstall(f.n.image, nil)
}

func TestDeferredHubUpgrades(t *testing.T) {
	t.Parallel()

	m, err := jsonfile.Read[genesis.Manifest]("../spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	m.HubUpgrades = [2]uint64{2, 3}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	img := testgenesis.FreshPackage(t, file)
	f := newRequestHistory(t, img)
	recipient := common.HexToAddress("0xabcd")
	var txs [][]byte
	for range 17 {
		txs = append(txs, f.tx(3, f.n.frozen.Hub, 1, "deposit", protocol.FundRewards, uint64(0), recipient))
	}
	f.normal(txs...)
	f.captureAccessList()
	hub := f.n.frozen.Hub
	cursorSlot := common.BytesToHash([]byte{3}) // exported and allocated are packed uint64 fields.
	releaseSlot := common.BytesToHash([]byte{5})
	prior := f.n.head
	checkSnapshot := func() {
		t.Helper()
		head := f.replica.Head()
		signed, err := f.replica.Records().SignedHeaderAt(head.H)
		if err != nil {
			t.Fatal(err)
		}
		base := chainsnapshot.Base{Header: signed.Header}
		if err := base.VerifyHeader(f.replica.image, head); err != nil {
			t.Fatal(err)
		}
		wrongHead := head
		wrongHead.BlockID[0] ^= 1
		if err := base.VerifyHeader(img, wrongHead); err == nil {
			t.Fatal("snapshot accepted wrong BlockID")
		}
		foreign := base
		foreign.Header.NetworkID[0] ^= 1
		root, err := protocol.HashTreeRoot(&foreign.Header)
		if err != nil {
			t.Fatal(err)
		}
		wrongHead.BlockID = common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root), protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain)))
		if err := foreign.VerifyHeader(img, wrongHead); err == nil {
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
			db.GetCodeHash(hub) != f.n.frozen.Forks.Releases[0].Hash || db.GetState(hub, releaseSlot) != (common.Hash{}) ||
			binary.BigEndian.Uint64(cursor[16:24]) != 17 || binary.BigEndian.Uint64(cursor[24:]) != 16 ||
			f.replica.native.ConsumedSequence != 16 || db.GetBalance(f.n.frozen.Escrow).CmpUint64(params.GWei) != 0 || f.replica.native.Custody.RewardPoolGwei != 47 {
			t.Fatal("initial Hub or queued deposit changed before first NORMAL")
		}
	}
	// At H=2 a discarded NORMAL applies only the intermediate release. Both
	// this candidate and the H=4 candidate must return the same stored item.
	probe := func(stage int) []byte {
		t.Helper()
		o, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
		if err != nil {
			t.Fatal(err)
		}
		pre, err := f.n.PreExecuteNormal(t.Context(), &o, 1, &protocol.Input{BidGwei: 2})
		if err != nil {
			t.Fatal(err)
		}
		if pre.Execution.State.GetCodeHash(hub) != f.n.frozen.Forks.Releases[stage].Hash ||
			pre.Execution.State.GetState(hub, releaseSlot) != common.BigToHash(big.NewInt(int64(stage))) || len(pre.Execution.ExecutionRequests) != 1 {
			t.Fatalf("discarded candidate did not install Hub release %d", stage)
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
	previousProtocol, previousExecution := img.ProfilesAt(prior.H)
	approvedOpen, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	if approvedOpen.ProtocolProfile == previousProtocol && approvedOpen.ExecutionProfile == previousExecution {
		t.Fatal("activation did not advance either profile")
	}
	stale := protocol.Record{Open: approvedOpen}
	stale.Open.ProtocolProfile, stale.Open.ExecutionProfile = previousProtocol, previousExecution
	stale.Open.HeightContext, err = protocol.HeightContext(prior, previousProtocol, previousExecution)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := protocol.SigningDigest(protocol.OpenSigning, &stale.Open)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := testkeys.Sign(digest[:], fixtureFor(f.val).key)
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.VerifySignature(f.n.round().SignaturePolicy(), protocol.OpenSigning, &stale.Open, sig, f.val.Key()); err != nil {
		t.Fatal(err)
	}
	if err := f.n.round().Admit(&stale); err == nil || err.Error() != "auction Open differs from frozen parent or development profile" || f.n.Head() != prior {
		t.Fatalf("stale re-signed profile at activation: %v", err)
	}
	queued := probe(1)
	for range 2 {
		f.clock += 12
		f.block(consensus.Offer{Index: 2, Signer: f.other, Input: protocol.Input{BidGwei: 1}, Deliver: func(ctx context.Context, s protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
			return consensus.Delivery{WindowClosed: true}, f.clock.WaitUntil(ctx, s.Selection.RevealDeadline)
		}})
		checkBacklog()
		checkSnapshot()
	}
	if !bytes.Equal(probe(2), queued) {
		t.Fatal("upgrades changed the queued request bytes")
	}
	f.normal(f.tx(3, f.n.frozen.Hub, 2, "deposit", protocol.FundRewards, uint64(0), recipient))
	f.captureAccessList()
	checkSnapshot()
	want := img.FrozenExecution().Forks.Releases[execution.FinalHubRelease].Hash
	actual := f.el()
	if actual.GetCodeHash(f.n.frozen.Hub) != want || f.n.native.ConsumedSequence != 18 || f.n.native.Custody.RewardPoolGwei != 49 || !actual.GetBalance(f.n.frozen.Escrow).IsZero() {
		t.Fatal("release, backlog or funds after upgrade")
	}
	for pos, value := range map[byte]common.Hash{5: common.BigToHash(big.NewInt(execution.FinalHubRelease)), 6: execution.HubLayoutID} {
		key := common.BytesToHash([]byte{pos})
		if actual.GetState(f.n.frozen.Hub, key) != value {
			t.Fatal("wrong final release or layout")
		}
	}
	requests := f.steps[3].Requests
	if len(requests) != 1 || requests[0][0] != protocol.HubRequestType {
		t.Fatal("missing mixed Hub prefix")
	}
	prefix, err := protocol.DecodeRequestPrefix(requests[0][1:], m.HubUpgrades[1])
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
		wantHeight, schema := uint64(1), protocol.InitialRequestSchema
		if i == 1 {
			wantHeight, schema = 4, protocol.RequestSchema
		}
		if r.Sequence != uint64(17+i) || r.Schema != schema || r.EnqueuedHeight != wantHeight || r.GweiAmount != uint64(i+1) || requestAt(t, f.replica.native, r.Sequence).Status != state.Accepted {
			t.Fatalf("unexpected mixed prefix item %d", i)
		}
	}
	for _, activation := range []uint64{1, 5} {
		if _, err := protocol.DecodeRequestPrefix(requests[0][1:], activation); err == nil || err.Error() != "request Schema differs from enqueue profile" {
			t.Fatalf("schema activation %d: %v", activation, err)
		}
	}
	f.steps[3].ReleaseCode = []hexutil.Bytes{f.n.frozen.Forks.Releases[1].Code, f.n.frozen.Forks.Releases[2].Code}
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
			db.GetState(hub, releaseSlot) != common.BigToHash(big.NewInt(execution.FinalHubRelease)) || db.GetCodeHash(hub) != want || !db.GetBalance(f.n.frozen.Escrow).IsZero() {
			t.Fatal("recovered Hub cursor, pool, escrow or runtime differs")
		}
	}
	checkSettled(f.n.Head(), 49)
	nextOpen, err := recovered.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	e := recovered.head.E + 1
	trial, _, err := recovered.native.BeginNormal(1, 1, e)
	if err != nil {
		t.Fatal(err)
	}
	ctx := state.RequestContext{SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Profile), Instance: recovered.profile.Instance, Hub: hub, Height: nextOpen.Height, ExecutionHeight: e, Time: nextOpen.ExecutionTime, Parent: recovered.native}
	if _, err := trial.EndNormal(ctx, 1, 1, prefix[:1]); err == nil || err.Error() != "hub request sequence mismatch" {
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

func TestRightToHistoricalReward(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	payout := fixtureAddress(f.seq)
	next := fixtureAddress(f.other)
	recipient := common.HexToAddress("0xac")
	hub := f.n.frozen.Hub
	f.normal(f.tx(3, payout, 30000000, ""), f.tx(3, hub, 0, "configurePayout", uint64(1), next), f.tx(3, hub, 0, "nominateOwner", uint64(1), payout))
	f.normal(f.tx(2, hub, 0, "acceptOwner", uint64(1), uint64(2)),
		f.tx(3, hub, 0, "request", protocol.WithdrawPrincipal, uint64(1), recipient, uint64(7)),
		f.tx(2, hub, 0, "request", protocol.WithdrawPrincipal, uint64(1), recipient, uint64(7)),
		f.tx(2, hub, 0, "request", protocol.ClaimReward, uint64(1), recipient, uint64(1)),
		f.tx(2, hub, 0, "request", protocol.ClaimReward, uint64(1), recipient, uint64(1)))
	for i, want := range []uint8{state.Accepted, state.Accepted, state.Accepted, state.Rejected, state.Rejected, state.Reserved, state.Rejected} {
		if requestAt(t, f.n.native, uint64(i+1)).Status != want {
			t.Fatalf("unexpected disposition at %d", i+1)
		}
	}
	claimKey := state.RewardKey{Kind: state.SequencerRewardClaimable, Index: 1, Beneficiary: state.Address(payout)}
	claim, found, err := f.replica.native.Tree.Get(claimKey)
	if err != nil || !found || claim.Total.CmpUint64(1) != 0 || claim.Reserved.CmpUint64(1) != 0 {
		t.Fatal("competing claim changed reservation", err)
	}
	// Replace the replica's native tree at the reserved claim, then again
	// after payment. The producer retains its independently executed state.
	restoreLedger := func() {
		t.Helper()
		var s chainsnapshot.Base
		if err := s.CaptureNative(*f.replica.native); err != nil {
			t.Fatal(err)
		}
		restored, err := s.NativeState(f.replica.image, f.replica.source.parentRoot, f.replica.head.ConsensusRoot, protocol.OutboxCheckpoint{})
		if err != nil {
			t.Fatal(err)
		}
		f.replica.native = &restored
		f.replica.publishInstalledView()
	}
	restoreLedger()
	f.normal(f.tx(2, hub, 0, "request", protocol.WithdrawPrincipal, uint64(1), recipient, uint64(7)))
	if requestAt(t, f.n.native, 8).Status != state.Reserved || f.el().GetBalance(recipient).Uint64() != params.GWei {
		t.Fatal("handoff or historical payout")
	}
	claim, found, err = f.replica.native.Tree.Get(claimKey)
	if err != nil || !found || !claim.Total.IsZero() || !claim.Reserved.IsZero() || requestAt(t, f.replica.native, 6).Status != state.Paid || requestAt(t, f.replica.native, 7).Status != state.Rejected {
		t.Fatal("historical claim payment", err)
	}
	restoreLedger()
	if requestAt(t, f.replica.native, 6).Status != state.Paid {
		t.Fatal("snapshot lost paid claim")
	}
	client := f.rpcClient()
	for _, tc := range []struct {
		height          uint64
		payee           common.Address
		total, reserved int64
	}{
		{1, payout, 1, 0}, {2, payout, 1, 1}, {2, next, 1, 0}, {3, payout, 0, 0}, {3, next, 2, 0},
	} {
		var got metisrpc.BeneficiaryReward
		if err := client.CallContext(t.Context(), &got, "metis_getBeneficiaryReward", "0x1", tc.payee, hexutil.Uint64(tc.height)); err != nil {
			t.Fatal(err)
		}
		if got.Head.H != tc.height || got.TotalGwei.ToInt().Cmp(big.NewInt(tc.total)) != 0 || got.ReservedGwei.ToInt().Cmp(big.NewInt(tc.reserved)) != 0 || got.AvailableGwei.ToInt().Cmp(big.NewInt(tc.total-tc.reserved)) != 0 {
			t.Fatalf("historical reward at H%d: %+v", tc.height, got)
		}
	}
	// The new owner cannot stage the second sequencer's occupied key.
	op := f.other.PublicKey()
	f.normal(f.tx(2, hub, 0, "setSequencerKey", uint64(1), f.keyID(op)), f.tx(2, hub, 0, "nominateOwner", uint64(1), payout))
	if fee, err := execution.ReadKeyRevealFee(f.el(), f.n.frozen.Escrow, 9); err != nil || fee.Status != execution.KeyRevealFeeRefundable {
		t.Fatalf("occupied key did not make its fee refundable: %+v, %v", fee, err)
	}
	f.normal(f.tx(2, hub, 0, "acceptOwner", uint64(1), uint64(10)), f.tx(2, hub, 0, "configurePayout", uint64(1), recipient))
	for i, want := range []uint8{state.Rejected, state.Accepted, state.Accepted, state.Rejected} {
		if requestAt(t, f.n.native, uint64(i+9)).Status != want {
			t.Fatalf("occupied key or self-handoff disposition at %d", i+9)
		}
	}
	// Renominating the same address still invalidates the previous sequence.
	f.normal(f.tx(2, hub, 0, "nominateOwner", uint64(1), next), f.tx(3, hub, 0, "acceptOwner", uint64(1), uint64(13)))
	f.normal(f.tx(2, hub, 0, "nominateOwner", uint64(1), next), f.tx(3, hub, 0, "acceptOwner", uint64(1), uint64(13)), f.tx(3, hub, 0, "acceptOwner", uint64(1), uint64(15)))
	member := f.replica.native.Members[1]
	if member.Owner != state.Address(payout) || member.Nomination != (state.Nomination{Nominee: state.Address(next), RequestSequence: 15}) {
		t.Fatal("uncommitted or stale nomination accepted")
	}
	f.normal(f.tx(3, hub, 0, "acceptOwner", uint64(1), uint64(15)), f.tx(2, hub, 0, "configurePayout", uint64(1), recipient), f.tx(3, hub, 0, "configurePayout", uint64(1), recipient))
	member = f.replica.native.Members[1]
	if member.Owner != state.Address(next) || member.Nomination != (state.Nomination{}) || member.Beneficiary != state.Address(next) {
		t.Fatal("handoff changed payout or retained nomination")
	}
	f.normal(f.tx(3, hub, 0, "configurePayout", uint64(1), recipient))
	for i, want := range []uint8{state.Accepted, state.Rejected, state.Accepted, state.Rejected, state.Rejected, state.Accepted, state.Rejected, state.Rejected, state.Accepted} {
		if requestAt(t, f.replica.native, uint64(i+13)).Status != want {
			t.Fatalf("nomination or payout disposition %d", i+13)
		}
	}
	if f.replica.native.Members[1].Beneficiary != state.Address(recipient) {
		t.Fatal("new owner's payout did not take effect")
	}

}

// Substitute only the signature on an otherwise valid record and retain it for Rust replay.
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
	oldRoute, err := f.n.RouteAuthority().Sign(t.Context(), oldOperator, 1, []byte("old-peer"), f.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.tx(3, admin, 30000000, ""),
		f.tx(4, hub, 0, "appointValidator", beneficiary, f.keyID(key)),
		f.tx(4, hub, 0, "appointValidator", beneficiary, f.keyID(key)),
		f.tx(3, hub, 0, "setSequencerKey", uint64(1), f.keyID(newOp)),
		f.tx(3, hub, 0, "setSequencerKey", uint64(1), f.keyID(newOp)),
		f.tx(4, hub, 0, "authorizeSequencerCreation", owner),
		f.tx(3, f.n.frozen.Hub, 2000, "createSequencer", owner, owner, f.keyID(createKey)),
		f.tx(4, hub, 0, "authorizeSequencerCreation", owner),
		f.tx(3, f.n.frozen.Hub, 2000, "createSequencer", owner, owner, f.keyID(createKey)),
		f.tx(3, hub, 0, "configurePayout", uint64(3), beneficiary))
	if f.n.native.ValidatorKey != oldValidator.Key().Record(protocol.NetworkInstanceID(f.n.profile.Instance)) || f.n.native.Members[1].Key != oldOperator.Key().Record(protocol.NetworkInstanceID(f.n.profile.Instance)) || len(f.n.native.Members) != 2 || f.el().GetBalance(f.n.frozen.Escrow).CmpUint64(4000*params.GWei) != 0 {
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
		sidecar, err := protocol.NewKeyRevealSidecar(protocol.NetworkInstanceID(f.n.profile.Instance), v.Sequence, v.Algorithm, v.PublicKey, v.Proof)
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
	pool, err := txpool.New(f.n.InstalledView, 1)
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
	f.block(consensus.Offer{Index: 1, Signer: f.seq, Input: protocol.Input{BidGwei: 1}, Submit: func(ctx context.Context, o protocol.Open, sig protocol.NativeSignature) (protocol.SignedBid, error) {
		return f.n.BuildPoolBid(ctx, &f.clock, f.seq, pool, o, sig, 1, consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{EmptyGwei: 1, FundedGwei: 2}})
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

	domain := protocol.BlockIDDomain(f.n.profile.BlockDomain)
	manifest, blobs, err := da.BuildBatch([][]byte{block.Record}, domain)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := da.RecoverBatch(manifest, blobs, domain)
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
	member := after.Members[3]
	if len(after.Members) != 3 || member.Key != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(createKey)}) || member.Owner != state.Address(owner) || member.Beneficiary != state.Address(owner) || member.ActiveGwei != 2000 || !member.Permission || member.CreationHeight != 2 || requestAt(t, after, 5).Entity != 3 || requestAt(t, after, 6).Entity != 0 || f.el().GetBalance(f.n.frozen.Escrow).CmpUint64(2000*params.GWei) != 0 {
		t.Fatal("creation allocated the wrong identity, permission or deposit")
	}
	if after.ValidatorKey != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(key)}) || after.Validator != state.Address(beneficiary) || after.Members[1].Key != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(newOp)}) || !after.Members[1].Permission {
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
		if err := client.CallContext(t.Context(), &member, "metis_getSequencer", "0x1", tc.height); err != nil ||
			member.Head.H != uint64(tc.height) || member.PendingKeySequence != tc.rotation {
			t.Fatalf("rotation index at H%d: %+v, %v", tc.height, member, err)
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
	parent := f.n.Head()
	if _, err = f.n.Produce(t.Context(), &f.clock, oldValidator, operator, protocol.Input{BidGwei: 1}); err == nil || err.Error() != "wrong validator" || f.n.Head() != parent {
		t.Fatalf("old validator after rotation: %v", err)
	}
	if _, err = f.n.Produce(t.Context(), &f.clock, next, oldOperator, protocol.Input{BidGwei: 1}); err == nil || err.Error() != "unknown sequencer signer" || f.n.Head() != parent {
		t.Fatalf("old operator after rotation: %v", err)
	}
	f.val, f.seq = next, operator
	f.normal(f.tx(3, hub, 0, "configurePayout", uint64(3), beneficiary), f.tx(4, hub, 0, "authorizeSequencer", uint64(3), true),
		f.tx(4, hub, 0, "appointValidator", owner, f.keyID(key)))
	if requestAt(t, f.replica.native, 10).Status != state.Accepted || f.replica.native.Validator != state.Address(owner) || f.replica.native.ValidatorKey != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(key)}) {
		t.Fatal("beneficiary change did not retain the current Validator key")
	}
	if f.replica.native.Members[3].Beneficiary != state.Address(beneficiary) || !f.replica.native.Members[3].Permission {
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
	f.block(consensus.Offer{Index: 3, Signer: created, Input: protocol.Input{BidGwei: 2}}, consensus.Offer{Index: 1, Signer: operator, Input: protocol.Input{BidGwei: 1}})
	step = &f.steps[3]
	r3, err := protocol.DecodeRecord(step.Record)
	if err != nil {
		t.Fatal(err)
	}
	if f.n.native.Members[3].ActiveGwei != 1998 || r3.Winner.Bid.SequencerIndex != 3 {
		t.Fatal("new sequencer did not win against the rotated operator")
	}
	receipts, err := f.val.BidReceipts(r3.Open)
	if err != nil || len(receipts) != 2 {
		t.Fatalf("rotated operator receipts: %d, %v", len(receipts), err)
	}
	var runnerUp protocol.SignedBid
	for _, entry := range receipts {
		if entry.Bid.SequencerIndex == 1 {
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
			transactions = append(transactions, f.tx(4, f.n.frozen.Hub, 0, "appointValidator", adminAddress, id))
		} else {
			transactions = append(transactions, f.tx(3, f.n.frozen.Hub, 0, "setSequencerKey", uint64(1), id))
		}
	}
	f.normal(transactions...)
	var reveals []revealFixture
	for _, i := range []int{0, 2} {
		reveals = append(reveals, f.reveal(uint64(i+1), keys[i]))
	}
	for _, sequence := range []uint64{2, 4} {
		if requestAt(t, f.replica.native, sequence).Status != state.Rejected {
			t.Fatalf("duplicate pending role request %d was admitted", sequence)
		}
	}
	newBeneficiary := fixtureAddress(f.other)
	f.withReveals(reveals,
		f.tx(4, f.n.frozen.Hub, 0, "appointValidator", adminAddress, f.keyID(f.val.PublicKey())),
		f.tx(4, f.n.frozen.Hub, 0, "appointValidator", newBeneficiary, f.keyID(reveals[0].PublicKey)))
	after := f.replica.native
	if after.ValidatorKey != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(reveals[0].PublicKey)}) || after.Members[1].Key != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(reveals[1].PublicKey)}) {
		t.Fatal("last accepted reveal did not bind its role")
	}
	if requestAt(t, after, 5).Status != state.PendingKey || requestAt(t, after, 6).Status != state.Accepted || after.Validator != state.Address(newBeneficiary) {
		t.Fatal("beneficiary-only update did not use the sequential Validator binding")
	}
	stale := reveals[0]
	stale.Sequence = 6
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
	return protocol.ConsensusKeyID(protocol.NetworkInstanceID(f.n.profile.Instance), protocol.MLDSA65Algorithm, pub)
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
	refs, sidecars := revealInputs(f.t, f.n.profile.Instance, reveals)
	f.block(consensus.Offer{Index: 1, Signer: f.seq, Input: protocol.Input{BidGwei: 1, KeyReveals: refs, Transactions: txs}, KeyRevealWitnesses: sidecars})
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
	sidecar, err := protocol.NewKeyRevealSidecar(protocol.NetworkInstanceID(f.n.profile.Instance), v.Sequence, v.Algorithm, v.PublicKey, v.Proof)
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
		f.tx(applicant, f.n.frozen.Hub, bond, "createSequencer", fixtureAddress(f.other), fixtureAddress(f.other), f.keyID(testkeys.PublicKey(key))),
	}
}

func TestPrincipalRequestOrder(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	refund, principal := common.HexToAddress("0xcafe"), common.HexToAddress("0xbeef")
	setMin := func(minimum uint64) []byte {
		return f.tx(4, hub, 0, "setParameters", uint64(2), [5]uint64{minimum, 200, 100})
	}
	f.normal(f.creationTransactions(2, 600)...)
	f.withReveals(f.creationReveals(1, 2), setMin(500))
	s := f.replica.native
	checkMember := func(index, active, pending uint64, qualified, exiting bool) {
		t.Helper()
		m := s.Members[index]
		if m.CreationHeight != 2 || !m.Permission || m.EverQualified != qualified || m.Exiting != exiting || m.Exited || m.ActiveGwei != active || m.PendingGwei != pending {
			t.Fatalf("H=%d member %d: %+v", f.replica.head.H, index, m)
		}
	}
	if s.MinBond != 500 {
		t.Fatal("missing successor minimum")
	}
	checkMember(3, 600, 0, false, false)
	checkMember(4, 600, 0, false, false)
	withdraw := func(index uint64) []byte {
		return f.tx(byte(40+index-3), hub, 0, "request", protocol.WithdrawPrincipal, index, principal, uint64(150))
	}
	topup := func(index uint64) []byte {
		return f.tx(3, hub, 100, "deposit", protocol.TopUp, index, refund)
	}
	f.normal(setMin(400), withdraw(3), topup(3), topup(4), withdraw(4))
	s = f.replica.native
	f.captureAccessList()
	checkMember(3, 450, 150, true, true)
	checkMember(4, 550, 150, true, false)
	if s.MinBond != 400 || s.Custody.UnpaidPrincipalGwei != 300 || f.el().GetBalance(escrow).CmpUint64(100*params.GWei) != 0 {
		t.Fatal("wrong successor minimum, principal reserve or refundable amount")
	}
	for i, want := range []uint8{state.Accepted, state.Reserved, state.Rejected, state.Accepted, state.Reserved} {
		if got := requestAt(t, s, uint64(i+4)).Status; got != want {
			t.Fatalf("request %d: got %d, want %d", i+4, got, want)
		}
	}
	f.clock += 5
	f.normal(f.tx(3, escrow, 0, "claimRefund", uint64(7)), f.tx(3, escrow, 0, "claimRefund", uint64(6)))
	f.captureRefundExecution()
	s = f.replica.native
	receipts := rawdb.ReadReceipts(f.replica.el, f.replica.head.ExecutionHash, f.replica.head.E, f.replica.CurrentHeader().Time, f.replica.config)
	if len(receipts) != 2 || receipts[0].Status != types.ReceiptStatusFailed || receipts[1].Status != types.ReceiptStatusSuccessful || !f.el().GetBalance(escrow).IsZero() || f.el().GetBalance(refund).CmpUint64(100*params.GWei) != 0 || !f.el().GetBalance(principal).IsZero() {
		t.Fatal("only the rejected deposit should refund while principal awaits settlement")
	}
	checkMember(3, 450, 150, true, true)
	checkMember(4, 550, 150, true, false)
	f.normal()
	s = f.replica.native
	f.captureAccessList()
	checkMember(3, 450, 0, true, true)
	checkMember(4, 550, 0, true, false)
	w := f.steps[4].Withdrawals
	if len(w) != 2 || s.Custody.UnpaidPrincipalGwei != 0 || f.el().GetBalance(principal).CmpUint64(300*params.GWei) != 0 || f.el().GetBalance(refund).CmpUint64(100*params.GWei) != 0 {
		t.Fatal("incorrect principal or refund settlement")
	}
	for i, seq := range []uint64{5, 8} {
		want := types.Withdrawal{Index: uint64(i), Validator: uint64(3 + i), Address: principal, Amount: 150}
		if *w[i] != want || requestAt(t, s, seq).Status != state.Paid {
			t.Fatalf("payment for request %d: %+v", seq, w[i])
		}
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
	sender := fixtureAddress(f.other)
	f.normal(f.creationTransactions(16, 1)...)
	f.withReveals(f.creationReveals(1, 16))
	if len(f.n.native.Members) != 16 || requestAt(t, f.n.native, 15).Status != state.Rejected {
		t.Fatalf("permanent entity limit: %d members, %d records", len(f.n.native.Members), f.n.native.ConsumedSequence)
	}
	for seq := uint64(1); seq <= 16; seq++ {
		r := requestAt(t, f.replica.native, seq)
		if seq <= 14 {
			m := f.replica.native.Members[seq+2]
			if r.Status != state.Accepted || r.Entity != seq+2 || m.CreationHeight != 2 || !m.Permission || m.ActiveGwei != 1 {
				t.Fatalf("created member at sequence %d", seq)
			}
		} else if r.Status != state.Rejected || r.Entity != 0 {
			t.Fatalf("creation beyond permanent capacity at sequence %d", seq)
		}
	}
	hub := f.n.frozen.Hub
	paramsTx := func(minimum, slash uint64) []byte {
		return f.tx(4, hub, 0, "setParameters", uint64(2), [5]uint64{minimum, 200, slash})
	}
	check := func(minimum uint64, qualified, exiting bool) {
		t.Helper()
		s := f.replica.native
		if s.MinBond != minimum || s.MaxBid != 200 || s.SlashGwei != 1 || s.Members[1].Exiting || s.Members[2].Exiting {
			t.Fatalf("H=%d: auction parameters or genesis member exit", f.replica.head.H)
		}
		for i := uint64(3); i <= 16; i++ {
			m := s.Members[i]
			if m.ActiveGwei != 1 || !m.Permission || m.EverQualified != qualified || m.Exiting != exiting || m.Exited {
				t.Fatalf("H=%d member %d: %+v", f.replica.head.H, i, m)
			}
		}
	}
	f.normal(paramsTx(1, 1), paramsTx(2, 1), paramsTx(3, 4))
	check(2, false, false)
	f.normal(paramsTx(25000, 1), paramsTx(1, 1), paramsTx(1, 2),
		f.tx(4, hub, 0, "setParameters", uint64(3), [5]uint64{0, state.MaxDurationSeconds + 1, 0}))
	check(1, false, false)
	for i, want := range []uint8{state.Accepted, state.Accepted, state.Rejected, state.Accepted, state.Accepted, state.Rejected, state.Rejected} {
		if got := requestAt(t, f.replica.native, uint64(17+i)).Status; got != want {
			t.Fatalf("parameter request %d: got %d, want %d", 17+i, got, want)
		}
	}

	f.outcome(kind, 2, f.other)
	check(1, true, false)
	f.normal(paramsTx(2, 1))
	check(2, true, false)
	if requestAt(t, f.replica.native, 24).Status != state.Accepted {
		t.Fatal("successor minimum increase rejected")
	}
	if kind == protocol.Normal {
		f.outcome(kind, 1, f.seq, paramsTx(1, 1))
		check(1, true, true)
		if requestAt(t, f.replica.native, 25).Status != state.Accepted {
			t.Fatal("successor minimum reduction rejected")
		}
		f.normal(f.tx(3, f.n.frozen.Hub, 1, "deposit", protocol.TopUp, uint64(3), sender),
			f.tx(3, f.n.frozen.Hub, 1, "deposit", protocol.TopUp, uint64(2), sender))
		check(1, true, true)
		if requestAt(t, f.replica.native, 26).Status != state.Rejected || requestAt(t, f.replica.native, 27).Status != state.Accepted {
			t.Fatal("topup after effective MinBond reduction")
		}
	} else {
		f.outcome(kind, 1, f.seq)
		check(2, true, true)
	}
}

func TestFullPaymentPrefix(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	recipient := common.HexToAddress("0xc0ffee")
	other := common.HexToAddress("0xbabe")
	var secondAcceptanceTime uint64
	for batch := range 3 {
		var txs [][]byte
		for i := range protocol.MaxRequestPrefix {
			to, amount := recipient, uint64(1)
			if batch == 1 {
				to, amount = other, uint64(i+1)
			}
			txs = append(txs, f.tx(3, f.n.frozen.Hub, 0, "request", protocol.WithdrawPrincipal, uint64(1), to, amount))
		}
		f.clock += 5
		f.normal(txs...)
		if batch == 1 {
			secondAcceptanceTime = f.n.CurrentHeader().Time
		}
	}
	b := rawdb.ReadBlock(f.n.el, f.n.head.ExecutionHash, f.n.head.E)
	meta := f.n.native.Ledger.Meta
	if len(b.Withdrawals()) != state.PaymentLimit || meta.Head != 16 || meta.Tail != 32 || f.n.native.Ledger.HeapSize != 16 || f.n.native.ConsumedSequence != 48 || f.el().GetBalance(recipient).Uint64() != 16*params.GWei {
		t.Fatal("combined maturity, payment and request budgets")
	}
	f.clock += 5
	f.normal()
	for i, w := range f.steps[3].Withdrawals {
		want := types.Withdrawal{Index: uint64(16 + i), Validator: 1, Address: other, Amount: uint64(i + 1)}
		r := requestAt(t, f.replica.native, uint64(17+i))
		if *w != want || r.Status != state.Paid || r.AcceptedHeight != 2 || r.AcceptedTime != secondAcceptanceTime || r.EnqueueE != 3 || r.QueuePosition != uint64(16+i) {
			t.Fatalf("FIFO payment %d: %+v", i, w)
		}
	}
	if len(f.steps[3].Withdrawals) != 16 || f.el().GetBalance(other).CmpUint64(136*params.GWei) != 0 {
		t.Fatal("second FIFO prefix")
	}
	f.normal()
	final := *f.replica.native
	if len(f.steps[4].Withdrawals) != 16 || final.Ledger.Meta != (state.PaymentMeta{Head: 48, Tail: 48, NextIndex: 48}) || final.Custody.UnpaidPrincipalGwei != 0 || final.Members[1].PendingGwei != 0 || f.el().GetBalance(recipient).CmpUint64(32*params.GWei) != 0 {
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
	f.normal(f.tx(3, admin, 40000000, ""), f.tx(3, hub, 0, "setSequencerKey", uint64(1), f.keyID(op)), f.tx(3, hub, 0, "setSequencerKey", uint64(1), f.keyID(op)), f.tx(4, hub, 0, "authorizeSequencer", uint64(1), false))
	valid := f.reveal(1, newKey)
	invalid := valid
	invalid.Sequence = 2
	if _, err := f.admitKeyReveal(invalid); err == nil || requestAt(t, f.n.native, 1).Status != state.PendingKey || f.n.native.Members[1].Permission || f.n.native.Members[1].Key == (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(op)}) {
		t.Fatal("premature activation or invalid proof")
	}
	refs, sidecars := revealInputs(t, f.n.profile.Instance, []revealFixture{valid})
	f.block(consensus.Offer{Index: 2, Signer: f.other, KeyRevealWitnesses: sidecars, Input: protocol.Input{BidGwei: 1, KeyReveals: refs, Transactions: [][]byte{
		f.tx(4, hub, 0, "authorizeSequencer", uint64(1), true), f.tx(3, hub, 0, "request", protocol.Exit, uint64(1), common.Address{}, uint64(0)),
		f.tx(3, f.n.frozen.Hub, 3, "deposit", protocol.TopUp, uint64(1), owner),
		f.tx(3, hub, 0, "request", protocol.WithdrawPrincipal, uint64(1), owner, uint64(20999)),
		f.tx(4, hub, 0, "restoreSequencer", uint64(1)),
	}}})
	m := f.n.native.Members[1]
	if m.Key != (protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: f.keyID(op)}) || !m.Exiting || m.Exited || m.ActiveGwei != 0 || m.PendingGwei != 20999 || requestAt(t, f.n.native, 6).Status != state.Rejected || requestAt(t, f.n.native, 8).Status != state.Rejected {
		t.Fatal("exiting entity allowed replenishment or restoration")
	}
	for i, want := range []uint8{state.Accepted, state.Rejected, state.Accepted, state.Accepted, state.Accepted, state.Rejected, state.Reserved, state.Rejected} {
		if requestAt(t, f.replica.native, uint64(i+1)).Status != want {
			t.Fatalf("exit disposition %d", i+1)
		}
	}
	f.captureAccessList()
	balance := f.el().GetBalance(owner).Clone()
	f.clock += 5
	f.block(consensus.Offer{Index: 2, Signer: f.other, Input: protocol.Input{BidGwei: 1}})
	f.captureAccessList()
	m = f.replica.native.Members[1]
	if m.Exited || !m.Exiting || m.PendingGwei != 20999 || requestAt(t, f.replica.native, 7).Status != state.Reserved || len(f.steps[2].Withdrawals) != 0 || !f.el().GetBalance(owner).Eq(balance) {
		t.Fatal("maturity prematurely completed exit")
	}
	f.block(consensus.Offer{Index: 2, Signer: f.other, Input: protocol.Input{BidGwei: 1}})
	f.captureAccessList()
	m = f.replica.native.Members[1]
	want := types.Withdrawal{Index: 0, Validator: 1, Address: owner, Amount: 20999}
	balance.AddUint64(balance, want.Amount*params.GWei)
	if !m.Exiting || !m.Exited || m.PendingGwei != 0 || m.ActiveGwei != 0 || requestAt(t, f.replica.native, 7).Status != state.Paid || len(f.steps[3].Withdrawals) != 1 || *f.steps[3].Withdrawals[0] != want || !f.el().GetBalance(owner).Eq(balance) {
		t.Fatal("exit did not complete with exact principal payment")
	}
}

func TestRaisedBidClaim(t *testing.T) {
	t.Parallel()

	f := newRequestHistory(t, testgenesis.Approved(t))
	beneficiary := fixtureAddress(f.val)
	txs := [][]byte{
		f.tx(3, beneficiary, 30_000_000, ""),
		f.tx(1, f.n.frozen.Hub, 0, "request", protocol.ClaimBid, uint64(0), beneficiary, uint64(11)),
	}
	first := protocol.Input{BidGwei: 10, Transactions: txs}
	raise := protocol.Input{BidGwei: 12, Transactions: txs}
	// An extra transfer makes reuse of the earlier execution hash observable.
	raise.Transactions = append(raise.Transactions, f.tx(3, beneficiary, 1, ""))
	open, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	low, err := f.n.PreExecuteNormal(t.Context(), &open, 1, &first)
	if err != nil {
		t.Fatal(err)
	}
	high, err := f.n.PreExecuteNormal(t.Context(), &open, 1, &raise)
	if err != nil {
		t.Fatal(err)
	}
	if requestAt(t, &low.Native, 1).Status != state.Rejected || requestAt(t, &high.Native, 1).Status != state.Reserved ||
		low.Native.Tree.Root() == high.Native.Tree.Root() || low.Execution.Block.Hash() == high.Execution.Block.Hash() {
		t.Fatal("expected only the raised bid to fund the claim and a distinct execution header")
	}
	parent := f.n.Head()
	raisedBytes, err := protocol.MarshalSSZ(&raise)
	if err != nil {
		t.Fatal(err)
	}
	stale := protocol.Record{Open: open, Winner: protocol.SignedBid{Bid: protocol.Bid{SequencerIndex: 1, Amount: raise.BidGwei, ExecutionHash: low.Execution.Block.Hash()},
		Descriptor: protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, raisedBytes)}, OriginalInput: raisedBytes}
	if _, predicate, err := f.n.round().CheckCandidate(t.Context(), &stale); err != nil || predicate != consensus.InvalidExecutionHash {
		t.Fatalf("raised reveal with stale execution hash: %v", err)
	}
	if f.n.Head() != parent || f.n.native.ConsumedSequence != 0 {
		t.Fatal("pre-execution changed parent")
	}
	f.block(consensus.Offer{Index: 1, Signer: f.seq, Input: first}, consensus.Offer{Index: 1, Signer: f.seq, Input: raise})
	if f.n.head.ExecutionHash != high.Execution.Block.Hash() || f.n.head.ConsensusRoot != common.Hash(high.Native.Tree.Root()) || requestAt(t, f.n.native, 1).Status != state.Reserved {
		t.Fatal("installed result differs from raised candidate")
	}
	for _, tc := range []struct {
		input protocol.Input
		hash  common.Hash
	}{{first, low.Execution.Block.Hash()}, {raise, high.Execution.Block.Hash()}} {
		body, raw, err := f.seq.Intent(1, protocol.BidSigning, protocol.FirstAttempt, tc.input.BidGwei)
		if err != nil {
			t.Fatal(err)
		}
		want, err := protocol.MarshalSSZ(&tc.input)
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
	key := state.RewardKey{Kind: state.ValidatorBidClaimable, Beneficiary: state.Address(beneficiary)}
	claim, found, err := f.replica.native.Tree.Get(key)
	if err != nil || !found || claim.Total.CmpUint64(12) != 0 || claim.Reserved.CmpUint64(11) != 0 {
		t.Fatal("validator claim before payment", err)
	}
	expectedBalance := f.el().GetBalance(beneficiary).Clone()
	expectedBalance.AddUint64(expectedBalance, 11*params.GWei)
	f.normal()
	w := f.steps[1].Withdrawals
	claim, found, err = f.replica.native.Tree.Get(key)
	if err != nil || !found || claim.Total.CmpUint64(2) != 0 || !claim.Reserved.IsZero() || requestAt(t, f.replica.native, 1).Status != state.Paid ||
		len(w) != 1 || *w[0] != (types.Withdrawal{Index: 0, Validator: 0, Address: beneficiary, Amount: 11}) || !f.el().GetBalance(beneficiary).Eq(expectedBalance) {
		t.Fatal("validator FIFO payment or remaining claim", err)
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
	input := protocol.Input{BidGwei: 1, Transactions: [][]byte{f.tx(3, common.HexToAddress("0xb001"), 1, "")}}
	raw, err := protocol.MarshalSSZ(&input)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.n.PreExecuteNormal(t.Context(), &open, 2, &input)
	if err != nil {
		t.Fatal(err)
	}
	// Member 1 signs the actual execution result for member 2. Keep the bid,
	// selection and original input identical for both validator judgments.
	offer := f.committedCandidate(1, f.seq, raw, other.Execution.Block.Hash())
	penalty, err := f.n.ProduceAuction(t.Context(), &f.clock, f.val, []consensus.Offer{offer})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(penalty)
	if err != nil {
		t.Fatal(err)
	}
	if r.Open != open || r.Header.Kind != uint8(protocol.InvalidPayload) || r.Body.Predicate != consensus.InvalidExecutionHash {
		t.Fatal("expected an execution hash penalty for the original Open")
	}
	actual, err := f.n.PreExecuteNormal(t.Context(), &open, 1, &input)
	if err != nil {
		t.Fatal(err)
	}
	if actual.Execution.Block.Coinbase() == other.Execution.Block.Coinbase() || actual.Execution.Block.Root() == other.Execution.Block.Root() {
		t.Fatal("distinct tip recipients must produce different execution states")
	}
	r.Header.Kind = uint8(protocol.Normal)
	r.Body.Predicate = 0
	r.Body.ExecutionHash = other.Execution.Block.Hash()
	r.Header, err = f.n.round().Finalize(r, actual.Native, other.Execution, r.Body, r.Header.Time)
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
	if head.H != parent.H+1 || head.E != parent.E || head.ExecutionHash != parent.ExecutionHash || head.ExecutionRoot != parent.ExecutionRoot || !f.replica.native.Members[1].SlashRestricted {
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
	step.CandidateHeader = material.Candidate.Header
}

func TestRetainedPenaltyArchive(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	for range 12 {
		f.normal()
	}
	raw, err := protocol.MarshalSSZ(&protocol.Input{BidGwei: 2, Transactions: f.creationTransactions(1, 1)})
	if err != nil {
		t.Fatal(err)
	}
	f.block(attributedOffer(f, raw, common.Hash{1}))
	penalty := f.n.Head()
	before, err := f.n.History().ExportArchive(t.Context(), penalty.H)
	if err != nil || before.Candidate == nil || len(before.Candidate.Requests) == 0 {
		t.Fatal("missing penalty requests", err)
	}
	f.block(consensus.Offer{Index: 2, Signer: f.other, Input: protocol.Input{BidGwei: 1}})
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
		n.Coordinator().Lock()
		defer n.Coordinator().Unlock()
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
	if n.Head() != f.n.Head() || n.Head().E != penalty.E+1 || rawdb.ReadCanonicalHash(n.el, penalty.E+1) != n.Head().ExecutionHash || rawdb.HasHeader(n.el, crypto.Keccak256Hash(before.Candidate.Header), penalty.E+1) {
		t.Fatal("penalty candidate entered canonical history")
	}
	if err := n.PruneWitnesses(penalty.H, penalty.H); err != nil {
		t.Fatal(err)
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
		sig, err := signer.SignBid(f.t.Context(), &o, &b, raw, &f.clock)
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
	offer := consensus.Offer{Index: index, Signer: signer, Input: protocol.Input{BidGwei: 1, Transactions: txs}}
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
		if len(r.OriginalInput) != 0 || r.Header.Time < r.Selection.RevealDeadline || r.Body.Predicate != 0 {
			t.Fatal("expected absence at the closed reveal window")
		}
	case protocol.InvalidPayload:
		if err := protocol.UnmarshalSSZ(new(protocol.Input), r.OriginalInput); !errors.Is(err, sszutils.ErrUnexpectedEOF) || !bytes.Equal(r.OriginalInput, []byte{0xff}) || r.Body.Predicate != consensus.InvalidCandidateSSZ {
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
		return f.tx(4, hub, 0, "setParameters", uint64(2), [5]uint64{amount, 200, 1000})
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(adminKey.PublicKey), 40000000, ""), minimum(20000))
	restore := func(index uint64) []byte { return f.tx(4, hub, 0, "restoreSequencer", index) }
	check := func(index, bond uint64, restricted, exiting bool) {
		t.Helper()
		m := f.replica.native.Members[index]
		if m.ActiveGwei != bond || m.SlashRestricted != restricted || m.Exiting != exiting || m.Exited || !m.Permission || !m.EverQualified {
			t.Fatalf("H=%d member %d: %+v", f.n.head.H, index, m)
		}
	}
	f.outcome(protocol.InvalidPayload, 2, f.other)
	check(2, 20000, true, false)
	if f.replica.native.MinBond != 20000 {
		t.Fatal("expected slash to reach minimum exactly")
	}
	f.normal(restore(2), restore(2), minimum(19999))
	check(2, 20000, false, false)
	if requestAt(t, f.replica.native, 2).Status != state.Accepted || requestAt(t, f.replica.native, 3).Status != state.Rejected {
		t.Fatal("restoration must consume the restriction once")
	}
	f.outcome(protocol.InvalidPayload, 1, f.seq)
	check(1, 19998, true, true)
	if f.replica.native.MinBond != 19999 || f.replica.native.Custody.PendingPenaltyGwei != 1000 {
		t.Fatal("slash below minimum or pending liability")
	}
	f.outcome(protocol.Normal, 2, f.other, restore(1), minimum(19000))
	f.outcome(protocol.Normal, 2, f.other, restore(1))
	check(1, 19998, true, true)
	if f.replica.native.MinBond != 19000 || requestAt(t, f.replica.native, 5).Status != state.Rejected || requestAt(t, f.replica.native, 7).Status != state.Rejected {
		t.Fatal("exit restoration or successor minimum")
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
		return f.tx(4, hub, 0, "setParameters", uint64(3), [5]uint64{1, 10, seconds})
	}
	recipient := common.HexToAddress("0xcafe")
	withdraw := func(amount uint64) []byte {
		return f.tx(3, hub, 0, "request", protocol.WithdrawPrincipal, uint64(1), recipient, amount)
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
	candidate, err := f.replica.PreExecuteNormal(t.Context(), &open, 1, &protocol.Input{BidGwei: 1})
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
	route, err := consensus.SignPeerRecord(t.Context(), old, parent.Instance, 0, id, now+protocol.RouteLifetimeSeconds)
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
	if got := f.el().GetCode(addr); !bytes.Equal(got, types.AddressToDelegation(target)) {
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
		f.tx(4, f.n.frozen.Hub, 0, "setParameters", uint64(1), [5]uint64{1, 1, 1, 0, 0}))
	vault := f.n.frozen.OperationsVault
	before := new(uint256.Int).Set(f.el().GetBalance(vault))
	f.normal(f.tx(3, addr, 1, ""))
	if f.n.daPrice() != 0 || !before.Eq(f.el().GetBalance(vault)) {
		t.Fatal("zero DA price changed vault balance")
	}

}

func TestFinalizedKeyRotationRecovery(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	next := validatorSigner(t, t.TempDir(), 7)
	t.Cleanup(func() { _ = next.Close() })
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 30000000, ""),
		f.tx(4, f.n.frozen.Hub, 0, "appointValidator", fixtureAddress(next), f.keyID(next.PublicKey())))
	reveal := f.reveal(1, fixtureFor(next).key)
	f.withReveals([]revealFixture{reveal})
	f.val = next
	f.normal()
	last := validatorSigner(t, t.TempDir(), 8)
	t.Cleanup(func() { _ = last.Close() })
	f.normal(f.tx(4, f.n.frozen.Hub, 0, "appointValidator", fixtureAddress(last), f.keyID(last.PublicKey())))
	second := f.reveal(2, fixtureFor(last).key)
	f.withReveals([]revealFixture{second})
	f.val = last
	f.normal()
	recovered := checkCommitmentOnlyKeyReplay(t, f, []revealFixture{reveal, second})
	retired := next.Key().Record(protocol.NetworkInstanceID(f.n.profile.Instance))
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
	if err := recovered.restoreSnapshotPublicKeys(&snap, recovered.Head().H); err != nil {
		t.Fatal(err)
	}
	snap.PublicKeys = slices.DeleteFunc(snap.PublicKeys, func(o chainsnapshot.PublicKeyOpening) bool { return o.Key == retired })
	if err := recovered.restoreSnapshotPublicKeys(&snap, recovered.Head().H); err == nil {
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
			f.normal(f.creationTransactions(1, 1)...)
			refs, _ := revealInputs(t, f.n.profile.Instance, f.creationReveals(1, 1))
			raw, err := protocol.MarshalSSZ(&protocol.Input{BidGwei: 1, Transactions: make([][]byte, count), KeyReveals: refs})
			if err != nil {
				t.Fatal(err)
			}
			parent := f.n.Head()
			offer := f.committedCandidate(1, f.seq, raw, common.Hash{})
			signed, err := f.n.ProduceAuction(t.Context(), &f.clock, f.val, []consensus.Offer{offer})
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
			if err != nil || r.Body.Predicate != consensus.InvalidTransactionCount || len(r.KeyRevealWitnesses) != 0 {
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
		f.tx(4, f.n.frozen.Hub, 0, "appointValidator", fixtureAddress(f.other), f.keyID(testkeys.PublicKey(next))))
	refs, witnesses := revealInputs(t, f.n.profile.Instance, []revealFixture{f.reveal(1, next)})
	raw, err := protocol.MarshalSSZ(&protocol.Input{BidGwei: 1, KeyReveals: refs})
	if err != nil {
		t.Fatal(err)
	}
	parent := f.n.Head()
	substitute := witnesses[0]
	substitute.Proof = bytes.Clone(substitute.Proof)
	substitute.Proof[0] ^= 1
	for _, sidecars := range [][]protocol.KeyRevealSidecar{nil, {substitute}} {
		offer := f.committedCandidate(1, f.seq, raw, common.Hash{}, sidecars...)
		if _, err := f.n.ProduceAuction(t.Context(), &f.clock, f.val, []consensus.Offer{offer}); !errors.Is(err, protocol.ErrKeyRevealUnavailable) {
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
	f.normal(f.creationTransactions(count, 1)...)
	queued := f.n.Head()
	escrow := f.n.frozen.Escrow
	unit := big.NewInt(params.GWei)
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
	member := f.n.native.Members[2]
	bad := slices.Clone(good)
	last := &bad[len(bad)-1]
	last.Proof = bytes.Clone(last.Proof)
	last.Proof[0] ^= 1
	refs, witnesses := revealInputs(t, f.n.profile.Instance, bad)
	input := protocol.Input{BidGwei: 1, KeyReveals: refs, Transactions: [][]byte{{}}}
	size, err := protocol.SizeSSZ(&input)
	if err != nil {
		t.Fatal(err)
	}
	input.Transactions[0] = make([]byte, protocol.MinCandidateBytes-size)
	raw, err := protocol.MarshalSSZ(&input)
	if err != nil || len(raw) != protocol.MinCandidateBytes {
		t.Fatalf("maximum candidate size %d: %v", len(raw), err)
	}
	f.block(f.committedCandidate(2, f.other, raw, common.Hash{}, witnesses...))
	step := f.steps[2]
	r, err := protocol.DecodeRecord(step.Record)
	if err != nil {
		t.Fatal(err)
	}
	if protocol.CommitResult(r.Header.Kind) != protocol.InvalidPayload || r.Body.Predicate != consensus.InvalidKeyReveal || !bytes.Equal(r.OriginalInput, raw) {
		t.Fatal("missing attributed KeyReveal penalty")
	}
	if fault, _ := r.Body.KeyRevealFault(); fault == nil || *fault != (protocol.KeyRevealFaultLocator{Index: 15, Stage: protocol.KeyRevealFaultPoP}) {
		t.Fatalf("incorrect first KeyReveal fault: %+v", fault)
	}
	inputs, err := r.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	f.steps[2].AuthStatementRoots, err = inputs.AuthRoots(protocol.BlockIDDomain(f.n.profile.BlockDomain))
	if err != nil || len(f.steps[2].AuthStatementRoots) != protocol.BaseReplaySignatureCount+16 {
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
	slash := after.SlashGwei
	custody.BondGwei -= slash
	custody.PendingPenaltyGwei += slash
	if f.replica.Head().H != parent.H+1 || f.replica.Head().E != parent.E || f.replica.Head().ExecutionHash != parent.ExecutionHash ||
		f.replica.Head().ExecutionRoot != parent.ExecutionRoot || after.Custody != custody ||
		after.Members[2].ActiveGwei != member.ActiveGwei-slash || !after.Members[2].SlashRestricted ||
		!f.el().GetBalance(escrow).Eq(deposits) {
		t.Fatal("penalty changed execution or failed to charge the winner exactly once")
	}
	for _, reveal := range good {
		if requestAt(t, after, reveal.Sequence).Status != state.PendingKey {
			t.Fatal("penalty consumed pending request", reveal.Sequence)
		}
	}

	manifest, blobs, err := da.BuildBatch([][]byte{step.Record}, protocol.BlockIDDomain(f.n.profile.BlockDomain))
	if err != nil {
		t.Fatal(err)
	}
	restored, err := da.RecoverBatch(manifest, blobs, protocol.BlockIDDomain(f.n.profile.BlockDomain))
	if err != nil || len(restored) != 1 || !sameReplayBytes(restored[0], step.Record) {
		t.Fatal("Proven Replay lost committed penalty evidence", err)
	}
	treasury := f.n.frozen.Treasury
	settled := new(uint256.Int).AddUint64(f.el().GetBalance(treasury), slash*params.GWei)
	f.withReveals(good[:1])
	deposits.Sub(deposits, uint256.MustFromBig(unit))
	if requestAt(t, f.replica.native, 1).Status != state.Accepted || requestAt(t, f.replica.native, 2).Status != state.PendingKey ||
		f.replica.native.Custody.PendingPenaltyGwei != 0 || !f.el().GetBalance(treasury).Eq(settled) || !f.el().GetBalance(escrow).Eq(deposits) {
		t.Fatal("next NORMAL failed to settle or resolve the pending request independently")
	}
	active := state.RequestContext{SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Profile), Parent: f.replica.native, Hub: f.n.frozen.Hub, Instance: f.n.profile.Instance}
	goodRefs, goodWitnesses := revealInputs(t, f.n.profile.Instance, good[:1])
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
			altered.Body.Evidence = protocol.DecisionEvidence{Variant: protocol.KeyRevealFaultEvidenceSelector, Data: protocol.KeyRevealFaultLocator{Index: 14, Stage: protocol.KeyRevealFaultPoP}}
			altered.Header.BodyRoot, err = protocol.HashTreeRoot(&altered.Body)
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
			inputs, err := altered.ReplayInputs()
			if err != nil {
				t.Fatal(err)
			}
			inputs.Header = r.Header
			if _, err := verifier.verificationRound().ReplayAccepted(t.Context(), &inputs, protocol.BlockIDDomain(verifier.profile.BlockDomain)); err == nil {
				t.Fatalf("finalized replay with incorrect fault locator: %v", err)
			}
		}
		if err := verifier.Import(t.Context(), f.steps[i].Record); err != nil {
			t.Fatalf("valid history at H=%d after rejected alternatives: %v", i+1, err)
		}
	}

	checkPrunedKeyRevealPenalty(t, verifier, f.steps, goodRefs[0], f.replica.native.Custody)

	// Its proof is still valid, but the request accepted at H4 is terminal.
	terminal, err := protocol.MarshalSSZ(&protocol.Input{BidGwei: 1, KeyReveals: goodRefs})
	if err != nil {
		t.Fatal(err)
	}
	installed := f.replica.Head()
	activeBond := f.replica.native.Members[1].ActiveGwei
	f.block(f.committedCandidate(1, f.seq, terminal, common.Hash{}))
	repeated, err := protocol.DecodeRecord(f.steps[4].Record)
	if err != nil {
		t.Fatal(err)
	}
	if protocol.CommitResult(repeated.Header.Kind) != protocol.InvalidPayload || repeated.Body.Predicate != consensus.InvalidKeyReveal ||
		f.replica.Head().E != installed.E || f.replica.Head().ExecutionHash != installed.ExecutionHash ||
		f.replica.native.Members[1].ActiveGwei != activeBond-slash || f.replica.native.Custody.PendingPenaltyGwei != slash ||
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
	domain := protocol.BlockIDDomain(f.n.profile.BlockDomain)
	rows := recovered.cl.NewIterator([]byte("public-key/"), nil)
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
		if err := recovered.cl.Delete(key); err != nil {
			t.Fatal(err)
		}
	}
	signedRecovery := installed(t, t.TempDir(), f.n.image)
	t.Cleanup(func() { _ = signedRecovery.Close() })
	for _, key := range keys {
		if err := signedRecovery.cl.Delete(key); err != nil {
			t.Fatal(err)
		}
	}
	for i, step := range f.steps {
		manifest, blobs, err := da.BuildBatch([][]byte{step.Record}, domain)
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := da.RecoverBatch(manifest, blobs, domain)
		if err != nil || len(inputs) != 1 {
			t.Fatalf("open commitment-only DA carrier: %v", err)
		}
		input := &inputs[0]
		raw, err := protocol.MarshalSSZ(input)
		if err != nil {
			t.Fatal(err)
		}
		for _, reveal := range detached {
			if bytes.Contains(raw, reveal.PublicKey) || bytes.Contains(raw, reveal.Proof) {
				t.Fatalf("raw key or proof published at H%d", input.Header.Height)
			}
		}
		if err := recovered.ApplyAcceptedReplay(t.Context(), input); err != nil {
			t.Fatalf("replay H%d without key preimages: %v", input.Header.Height, err)
		}
		if i == 0 || i == len(f.steps)-1 {
			if err := signedRecovery.Import(t.Context(), step.Record); err != nil {
				t.Fatalf("import signed H%d through its attached role keys: %v", input.Header.Height, err)
			}
		} else if err := signedRecovery.ApplyAcceptedReplay(t.Context(), input); err != nil {
			t.Fatalf("replay unsigned prefix H%d before signed successor: %v", input.Header.Height, err)
		}
		if _, err := recovered.History().VerifyInstalledRecord(input.Header.Height, step.Record); err != nil {
			t.Fatalf("verify signed carrier over recovered H%d: %v", input.Header.Height, err)
		}
		record, err := protocol.DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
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
					if _, err := existing.History().VerifyInstalledRecord(input.Header.Height, wire); err == nil {
						t.Fatalf("verified %s over installed H%d", tc.name, input.Header.Height)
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
	recovered, err = OpenNode(destination, f.n.image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recovered.Close() })
	if recovered.Head() != f.replica.Head() {
		t.Fatal("commitment-only history could not reopen")
	}
	if _, err := recovered.Produce(t.Context(), &f.clock, f.val, f.seq, protocol.Input{BidGwei: 1}); !errors.Is(err, storage.ErrPublicKeyUnavailable) {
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
	const winner = 2
	const depositGwei = 1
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
	rejected := requestAt(t, f.replica.native, sequence)
	deposit := uint256.NewInt(depositGwei * params.GWei)
	if protocol.CommitResult(resolved.Header.Kind) != protocol.Normal || rejected.Status != state.Rejected ||
		requestAt(t, f.replica.native, 1).Status != state.Accepted || len(f.replica.native.Members) != roles+1 ||
		f.replica.native.Custody.PendingPenaltyGwei != 0 || !f.el().GetBalance(f.n.frozen.Escrow).Eq(deposit) {
		t.Fatal("valid second reveal did not produce a business rejection with refundable principal")
	}

	parent := f.replica.Head()
	prior := f.replica.native.Members[winner]
	slash := f.replica.native.SlashGwei
	repeatedRefs, _ := revealInputs(t, f.n.profile.Instance, []revealFixture{reveal})
	replayed, err := protocol.MarshalSSZ(&protocol.Input{BidGwei: 1, KeyReveals: repeatedRefs})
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
	if protocol.CommitResult(repeated.Header.Kind) != protocol.InvalidPayload || repeated.Body.Predicate != consensus.InvalidKeyReveal ||
		!bytes.Equal(repeated.OriginalInput, replayed) || after.H != parent.H+1 || after.E != parent.E ||
		after.ExecutionHash != parent.ExecutionHash || after.ExecutionRoot != parent.ExecutionRoot ||
		f.replica.native.Members[winner].ActiveGwei != prior.ActiveGwei-slash || f.replica.native.Custody.PendingPenaltyGwei != slash ||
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
		return protocol.Hash(crypto.Keccak256Hash(domain[:], f.n.profile.Instance[:],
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
	request := state.RequestContext{SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Profile), Parent: &opened, Hub: f.n.frozen.Hub, Instance: f.n.profile.Instance}
	refs, witnesses := revealInputs(t, f.n.profile.Instance, []revealFixture{reveal})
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
	native, err := verifier.native.ApplyDiscipline(r.Winner.Bid.SequencerIndex, r.Header.Time, protocol.InvalidPayload)
	if err != nil {
		t.Fatal(err)
	}
	// Retain the valid candidate and winning Bid. Give the false judgment a
	// valid Validator signature and the roots of the claimed slash transition.
	r.Body.Predicate = consensus.InvalidKeyReveal
	r.Body.Evidence = protocol.DecisionEvidence{Variant: protocol.KeyRevealFaultEvidenceSelector, Data: protocol.KeyRevealFaultLocator{Stage: protocol.KeyRevealFaultPoP}}
	r.Body.ExecutionHash = parent.ExecutionHash
	r.Header.Kind = uint8(protocol.InvalidPayload)
	r.Header.ExecutionHash = parent.ExecutionHash
	r.Header.ConsensusRoot = common.Hash(native.Tree.Root())
	r.Header.BodyRoot, err = protocol.HashTreeRoot(&r.Body)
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
	context := state.RequestContext{SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Profile), Parent: &parent, Hub: verifier.frozen.Hub, Instance: verifier.profile.Instance, Height: r.Header.Height}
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
			refs, witnesses := revealInputs(t, verifier.profile.Instance, tc.reveals)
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

func sameReplayBytes(input protocol.ReplayRecord, signed []byte) bool {
	r, err := protocol.DecodeRecord(signed)
	if err != nil {
		return false
	}
	expected, err := r.ReplayInputs()
	return err == nil && reflect.DeepEqual(input, expected)
}

func TestBusinessRejectedKeyAvailability(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	const sequence = protocol.MaxKeyRevealsPerCandidate
	f.normal(f.creationTransactions(sequence, 1)...)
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
	domain := protocol.BlockIDDomain(f.n.profile.BlockDomain)
	m, blobs, err := da.BuildBatch([][]byte{f.steps[0].Record, f.steps[1].Record}, domain)
	if err != nil {
		t.Fatal(err)
	}
	records, dict, err := da.RecoverBatchWithKeys(m, blobs, nil, domain, f.n.image.ProfilesAt)
	if err != nil || len(dict) != sequence || !bytes.Equal(dict[ref.KeyID].PublicKey, pub) {
		t.Fatal("Genesis DA recovery lost the only opening", err)
	}
	dst := installed(t, t.TempDir(), f.n.image)
	defer func() { _ = dst.Close() }()
	for _, r := range records {
		if err := dst.ApplyAcceptedReplay(t.Context(), &r); err != nil {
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
	update := func(values [5]uint64) []byte { return f.tx(4, f.n.frozen.Hub, 0, "setParameters", uint64(5), values) }
	key := state.RewardKey{Kind: state.ValidatorBidClaimable, Beneficiary: f.n.native.Validator}
	startPool := f.n.native.Custody.RewardPoolGwei
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	input0 := protocol.Input{Transactions: [][]byte{
		f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, ""),
		update([5]uint64{90_000_000}), update([5]uint64{0, 8192}), update([5]uint64{120_000_000, 8192, 2 << 20}), update([5]uint64{0, 0, 2 << 20}),
	}}
	f.block(consensus.Offer{Index: 1, Signer: f.seq, Input: input0})
	if _, ok, err := f.n.native.Tree.Get(key); ok || err != nil || f.n.native.Custody.RewardPoolGwei != startPool-f.n.native.FixedReward {
		t.Fatal("zero bid created credit or skipped reward", err)
	}
	for i, want := range []uint8{state.Accepted, state.Accepted, state.Rejected, state.Accepted} {
		if got := requestAt(t, f.n.native, uint64(i+1)); uint8(got.Status) != want {
			t.Fatalf("request %d: %+v", i+1, got)
		}
	}
	if f.n.CurrentHeader().GasLimit != 60_000_000 || f.n.native.Execution != (protocol.ExecutionParameters{TargetGasLimit: 90_000_000, MaxTransactions: 8192, MaxCandidateBytes: 2 << 20}) {
		t.Fatal("non-atomic update or early activation")
	}
	parent := f.n.Head()
	f.block(consensus.Offer{Index: 2, Signer: f.other, Deliver: func(ctx context.Context, s protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
		return consensus.Delivery{WindowClosed: true}, f.clock.WaitUntil(ctx, s.Selection.RevealDeadline)
	}})
	if f.n.Head().ExecutionHash != parent.ExecutionHash || f.n.Head().E != parent.E {
		t.Fatal("CL-only advanced execution")
	}
	f.normal(update([5]uint64{200_000_000}))
	before, ok, err := f.n.native.Tree.Get(key)
	if err != nil || !ok || f.n.CurrentHeader().GasLimit != 60_058_592 {
		t.Fatal("first ramp step", err)
	}
	f.block(consensus.Offer{Index: 1, Signer: f.seq})
	after, ok, err := f.n.native.Tree.Get(key)
	if err != nil || !ok || after != before || f.n.CurrentHeader().GasLimit != 60_117_241 {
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
	f.replica.publishInstalledView()
	snap.Config.Execution.TargetGasLimit++
	if _, err := restore(); err == nil || !strings.Contains(err.Error(), "snapshot consensus root mismatch") {
		t.Fatal("snapshot did not authenticate target", err)
	}
	client := f.rpcClient()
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
	input := protocol.Input{BidGwei: 2, Transactions: make([][]byte, 8193), KeyReveals: []protocol.KeyRevealCommitment{{Sequence: 99}}}
	raw, err := protocol.MarshalSSZ(&input)
	if err != nil {
		t.Fatal(err)
	}
	parent = f.n.Head()
	f.block(malformedResourceOffer(f, raw))
	if err := recovered.Import(t.Context(), f.steps[4].Record); err != nil || recovered.Head() != f.n.Head() {
		t.Fatal("restarted node diverged", err)
	}
	r, err := protocol.DecodeRecord(f.steps[4].Record)
	if err != nil || r.Body.Predicate != consensus.InvalidTransactionCount || len(r.KeyRevealWitnesses) != 0 || parent.ExecutionHash != f.n.Head().ExecutionHash {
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
