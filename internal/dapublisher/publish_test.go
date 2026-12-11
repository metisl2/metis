package dapublisher

import (
	"io"

	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/storage"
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

func TestReplacementCap(t *testing.T) {
	for _, tc := range []struct{ market, want int64 }{{3, 10}, {15, 15}} {
		if got := replacementCap(big.NewInt(tc.market), big.NewInt(5)); got.Int64() != tc.want {
			t.Fatalf("market %d: got %s, want %d", tc.market, got, tc.want)
		}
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
func (p publisherRPC) EstimateGas(map[string]json.RawMessage) (hexutil.Uint64, error) {
	if p.revoked {
		return 0, errors.New("publisher authorization revoked")
	}
	return 50000, nil
}

func TestRepublishFromJournal(t *testing.T) {
	t.Chdir("../..")
	for _, tc := range []struct {
		name     string
		upstream publisherRPC
		state    publicationState
	}{
		{"competing transaction", publisherRPC{nonce: 2}, nonceConsumed},
		{"reverted publication", publisherRPC{nonce: 2, reverted: true}, nonceConsumed},
		{"rebroadcast", publisherRPC{nonce: 1}, retrySigned},
		{"authorization revoked", publisherRPC{nonce: 1, revoked: true}, retrySigned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			server := rpc.NewServer()
			defer server.Stop()
			if err := server.RegisterName("eth", tc.upstream); err != nil {
				t.Fatal(err)
			}
			client := ethclient.NewClient(rpc.DialInProc(server))
			defer client.Close()
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			chain := big.NewInt(777)
			to := common.Address{1}
			sidecar := types.NewBlobTxSidecar(types.BlobSidecarVersion0, []kzg4844.Blob{{1: 42}}, []kzg4844.Commitment{{1}}, []kzg4844.Proof{{2}})
			signed, err := types.SignNewTx(key, types.LatestSignerForChainID(chain), &types.BlobTx{
				ChainID: uint256.MustFromBig(chain), Nonce: 1, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(2), Gas: 60000, To: to, Value: new(uint256.Int), Data: []byte{3, 2, 1}, BlobFeeCap: uint256.NewInt(2), BlobHashes: sidecar.BlobHashes(), Sidecar: sidecar,
			})
			if err != nil {
				t.Fatal(err)
			}
			store, err := storage.OpenSignerJournal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()
			task := []byte("publication")
			var observation publicationObservation
			if err := saveTransaction(store, task, signed, &observation); err != nil {
				t.Fatal(err)
			}
			sender := crypto.PubkeyToAddress(key.PublicKey)
			prior, state, err := pending(ctx, store, task, client, sender, to, common.Hash{}, 0, &observation)
			if err != nil || state != tc.state {
				t.Fatalf("journal reconciliation: state %d, error %v", state, err)
			}
			next, err := prepareTransaction(ctx, client, key, chain, to, "", common.Hash{}, 0, prior, state, &observation)
			if tc.upstream.revoked {
				if err == nil || !strings.Contains(err.Error(), "publisher authorization revoked") {
					t.Fatalf("expected revocation on retry, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if state == retrySigned && next.Hash() != signed.Hash() {
				t.Fatal("rebroadcast changed signed transaction")
			}
			if next.Nonce() != uint64(tc.upstream.nonce) || !bytes.Equal(next.Data(), signed.Data()) || !reflect.DeepEqual(next.BlobTxSidecar(), sidecar) {
				t.Fatal("republish changed frozen data or reused a consumed nonce")
			}
		})
	}
}

func TestPublicationStatusRetainsReorgObservations(t *testing.T) {
	id, genesis := common.Hash{1}, common.Hash{2}
	to, sender := common.Address{1}, common.Address{2}
	dir := t.TempDir()
	db, err := storage.OpenSignerJournal(filepath.Join(dir, genesis.Hex(), to.Hex(), sender.Hex()))
	if err != nil {
		t.Fatal(err)
	}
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
	if err = o.save(db); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Status(&out, dir, genesis, to, id); err != nil {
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
	publisherRPC
	receipts   map[common.Hash]*types.Receipt
	broadcasts int
	external   *types.Transaction
	logs       []types.Log
	profile    common.Hash
}

func (p *versionReceiptRPC) SendRawTransaction(hexutil.Bytes) (common.Hash, error) {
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

func (*versionReceiptRPC) ChainId() hexutil.Uint64 { return 777 }
func TestWinningPublicationVersionAfterRestart(t *testing.T) {
	t.Chdir("../..")
	id := common.Hash{7}
	dir := t.TempDir()
	backend := &versionReceiptRPC{receipts: make(map[common.Hash]*types.Receipt)}
	backend.nonce = 2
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
	sidecar := types.NewBlobTxSidecar(types.BlobSidecarVersion0, []kzg4844.Blob{{}}, []kzg4844.Commitment{{}}, []kzg4844.Proof{{}})
	var versions []*types.Transaction
	keyFile := filepath.Join(t.TempDir(), "publisher.key")
	if err = crypto.SaveECDSA(keyFile, key); err != nil {
		t.Fatal(err)
	}
	endpoint := httptest.NewServer(server)
	defer endpoint.Close()
	header := backend.GetBlockByNumber("latest", false)
	view := settlementView{Network: common.Hash{17}}
	view.Address, view.ChainID, view.GenesisHash = to, chain.String(), header.Hash()
	view.Instance, view.Profile = common.Hash{17}, common.Hash{17}
	task := []byte(view.Key() + "/" + id.Hex() + "/0")
	journal := filepath.Join(dir, header.Hash().Hex(), to.Hex(), sender.Hex())
	store, err := storage.OpenSignerJournal(journal)
	if err != nil {
		t.Fatal(err)
	}
	observation := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget}
	for _, price := range []uint64{2, 5} {
		tx, err := types.SignNewTx(key, types.LatestSignerForChainID(chain), &types.BlobTx{ChainID: uint256.MustFromBig(chain), Nonce: 1, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(price), Gas: 60000, To: to, Value: new(uint256.Int), BlobFeeCap: uint256.NewInt(price), BlobHashes: sidecar.BlobHashes(), Sidecar: sidecar})
		if err != nil {
			t.Fatal(err)
		}
		if err = saveTransaction(store, task, tx, &observation); err != nil {
			t.Fatal(err)
		}
		versions = append(versions, tx)
	}
	if err = submit(t.Context(), io.Discard, client, versions[1], id, 0, store, &observation); err == nil || !strings.Contains(err.Error(), "broadcast response lost") {
		t.Fatal("unknown broadcast response", err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = storage.OpenSignerJournal(journal)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	restored := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget}
	if err = restored.load(store); err != nil {
		t.Fatal(err)
	}
	contract, err := registryABI()
	if err != nil {
		t.Fatal(err)
	}
	event := contract.Events["DAPublished"]
	hashes := sidecar.BlobHashes()
	data, err := event.Inputs.NonIndexed().Pack(uint32(0), uint32(1))
	if err != nil {
		t.Fatal(err)
	}

	for _, winner := range versions {
		clear(backend.receipts)
		receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: winner.Hash(), BlockHash: header.Hash(), BlockNumber: header.Number, Logs: []*types.Log{{Address: to, Topics: []common.Hash{event.ID, id}, Data: data}}}
		backend.receipts[winner.Hash()] = receipt
		got, state, err := pending(t.Context(), store, task, client, sender, to, id, 0, &restored)
		if err != nil || state != included || got.Hash() != winner.Hash() {
			t.Fatal("unrecognized canonical winner", state, err)
		}
		// A recovered winning version must finish at the public entry point. This RPC
		// counts broadcasts and the Prepared source is offline.
		if err = store.Close(); err != nil {
			t.Fatal(err)
		}
		if err = publish(t.Context(), io.Discard, id, "", endpoint.URL, keyFile, dir, 0, nil, view); err != nil || backend.broadcasts != 1 {
			t.Fatal(err)
		}
		store, err = storage.OpenSignerJournal(journal)
		if err != nil {
			t.Fatal(err)
		}
		receipt.BlockHash = common.Hash{9}
		_, state, err = pending(t.Context(), store, task, client, sender, to, id, 0, &restored)
		if err != nil || state != nonceConsumed || restored.Included != nil {
			t.Fatal("orphaned inclusion retained", state, err)
		}
	}
	wrongTarget := view
	wrongTarget.Profile[0] ^= 1
	if err := publish(t.Context(), io.Discard, id, "", endpoint.URL, keyFile, dir, 0, nil, wrongTarget); err == nil ||
		!strings.Contains(err.Error(), "differs from approved settlement target") || backend.broadcasts != 1 {
		t.Fatal("misrouted journal recovery", err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	backend.profile = wrongTarget.Profile
	if err := publish(t.Context(), io.Discard, id, "", endpoint.URL, keyFile, dir, 0, nil, wrongTarget); err == nil ||
		!strings.Contains(err.Error(), "requires a Prepared URL") || backend.broadcasts != 1 {
		t.Fatal("new target resumed the old signed task", err)
	}
	backend.profile = common.Hash{}
	store, err = storage.OpenSignerJournal(journal)
	if err != nil {
		t.Fatal(err)
	}
	clear(backend.receipts)
	otherKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	external, err := types.SignNewTx(otherKey, types.LatestSignerForChainID(chain), &types.BlobTx{ChainID: uint256.MustFromBig(chain), Nonce: 4, Gas: 60000, GasFeeCap: uint256.NewInt(3), GasTipCap: uint256.NewInt(1), To: to, Value: new(uint256.Int), BlobFeeCap: uint256.NewInt(3), BlobHashes: append(sidecar.BlobHashes(), common.Hash{1, 42})})
	if err != nil {
		t.Fatal(err)
	}
	backend.external = external
	data, err = event.Inputs.NonIndexed().Pack(uint32(0), uint32(2))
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
	actual, state, err := pending(t.Context(), store, task, client, sender, to, id, 0, &restored)
	if err != nil || state != included || actual.Hash() != external.Hash() {
		t.Fatal("missed registration from competing publisher", state, err)
	}
	// A sender that only observed the peer's inclusion owns no signed task.
	observerDir := t.TempDir()
	observerPath := filepath.Join(observerDir, header.Hash().Hex(), to.Hex(), sender.Hex())
	observed, err := storage.OpenSignerJournal(observerPath)
	if err != nil {
		t.Fatal(err)
	}
	peer := publicationObservation{BatchID: id, Publisher: sender, BlobHashes: hashes, Network: view.Network, Target: view.SettlementTarget}
	peer.reconcile(backend.receipts[external.Hash()])
	if err = peer.save(observed); err != nil {
		t.Fatal(err)
	}
	if err = observed.Close(); err != nil {
		t.Fatal(err)
	}
	backend.logs = nil
	clear(backend.receipts)
	if err = publish(t.Context(), io.Discard, id, "", endpoint.URL, keyFile, observerDir, 0, nil, view); err == nil || !strings.Contains(err.Error(), "requires a Prepared URL") {
		t.Fatal("did not reopen the orphaned external publication", err)
	}
	var status bytes.Buffer
	if err = writeObservations(observerPath, id, json.NewEncoder(&status)); err != nil {
		t.Fatal(err)
	}
	var orphan publicationObservation
	if err = json.Unmarshal(status.Bytes(), &orphan); err != nil || orphan.Included != nil || len(orphan.PastInclusions) != 1 || orphan.PastInclusions[0].TxHash != external.Hash() || orphan.PastInclusions[0].NoLongerObservedAt == nil || backend.broadcasts != 1 {
		t.Fatal("offline status retained orphan or retried broadcast", status.String(), err)
	}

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
	observation := publicationObservation{BatchID: batchID}
	got, err := prepareTransaction(t.Context(), client, nil, nil, to, prepared.URL, batchID, 0, nil, newPublication, &observation)
	if err != nil || got == nil || got.Hash() != carrier.Hash() || observation.Included == nil {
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
	archives, err := dastore.Open(t.Context(), os.Getenv("METIS_DA_ARCHIVE_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	var id common.Hash
	if err := id.UnmarshalText([]byte(os.Getenv("METIS_DA_ANVIL_BATCH"))); err != nil {
		t.Fatal(err)
	}
	if err := publish(t.Context(), os.Stdout, id, os.Getenv("METIS_DA_ANVIL_PREPARED"),
		route.Execution, os.Getenv("METIS_DA_ANVIL_KEY"), os.Getenv("METIS_DA_ANVIL_JOURNAL"), 0, archives, view); err != nil {
		t.Fatal(err)
	}
}
