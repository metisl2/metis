package dapublisher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/txmanager"
)

func TestPublicationVector(t *testing.T) {
	t.Chdir("../..")
	source, err := jsonfile.Read[struct {
		Manifest            da.BatchManifest
		BlobVersionedHashes []common.Hash
	}]("spec/testvectors/da/maximum-record-openings.json")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := source.Manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	const offset uint32 = 1
	proof, err := da.BlobRangeProof(source.BlobVersionedHashes, int(offset), 1)
	if err != nil {
		t.Fatal(err)
	}

	contract, err := registryABI()
	if err != nil {
		t.Fatal(err)
	}
	txData, err := contract.Pack("publishDA", source.Manifest, offset, proof)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := source.Manifest.ABIEncode()
	if err != nil || len(txData) != 4+len(canonical)+(3+len(proof))*common.HashLength || !bytes.Equal(txData[4:4+len(canonical)], canonical) {
		t.Fatal("publication calldata does not carry the canonical static manifest", err)
	}
	tx := types.NewTx(&types.BlobTx{
		Data: txData, BlobHashes: []common.Hash{source.BlobVersionedHashes[offset]},
		Sidecar: &types.BlobTxSidecar{Blobs: make([]kzg4844.Blob, 1)},
	})
	decoded, _, err := frozenPublication(tx, batch, offset, source.BlobVersionedHashes)
	if err != nil || decoded != source.Manifest {
		t.Fatal("publisher could not recover manifest from the signed archive input", err)
	}
	if _, _, err = frozenPublication(tx, batch, offset-1, source.BlobVersionedHashes); err == nil {
		t.Fatal("archive accepted publication with the wrong position")
	}
	proof[0][0] ^= 1
	wrong, err := contract.Pack("publishDA", source.Manifest, offset, proof)
	if err != nil {
		t.Fatal(err)
	}
	tx = types.NewTx(&types.BlobTx{Data: wrong, BlobHashes: tx.BlobHashes(), Sidecar: tx.BlobTxSidecar()})
	if _, _, err = frozenPublication(tx, batch, offset, source.BlobVersionedHashes); err == nil {
		t.Fatal("archive accepted a transaction with a substituted range proof")
	}
}

type publisherRPC struct {
	reverted, revoked bool
	nonce             hexutil.Uint64
}

func (publisherRPC) Call(map[string]json.RawMessage, json.RawMessage) hexutil.Bytes {
	return common.Hash{}.Bytes()
}

func (publisherRPC) GetLogs(map[string]json.RawMessage) []types.Log { return []types.Log{} }
func (p publisherRPC) GetTransactionReceipt(_ common.Hash) (json.RawMessage, error) {
	if !p.reverted {
		return json.RawMessage("null"), nil
	}
	return json.Marshal(types.Receipt{Status: types.ReceiptStatusFailed, Logs: []*types.Log{}, BlockNumber: big.NewInt(10)})
}

func (p publisherRPC) GetTransactionCount(_ common.Address, ref rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if ref.BlockNumber != nil && *ref.BlockNumber == rpc.PendingBlockNumber {
		return p.nonce, nil
	}
	if ref.BlockHash == nil || *ref.BlockHash != p.GetBlockByNumber("latest", false).Hash() {
		return 0, errors.New("nonce reconciliation must use the publication state block")
	}
	return p.nonce, nil
}

func (publisherRPC) MaxPriorityFeePerGas() hexutil.Uint64 { return 1 }
func (publisherRPC) BlobBaseFee() hexutil.Uint64          { return 1 }
func (publisherRPC) GetBlockByNumber(string, bool) *types.Header {
	return &types.Header{Number: big.NewInt(10), Difficulty: new(big.Int), BaseFee: big.NewInt(1)}
}

func (p publisherRPC) EstimateGas(_ map[string]json.RawMessage, ref rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if ref.BlockHash == nil || *ref.BlockHash != p.GetBlockByNumber("latest", false).Hash() {
		return 0, errors.New("simulation must use publication head")
	}
	if p.revoked {
		return 0, errors.New("publisher authorization revoked")
	}
	return 50000, nil
}

