package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"net/http/httptest"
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
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/storage"
)

func TestPublicationVector(t *testing.T) {
	t.Chdir("../..")
	v, err := jsonfile.Read[struct {
		Instance, Batch, ID common.Hash
		Offset              uint32
		Hashes              []common.Hash
	}]("spec/testvectors/da/publication.json")
	if err != nil {
		t.Fatal(err)
	}
	source, err := jsonfile.Read[struct{ Manifest da.BatchManifest }]("spec/testvectors/da/maximum-record-openings.json")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := source.Manifest.ID()
	if err != nil || batch != v.Batch || !reflect.DeepEqual(source.Manifest.BlobVersionedHashes[1:3], v.Hashes) || v.Offset != 1 {
		t.Fatalf("publication positions differ from the signed batch: %v", err)
	}
	registry, err := registryABI()
	if err != nil {
		t.Fatal(err)
	}
	id, err := publicationID(registry.Events["DAPublished"], v.Instance, v.Batch, v.Offset, v.Hashes)
	if err != nil || id != v.ID {
		t.Fatal("publication ABI", id, err)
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
	cmd := publicationStatusCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{id.Hex(), "--network", genesis.Hex(), "--contract", to.Hex(), "--journal", dir})
	if err := cmd.Execute(); err != nil {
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
}

func (p *versionReceiptRPC) SendRawTransaction(hexutil.Bytes) (common.Hash, error) {
	p.broadcasts++
	return common.Hash{}, errors.New("broadcast response lost")
}
func (p *versionReceiptRPC) GetTransactionByHash(hash common.Hash) (json.RawMessage, error) {
	if p.external != nil && p.external.Hash() == hash {
		return json.Marshal(p.external)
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
	return common.Hash{17}.Bytes()
}

func (*versionReceiptRPC) ChainId() hexutil.Uint64 { return 777 }
func TestWinningPublicationVersionAfterRestart(t *testing.T) {
	t.Chdir("../..")
	id := common.Hash{7}
	task := []byte(id.Hex() + "/0")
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
	journal := filepath.Join(dir, header.Hash().Hex(), to.Hex(), sender.Hex())
	store, err := storage.OpenSignerJournal(journal)
	if err != nil {
		t.Fatal(err)
	}
	observation := publicationObservation{BatchID: id, Publisher: sender}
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
	if err = submit(t.Context(), client, versions[1], id, 0, store, &observation); err == nil || !strings.Contains(err.Error(), "broadcast response lost") {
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
	restored := publicationObservation{BatchID: id, Publisher: sender}
	if err = restored.load(store); err != nil {
		t.Fatal(err)
	}
	contract, err := registryABI()
	if err != nil {
		t.Fatal(err)
	}
	event := contract.Events["DAPublished"]
	hashes := sidecar.BlobHashes()
	pub, err := publicationID(event, common.Hash{17}, id, 0, hashes)
	if err != nil {
		t.Fatal(err)
	}
	data, err := event.Inputs.NonIndexed().Pack(uint32(0), hashes)
	if err != nil {
		t.Fatal(err)
	}

	for _, winner := range versions {
		clear(backend.receipts)
		receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: winner.Hash(), BlockHash: header.Hash(), BlockNumber: header.Number, Logs: []*types.Log{{Address: to, Topics: []common.Hash{event.ID, id, pub}, Data: data}}}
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
		if err = publish(t.Context(), id.Hex(), "", endpoint.URL, to.Hex(), keyFile, dir, 0, nil); err != nil || backend.broadcasts != 1 {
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
	clear(backend.receipts)
	otherKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	external, err := types.SignNewTx(otherKey, types.LatestSignerForChainID(chain), &types.BlobTx{ChainID: uint256.MustFromBig(chain), Nonce: 4, Gas: 60000, GasFeeCap: uint256.NewInt(3), GasTipCap: uint256.NewInt(1), To: to, Value: new(uint256.Int), BlobFeeCap: uint256.NewInt(3), BlobHashes: sidecar.BlobHashes()})
	if err != nil {
		t.Fatal(err)
	}
	backend.external = external
	entry := types.Log{Address: to, Topics: []common.Hash{event.ID, id, pub}, Data: data, TxHash: external.Hash(), BlockHash: header.Hash()}
	backend.logs = []types.Log{entry}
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
	peer := publicationObservation{BatchID: id, Publisher: sender, BlobHashes: hashes}
	peer.reconcile(backend.receipts[external.Hash()])
	if err = peer.save(observed); err != nil {
		t.Fatal(err)
	}
	if err = observed.Close(); err != nil {
		t.Fatal(err)
	}
	backend.logs = nil
	clear(backend.receipts)
	if err = publish(t.Context(), id.Hex(), "", endpoint.URL, to.Hex(), keyFile, observerDir, 0, nil); err == nil || !strings.Contains(err.Error(), "requires a Prepared URL") {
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