func TestPublicationStatusRetainsReorgObservations(t *testing.T) {
	id, sender := common.Hash{1}, common.Address{2}
	o := publicationObservation{BatchID: id, BatchBlobCount: 3, Index: 2, Publisher: sender, PreparedAt: time.Now().UTC()}
	first := types.Receipt{TxHash: common.Hash{3}, BlockHash: common.Hash{4}, BlockNumber: big.NewInt(7)}
	o.reconcile(&first)
	includedAt := o.Included.ObservedAt
	o.reconcile(&first)
	if !o.Included.ObservedAt.Equal(includedAt) || len(o.PastInclusions) != 0 {
		t.Fatal("unchanged receipt reset inclusion timing")
	}
	o.reconcile(nil)
	if o.Included != nil || len(o.PastInclusions) != 1 || o.PastInclusions[0].NoLongerObservedAt == nil {
		t.Fatal("old inclusion still current")
	}
	next := types.Receipt{TxHash: first.TxHash, BlockHash: common.Hash{5}, BlockNumber: big.NewInt(8), TransactionIndex: 2}
	o.reconcile(&next)
	var out bytes.Buffer
	if err := json.NewEncoder(&out).Encode(o); err != nil {
		t.Fatal(err)
	}
	var got publicationObservation
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, o) {
		t.Fatalf("audit output differs from journal: %s", out.Bytes())
	}
}

type versionReceiptRPC struct {
	fail common.Hash
	raw  []byte
	publisherRPC
	receipts   map[common.Hash]*types.Receipt
	broadcasts int
	external   *types.Transaction
	logs       []types.Log
	profile    common.Hash
}

func (p *versionReceiptRPC) SendRawTransaction(raw hexutil.Bytes) (common.Hash, error) {
	p.raw = raw
	p.broadcasts++
	return common.Hash{}, errors.New("broadcast response lost")
}

func (p *versionReceiptRPC) GetTransactionByHash(hash common.Hash) (json.RawMessage, error) {
	if p.external != nil && p.external.Hash() == hash {
		raw, err := json.Marshal(p.external)
		if err != nil {
			return nil, err
		}
		var result map[string]json.RawMessage
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		result["blockNumber"] = json.RawMessage(`"0xa"`)
		return json.Marshal(result)
	}
	return json.RawMessage("null"), nil
}

func (p *versionReceiptRPC) GetLogs(map[string]json.RawMessage) []types.Log { return p.logs }
func (p *versionReceiptRPC) GetTransactionReceipt(h common.Hash) (json.RawMessage, error) {
	if h == p.fail {
		return nil, errors.New("incomplete lookup")
	}
	return json.Marshal(p.receipts[h])
}

func (p *versionReceiptRPC) Call(call struct{ Input hexutil.Bytes }, _ json.RawMessage) hexutil.Bytes {
	if len(call.Input) > 4 {
		if len(p.logs) > 0 {
			return common.BigToHash(big.NewInt(1)).Bytes()
		}
		return common.Hash{}.Bytes()
	}
	if p.profile != (common.Hash{}) && bytes.Equal(call.Input, crypto.Keccak256([]byte("settlementProfile()"))[:4]) {
		return p.profile.Bytes()
	}
	return common.Hash{17}.Bytes()
}

func (*versionReceiptRPC) GetBalance(common.Address, rpc.BlockNumberOrHash) hexutil.Uint64 {
	return 1000000000
}

func (*versionReceiptRPC) ChainId() hexutil.Uint64 { return 777 }
func TestWinningPublicationVersionAfterRestart(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	dir := t.TempDir()
	backend := &versionReceiptRPC{receipts: make(map[common.Hash]*types.Receipt)}
	backend.nonce = 1
	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("eth", backend); err != nil {
		t.Fatal(err)
	}
	client := ethclient.NewClient(rpc.DialInProc(server))
	defer client.Close()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	to := common.Address{3}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	chain := big.NewInt(777)
	header := backend.GetBlockByNumber("latest", false)
	domain := txmanager.Domain{Sender: sender, Genesis: header.Hash(), ChainID: chain, AllowReorg: true}
	v := txmanager.View{Block: header}
	if err = txmanager.Initialize(ctx, dir, domain, client, v); err != nil {
		t.Fatal(err)
	}
	view := settlementView{Head: header, Network: common.Hash{17}}
	view.Address, view.ChainID, view.GenesisHash = to, chain.String(), header.Hash()
	view.Instance, view.Profile = common.Hash{17}, common.Hash{17}
	if _, err = view.verifySigningEndpoint(ctx, client); err != nil {
		t.Fatal(err)
	}
	wrong := view
	wrong.Profile[0] ^= 1
	if _, err = wrong.verifySigningEndpoint(ctx, client); err == nil {
		t.Fatal("misrouted publication")
	}
	keyfile, password := filepath.Join(dir, "key.json"), filepath.Join(dir, "password")
	if err = keystore.Save(keyfile, key, []byte("test"), keystore.LightKDFParams()); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(password, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	signer := signing.WorkingKey{Sender: sender, KeystoreFile: keyfile, PasswordFile: password}
	var blob kzg4844.Blob
	c, err := kzg4844.BlobToCommitment(&blob)
	if err != nil {
		t.Fatal(err)
	}
	sidecar := types.NewBlobTxSidecar(types.BlobSidecarVersion0, []kzg4844.Blob{blob}, []kzg4844.Commitment{c}, nil)
	if err = sidecar.ToV1(); err != nil {
		t.Fatal(err)
	}
	hashes := sidecar.BlobHashes()
	manifest := da.BatchManifest{NetworkInstanceID: view.Network, EncodedLength: 1, BlobHashesRoot: da.BlobHashRoot(hashes)}
	id, err := manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	contract, err := registryABI()
	if err != nil {
		t.Fatal(err)
	}
	proof, err := da.BlobRangeProof(hashes, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	call, err := contract.Pack(publishDAMethod, manifest, uint32(0), proof)
	if err != nil {
		t.Fatal(err)
	}
	intent := txmanager.Intent{Purpose: publishDAMethod, Authorization: common.Hash{1}, Profile: view.Profile, Publication: &txmanager.Publication{Network: view.Network, Target: view.Key(), BatchID: id, Commitment: hashes[0]}}
	approved := true
	open := func() *txmanager.Manager {
		m, e := txmanager.Open(dir, domain, client, signer, func(context.Context, txmanager.View, txmanager.Intent, *types.Transaction) (*txmanager.SpendingApproval, error) {
			if !approved {
				return nil, errors.New("revoked")
			}
			return &txmanager.SpendingApproval{Daily: big.NewInt(1e9), Cumulative: big.NewInt(1e9), Balance: big.NewInt(1e9), MinimumBalance: new(big.Int)}, nil
		})
		if e != nil {
			t.Fatal(e)
		}
		return m
	}
	m := open()
	defer func() { _ = m.Close() }()
	nonce := uint64(1)
	build := func(price uint64) *types.Transaction {
		return types.NewTx(&types.BlobTx{ChainID: uint256.MustFromBig(chain), Nonce: nonce, Data: call, GasTipCap: uint256.NewInt(price), GasFeeCap: uint256.NewInt(price), Gas: 60000, To: to, Value: new(uint256.Int), BlobFeeCap: uint256.NewInt(price), BlobHashes: hashes, Sidecar: sidecar})
	}
	first := build(2)
	malformed := *sidecar
	malformed.Proofs = malformed.Proofs[:1]
	if _, e := m.Submit(ctx, v, intent, first.WithBlobTxSidecar(&malformed), false); e == nil || backend.broadcasts != 0 {
		t.Fatal("accepted incomplete cell proofs", e)
	}
	m.BeforeBroadcast = func(context.Context, txmanager.View, txmanager.Intent, *types.Transaction) error {
		return errors.New("archive missing")
	}
	hash, e := m.Submit(ctx, v, intent, first, false)
	if e == nil || backend.broadcasts != 0 || hash == (common.Hash{}) {
		t.Fatal("missing archive did not block broadcast", e)
	}
	if err = m.Close(); err != nil {
		t.Fatal(err)
	}
	m = open()
	r, e := m.Record(1)
	if e != nil {
		t.Fatal(e)
	}
	old, e := r.Versions[0].Request()
	if e != nil || !reflect.DeepEqual(old.BlobTxSidecar(), sidecar) {
		t.Fatal("sidecar unavailable", e)
	}
	approved = false
	if _, e = m.Submit(ctx, v, intent, old, false); e == nil || backend.broadcasts != 0 {
		t.Fatal("revoked replay")
	}
	approved = true
	if got, e := m.Submit(ctx, v, intent, old, false); e == nil || got != hash || !bytes.Equal(backend.raw, r.Versions[0].Raw) {
		t.Fatal("lost reply or changed replay", e)
	}
	if _, e = m.Submit(ctx, v, intent, build(5), true); e == nil || backend.broadcasts != 2 {
		t.Fatal("replacement not attempted", e)
	}
	if err = m.Close(); err != nil {
		t.Fatal(err)
	}
	m = open()
	r, err = m.Record(1)
	if err != nil || len(r.Versions) != 2 || r.Versions[0].SigningAttempts != 1 {
		t.Fatal("lost version", err)
	}
	t.Run("rotating observations", func(t *testing.T) {
		monitor, err := telemetry.StartWorker("", filepath.Join(dir, "status.json"), "publisher")
		if err != nil {
			t.Fatal(err)
		}
		defer monitor.Close()
		a := account{Domain: domain, TaskDirectory: t.TempDir(), client: client, view: view, manager: m}
		// The worker stopped between saving this position and writing
		// its signing request. Another position acquired the nonce.
		watched := publicationObservation{Nonce: &nonce, BatchID: common.Hash{8}, Publisher: sender, Target: view.SettlementTarget, Network: view.Network, BlobHashes: hashes}
		active := watched
		active.BatchID = id
		active.Nonce = &nonce
		for _, o := range []*publicationObservation{&watched, &active} {
			if err = o.save(m); err != nil {
				t.Fatal(err)
			}
			if err = m.Track(o.key(), true); err != nil {
				t.Fatal(err)
			}
		}
		var after string
		for range 2 {
			if err = a.round(ctx, nil, &after, monitor); err != nil {
				t.Fatal(err)
			}
		}
		if err = watched.load(m); err != nil || watched.Nonce != nil || watched.LastCheckedAt.IsZero() || a.task.BatchID != id || backend.broadcasts != 2 {
			t.Fatal("stalled coverage", err)
		}
	})
	backend.nonce = 2
	backend.fail = r.Versions[1].Hash
	if _, err = m.Reconcile(ctx, v); err == nil || errors.Is(err, txmanager.ErrUnknownNonce) {
		t.Fatal("incomplete evidence misclassified", err)
	}
	backend.fail = common.Hash{}
	if _, err = m.Reconcile(ctx, v); !errors.Is(err, txmanager.ErrUnknownNonce) {
		t.Fatal("unknown occupation skipped", err)
	}
	backend.fail = r.Versions[1].Hash
	backend.receipts[hash] = &types.Receipt{Status: 0, TxHash: hash, BlockHash: header.Hash(), BlockNumber: header.Number, Logs: []*types.Log{}, GasUsed: 21000, EffectiveGasPrice: big.NewInt(2), BlobGasUsed: 131072, BlobGasPrice: big.NewInt(1)}
	if n, e := m.Reconcile(ctx, v); e != nil || n != 2 {
		t.Fatal(n, e)
	}
	if f, e := m.Frozen(); e != nil || f != nil {
		t.Fatal("verified local winner left occupancy frozen", f, e)
	}
	r, err = m.Record(1)
	if err != nil || r.Included.Hash != hash || r.Included.ActualBlobWei.Int64() != 131072 || r.Included.ExecutionFee.Int64() != 42000 || r.PendingExposure().OperatingTotalWei.Sign() != 0 {
		t.Fatal("wrong failed receipt settlement", err)
	}
	event := contract.Events["DAPublished"]
	otherKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	external, err := types.SignNewTx(otherKey, types.LatestSignerForChainID(chain), &types.BlobTx{ChainID: uint256.MustFromBig(chain), Nonce: 4, Gas: 60000, GasFeeCap: uint256.NewInt(3), GasTipCap: uint256.NewInt(1), To: to, Value: new(uint256.Int), BlobFeeCap: uint256.NewInt(3), BlobHashes: append(sidecar.BlobHashes(), common.Hash{1, 42})})
	if err != nil {
		t.Fatal(err)
	}
	backend.external = external
	data, err := event.Inputs.NonIndexed().Pack(uint32(0), uint32(2))
	if err != nil {
		t.Fatal(err)
	}
	entry := types.Log{Address: to, Topics: []common.Hash{event.ID, id}, Data: data, TxHash: external.Hash(), BlockHash: header.Hash()}
	otherData, err := event.Inputs.NonIndexed().Pack(uint32(2), uint32(1))
	if err != nil {
		t.Fatal(err)
	}
	// The execution node has preserved the receipt and log for another part
	// of this Batch, but its transaction hash lookup is unavailable.
	unrelated := types.Log{Address: to, Topics: entry.Topics, Data: otherData, TxHash: common.Hash{2}, BlockHash: header.Hash()}
	backend.logs = []types.Log{unrelated, entry}
	backend.receipts[unrelated.TxHash] = &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: unrelated.TxHash, BlockHash: header.Hash(), BlockNumber: header.Number, Logs: []*types.Log{&unrelated}}
	backend.receipts[external.Hash()] = &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: external.Hash(), BlockHash: header.Hash(), BlockNumber: header.Number, Logs: []*types.Log{&entry}}
	o := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget, BlobHashes: hashes}
	a := account{client: client, view: view}
	if err = a.observe(ctx, &o); err != nil || o.Included == nil || o.Included.TxHash != external.Hash() {
		t.Fatal("missing competing carrier", err)
	}
	if err = o.save(m); err != nil {
		t.Fatal(err)
	}
	t.Run("retire covered signatures", func(t *testing.T) {
		nonce = 2
		a.manager = m
		a.Domain = domain
		m.BeforeBroadcast = func(context.Context, txmanager.View, txmanager.Intent, *types.Transaction) error {
			return txmanager.ErrArchive
		}
		h, err := m.Submit(ctx, v, intent, build(2), false)
		if !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal(err)
		}
		o.Nonce = &nonce
		o.Authorization = intent.Authorization
		o.SignedVersions = []common.Hash{h}
		if err = o.save(m); err != nil {
			t.Fatal(err)
		}
		monitor, err := telemetry.StartWorker("", filepath.Join(dir, "retirement.json"), "publisher")
		if err != nil {
			t.Fatal(err)
		}
		defer monitor.Close()
		checkResult := func(pending bool) {
			t.Helper()
			var out bytes.Buffer
			if err := a.poll(ctx, &out, &Task{BatchID: id}, monitor); err != nil {
				t.Fatal(err)
			}
			var got struct {
				BatchID, CarrierTxHash common.Hash
				Index                  *uint32
				AccountPending         *bool
			}
			if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.BatchID != id || got.CarrierTxHash != external.Hash() || got.Index == nil || *got.Index != 0 || got.AccountPending == nil || *got.AccountPending != pending || backend.broadcasts != 2 {
				t.Fatal("incorrect coverage or account state", out.String(), err)
			}
		}
		// The CL head can be available by hash before the EL indexes its height.
		// Reconfirm coverage without rebroadcasting the signed local version.
		pending := true
		a.readView = func(context.Context) (settlementView, error) {
			if pending {
				pending = false
				return settlementView{}, fmt.Errorf("%w: settlement execution height unavailable", l1source.ErrReferencePending)
			}
			return view, nil
		}
		checkResult(true)
		record, err := m.Record(nonce)
		if err != nil {
			t.Fatal(err)
		}
		op := txmanager.Operation{Action: txmanager.ActionReconcile, Nonce: nonce, RetireUnexposed: true, ExpectedHash: h}
		logs := backend.logs
		backend.logs = nil
		if err = a.retire(ctx, io.Discard, op, record); err == nil {
			t.Fatal("retired without coverage")
		}
		backend.logs = logs
		backend.receipts[h] = &types.Receipt{TxHash: h, BlockNumber: header.Number, BlockHash: header.Hash(), Logs: []*types.Log{}}
		if err = a.retire(ctx, io.Discard, op, record); !errors.Is(err, txmanager.ErrBusy) {
			t.Fatal("ignored local receipt", err)
		}
		delete(backend.receipts, h)
		if err = a.retire(ctx, io.Discard, op, record); err != nil {
			t.Fatal(err)
		}
		if _, err = m.Record(nonce); err != nil {
			t.Fatal("preview released liability", err)
		}
		op.Apply = true
		op.ID = "covered"
		run := func(out io.Writer) error { return a.retire(ctx, out, op, record) }
		if err = m.Apply(op, common.Hash{}, io.Discard, run); err != nil {
			t.Fatal(err)
		}
		if err = o.load(m); err != nil || o.Nonce != nil || len(o.SignedVersions) > 0 || o.Included == nil {
			t.Fatal("inconsistent retirement", err)
		}
		checkResult(false)
		if snap, err := m.Snapshot(0, nil); err != nil || snap.Pending != 0 || snap.NextNonce != nonce {
			t.Fatal("lost cursor", err)
		}
		if _, err = m.Submit(ctx, v, intent, build(2), false); err == nil || errors.Is(err, txmanager.ErrArchive) {
			t.Fatal("retired signing request reused", err)
		}
		if nextHash, err := m.Submit(ctx, v, intent, build(4), false); !errors.Is(err, txmanager.ErrArchive) || nextHash == h {
			t.Fatal("new occupation blocked", err)
		}
		if _, err = m.Target(op); !errors.Is(err, txmanager.ErrBusy) {
			t.Fatal("stale hash matched", err)
		}
		if err = m.Apply(op, common.Hash{}, io.Discard, func(io.Writer) error { t.Fatal("operation repeated"); return nil }); err != nil {
			t.Fatal(err)
		}
	})
	backend.logs = nil
	restored := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget}
	if err = restored.load(m); err != nil {
		t.Fatal(err)
	}
	if err = a.observe(ctx, &restored); err != nil || restored.Included != nil || len(restored.PastInclusions) != 1 || restored.PastInclusions[0].TxHash != external.Hash() || backend.broadcasts != 2 {
		t.Fatal("orphaned peer retained", err)
	}
	snap, err := m.Snapshot(1, big.NewInt(1000000))
	if err != nil || snap.Counters.CanonicalFeeWei.Int64() != 173072 || snap.Counters.Inclusion != 1 {
		t.Fatal("external charge attributed to worker", err)
	}
	newAccount := func(t *testing.T) (*account, Permission) {
		t.Helper()
		backend.logs = nil
		dir := t.TempDir()
		nonce = uint64(backend.nonce)
		if err := txmanager.Initialize(ctx, dir, domain, client, v); err != nil {
			t.Fatal(err)
		}
		budget := big.NewInt(1000000000)
		task := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget, Nonce: &nonce, Authorization: intent.Authorization, BlobHashes: hashes, BatchHashes: hashes}
		a := account{JournalRoot: dir, Domain: domain, DailyBudgetWei: budget, MinBalanceWei: new(big.Int), client: client, view: view, task: &task, manual: true, permit: filepath.Join(dir, "permit")}
		permit := Permission{Target: task.Target, FirstIndex: &task.Index, LastIndex: &task.Index, Authorization: intent.Authorization, Expires: time.Now().Add(time.Hour), GasLimit: 60000, FeeCapWei: budget, TipCapWei: budget, BlobFeeCapWei: budget, CumulativeBudgetWei: budget, MaxNetworkFeeWei: budget}
		m, err := txmanager.Open(dir, domain, client, signer, a.authorize)
		if err != nil {
			t.Fatal(err)
		}
		a.manager = m
		t.Cleanup(func() { _ = a.manager.Close() })
		return &a, permit
	}
	approve := func(t *testing.T, a *account, permit Permission) {
		t.Helper()
		data, err := json.Marshal(permit)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(a.permit, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("manual duplicate spend", func(t *testing.T) {
		a, permit := newAccount(t)
		m, task := a.manager, a.task
		approve(t, a, permit)
		before := backend.broadcasts
		original, err := m.Submit(ctx, v, intent, build(2), false)
		if err == nil || backend.broadcasts != before+1 {
			t.Fatal("missing first attempt", err)
		}
		backend.logs = []types.Log{entry}
		if _, err = m.Submit(ctx, v, intent, build(5), true); err == nil || backend.broadcasts != before+1 {
			t.Fatal("unapproved duplicate spend", err)
		}
		permit.AllowDuplicateSpend = true
		approve(t, a, permit)
		replacement, err := m.Submit(ctx, v, intent, build(5), true)
		if err == nil || replacement == original || backend.broadcasts != before+2 {
			t.Fatal("replacement failed after signing", err)
		}
		op := txmanager.Operation{Action: txmanager.ActionReconcile, RetireUnexposed: true, Nonce: nonce, ExpectedHash: replacement}
		if err = m.RetireUnexposed(ctx, client, v, op, external.Hash(), task.key(), nil); !errors.Is(err, txmanager.ErrBusy) {
			t.Fatal("exposed version retired", err)
		}
	})

	t.Run("interrupted manual replacement", func(t *testing.T) {
		a, permit := newAccount(t)
		approve(t, a, permit)
		m := a.manager
		if err := a.task.save(m); err != nil {
			t.Fatal(err)
		}
		original, err := m.Submit(ctx, v, intent, build(2), false)
		if err == nil || original == (common.Hash{}) {
			t.Fatal("expected lost broadcast response", err)
		}
		op := txmanager.Operation{Action: txmanager.Replace, Nonce: nonce, Apply: true, ExpectedHash: original, ID: "replace"}
		apply := func() error {
			return m.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) })
		}
		file := a.permit
		a.permit = ""
		if err = a.applyTransaction(ctx, io.Discard, op); err == nil {
			t.Fatal("manual replace completed as observation only")
		}
		a.permit = file
		if err = os.Rename(password, password+".offline"); err != nil {
			t.Fatal(err)
		}
		err = apply()
		if e := os.Rename(password+".offline", password); e != nil {
			t.Fatal(e)
		}
		record, e := m.Record(nonce)
		if err == nil || e != nil || len(record.Versions) != 2 || record.Versions[1].Hash != (common.Hash{}) {
			t.Fatal("missing interrupted signature", err, e)
		}
		frozen := record.Versions[1]
		if record.Decide(time.Now().Add(time.Hour), m.Policy, true, true, false) != txmanager.Wait {
			t.Fatal("manual replacement resumed without operator approval")
		}
		if err = m.Close(); err != nil {
			t.Fatal(err)
		}
		m, err = txmanager.Open(a.JournalRoot, domain, client, signer, a.authorize)
		if err != nil {
			t.Fatal(err)
		}
		a.manager = m
		if err = apply(); err == nil {
			t.Fatal("reused failed operation ID")
		}
		op.ID = "resume"
		op.Action = txmanager.Replay
		if _, err = m.Target(op); !errors.Is(err, txmanager.ErrBusy) {
			t.Fatal("replay allowed to sign a replacement", err)
		}
		op.Action = txmanager.Replace
		before := backend.broadcasts
		err = apply()
		record, e = m.Record(nonce)
		if e != nil || len(record.Versions) != 2 || backend.broadcasts != before+1 {
			t.Fatal("did not resume the frozen request", err, e)
		}
		resumed := record.Versions[1]
		if resumed.Digest != frozen.Digest || resumed.SigningAttempts != 2 || resumed.Hash == (common.Hash{}) {
			t.Fatal("changed request or missing signature after resume")
		}
		if _, err = m.Target(op); !errors.Is(err, txmanager.ErrBusy) {
			t.Fatal("stale hash matched a completed replacement", err)
		}
	})
	t.Run("external nonce consumed without coverage", func(t *testing.T) {
		a, permit := newAccount(t)
		a.manual = false
		prior := uint64(1)
		a.task.Nonce = &prior
		record := txmanager.Record{Intent: intent, Included: &txmanager.Inclusion{External: true, Status: types.ReceiptStatusSuccessful}}
		before := backend.broadcasts
		approve(t, a, permit)
		if err := a.sendPosition(ctx, nonce, record, txmanager.Operation{}); err == nil || backend.broadcasts != before {
			t.Fatal("spent with previous permission", err)
		}
		prepared := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/batches/"+id.Hex()+"/blobs/0" {
				_, _ = w.Write(blob[:])
				return
			}
			_ = json.NewEncoder(w).Encode(da.Prepared{ID: id, Manifest: manifest, BlobVersionedHashes: hashes})
		}))
		defer prepared.Close()
		a.Prepared = prepared.URL
		permit.Authorization = common.Hash{2}
		approve(t, a, permit)
		err := a.sendPosition(ctx, nonce, record, txmanager.Operation{})
		fresh, e := a.manager.Record(nonce)
		if e != nil || fresh.Intent.Authorization != permit.Authorization || backend.broadcasts != before+1 || *a.task.Nonce != nonce {
			t.Fatal("renewal failed", err, e)
		}
	})
}

func TestCoveredPositionDoesNotReadPreparedBlob(t *testing.T) {
	t.Chdir("../..")
	hashes := []common.Hash{{1, 2}}
	manifest := da.BatchManifest{EncodedLength: 1, BlobHashesRoot: da.BlobHashRoot(hashes)}
	batchID, err := manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	to := common.Address{1}
	carrier := types.NewTx(&types.BlobTx{ChainID: uint256.NewInt(1), To: to, BlobHashes: hashes})
	contract, err := registryABI()
	if err != nil {
		t.Fatal(err)
	}
	event := contract.Events["DAPublished"]
	data, err := event.Inputs.NonIndexed().Pack(uint32(0), uint32(1))
	if err != nil {
		t.Fatal(err)
	}
	backend := &versionReceiptRPC{external: carrier}
	head := backend.GetBlockByNumber("latest", false)
	log := types.Log{Address: to, Topics: []common.Hash{event.ID, batchID}, TxHash: carrier.Hash(), BlockHash: head.Hash(), Data: data}
	backend.logs = []types.Log{log}
	backend.receipts = map[common.Hash]*types.Receipt{
		carrier.Hash(): {Status: types.ReceiptStatusSuccessful, TxHash: carrier.Hash(), BlockHash: head.Hash(), BlockNumber: head.Number, Logs: []*types.Log{&log}},
	}
	rpcServer := rpc.NewServer()
	defer rpcServer.Stop()
	if err := rpcServer.RegisterName("eth", backend); err != nil {
		t.Fatal(err)
	}
	client := ethclient.NewClient(rpc.DialInProc(rpcServer))
	defer client.Close()
	prepared := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/batches/"+batchID.Hex() {
			t.Errorf("unexpected prepared Blob read: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(da.Prepared{ID: batchID, Manifest: manifest, BlobVersionedHashes: hashes})
	}))
	defer prepared.Close()
	observation := publicationObservation{BatchID: batchID, Target: da.SettlementTarget{Address: to}}
	a := account{client: client, view: settlementView{Head: head}, Prepared: prepared.URL}
	err = a.observe(t.Context(), &observation)
	if err != nil || observation.Included == nil || observation.Included.TxHash != carrier.Hash() {
		t.Fatalf("expected existing carrier without signing: %v, %+v", err, observation.Included)
	}
}

// The isolated Anvil fixture pins its deployment directly and replaces the EL
// branch twice. The public publish command authenticates a CL/EL route.
func TestPublishDevelopmentEL(t *testing.T) {
	path := os.Getenv("METIS_DA_ANVIL_ROUTE")
	if path == "" {
		t.Skip("no isolated EL deployment")
	}
	route, err := jsonfile.Read[struct {
		Network, GenesisHash, Instance, SettlementProfile common.Hash
		Address                                           common.Address
		Execution                                         string
	}](path)
	if err != nil {
		t.Fatal(err)
	}
	view := settlementView{Network: route.Network}
	view.Address, view.ChainID, view.GenesisHash = route.Address, "754157", route.GenesisHash
	view.Instance, view.Profile = route.Instance, route.SettlementProfile
	cfg, err := jsonfile.Strict[Configuration](os.Getenv("METIS_DA_ANVIL_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Prepared = os.Getenv("METIS_DA_ANVIL_PREPARED")
	cfg.ArchiveConfig = os.Getenv("METIS_DA_ARCHIVE_CONFIG")
	a := account{Configuration: cfg, view: view, permit: os.Getenv("METIS_DA_ANVIL_PERMISSION")}
	if _, err = os.Stat(cfg.Domain.Directory(cfg.JournalRoot)); errors.Is(err, os.ErrNotExist) {
		if err = a.open(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		a.close()
	}
	var id common.Hash
	if err := id.UnmarshalText([]byte(os.Getenv("METIS_DA_ANVIL_BATCH"))); err != nil {
		t.Fatal(err)
	}
	if err = a.run(t.Context(), os.Stdout, &Task{BatchID: id}); err != nil {
		t.Fatal(err)
	}
}
