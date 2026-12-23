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
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testrustack"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/txmanager"
)

func TestPublicationCalldata(t *testing.T) {
	t.Chdir("../..")
	v, err := jsonfile.Read[struct {
		Publications []struct {
			Total, Count       int
			Offset             uint32
			ABI, Full, Compact hexutil.Bytes
			TotalAndGroupIndex uint64
			GroupIndex         uint32
			BatchID            common.Hash
		}
	}]("spec/testvectors/da/manifest-abi.json")
	want := [][2]uint32{{1, 0}, {14, 2}, {193, 0}, {256, 42}}
	if err != nil || len(v.Publications) != len(want) {
		t.Fatal("missing call vectors", err)
	}
	tree, err := jsonfile.Read[struct{ Hashes []common.Hash }]("spec/testvectors/da/merkle-group.json")
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range v.Publications {
		if c.Total != int(want[i][0]) || c.GroupIndex != want[i][1] {
			t.Fatal("unexpected publication vector", i, c.Total, c.GroupIndex)
		}
		m, err := da.DecodeManifest(c.ABI)
		if err != nil {
			t.Fatal(err)
		}
		id, err := m.ID()
		word, e := da.PackTotalAndGroupIndex(uint32(c.Total), c.GroupIndex)
		if e != nil || err != nil || id != c.BatchID || word != c.TotalAndGroupIndex {
			t.Fatal("publication identity", err)
		}
		hashes := tree.Hashes[:c.Total]
		if err = m.VerifyBlobHashes(hashes); err != nil {
			t.Fatal(err)
		}
		for compact, want := range map[bool][]byte{false: c.Full, true: c.Compact} {
			data, err := publicationData(m, hashes, c.GroupIndex, compact)
			if err != nil || !bytes.Equal(data, want) {
				t.Fatalf("N=%d compact=%v: calldata differs %v", c.Total, compact, err)
			}
			tx := types.NewTx(&types.BlobTx{Data: data, BlobHashes: hashes[c.Offset : int(c.Offset)+c.Count], Sidecar: &types.BlobTxSidecar{Blobs: make([]kzg4844.Blob, c.Count)}})
			other := m
			other.EncodedLength--
			otherID, err := other.ID()
			if err != nil || otherID == id || other.BlobCount() != m.BlobCount() {
				t.Fatal("same count length mutation", err)
			}
			target := publicationObservation{Manifest: other, BatchID: otherID, GroupIndex: c.GroupIndex, BatchHashes: hashes}
			if _, err = target.frozenPublication(tx); err == nil {
				t.Fatal("accepted different registered target")
			}
		}
	}
}

func TestPublicationVector(t *testing.T) {
	t.Chdir("../..")
	source, err := jsonfile.Read[struct {
		Manifest            da.BatchManifest
		BlobVersionedHashes []common.Hash
	}]("spec/testvectors/da/maximum-record-blobs.json")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := source.Manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	contract, err := registryABI()
	if err != nil {
		t.Fatal(err)
	}
	event := contract.Events["DAPublished"]
	// For N=43 the Blob offset 6 is itself a valid group index. Only
	// the exact event for group 1 confirms the requested group.
	ordered := make([]common.Hash, 43)
	copy(ordered[6:12], source.BlobVersionedHashes[:6])
	targetGroup := publicationObservation{GroupIndex: 1, BatchHashes: ordered, BatchID: batch}
	p := targetGroup.frozenPosition()
	log := types.Log{Topics: []common.Hash{event.ID, batch}, Data: common.BigToHash(big.NewInt(6)).Bytes()}
	if p.matches(event, &log) {
		t.Fatal("interpreted Blob offset as requested group")
	}
	log.Data = common.BigToHash(big.NewInt(1)).Bytes()
	if !p.matches(event, &log) {
		t.Fatal("lost exact group event")
	}
	for g := range uint32(2) {
		target := publicationObservation{Manifest: source.Manifest, BatchID: batch, GroupIndex: g, BatchHashes: source.BlobVersionedHashes}
		offset, count, err := da.GroupBounds(9, int(g))
		if err != nil {
			t.Fatal(err)
		}
		proof, err := da.BlobGroupProof(source.BlobVersionedHashes, int(g))
		if err != nil {
			t.Fatal(err)
		}

		txData, err := contract.Pack("publishDA", source.Manifest.Packed(), g, proof)
		if err != nil {
			t.Fatal(err)
		}
		canonical, err := source.Manifest.ABIEncode()
		if err != nil || len(txData) != 4+len(canonical)+(3+len(proof))*common.HashLength || !bytes.Equal(txData[4:4+len(canonical)], canonical) {
			t.Fatal("publication calldata does not carry the canonical static manifest", err)
		}
		tx := types.NewTx(&types.BlobTx{
			Data: txData, BlobHashes: source.BlobVersionedHashes[offset : int(offset)+count],
			Sidecar: &types.BlobTxSidecar{Blobs: make([]kzg4844.Blob, count)},
		})
		if _, err = target.frozenPublication(tx); err != nil {
			t.Fatal("publisher rejected the signed archive input", err)
		}
		wrongPosition := target
		wrongPosition.GroupIndex ^= 1
		if _, err = wrongPosition.frozenPublication(tx); err == nil {
			t.Fatal("archive accepted publication with the wrong position")
		}
		if count > 1 {
			reversed := slices.Clone(tx.BlobHashes())
			slices.Reverse(reversed)
			changed := types.NewTx(&types.BlobTx{Data: txData, BlobHashes: reversed, Sidecar: tx.BlobTxSidecar()})
			if _, err = target.frozenPublication(changed); err == nil {
				t.Fatal("archive accepted reordered Blob hashes", count)
			}
		}
		proof[0][0] ^= 1
		wrong, err := contract.Pack("publishDA", source.Manifest.Packed(), g, proof)
		if err != nil {
			t.Fatal(err)
		}
		tx = types.NewTx(&types.BlobTx{Data: wrong, BlobHashes: tx.BlobHashes(), Sidecar: tx.BlobTxSidecar()})
		if _, err = target.frozenPublication(tx); err == nil {
			t.Fatal("archive accepted a transaction with a substituted group proof")
		}
	}
}

type publisherRPC struct {
	reverted, revoked bool
	nonce             hexutil.Uint64
	head              *types.Header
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
func (p publisherRPC) GetBlockByNumber(ref string, _ bool) *types.Header {
	if p.head != nil && (ref == "latest" || ref == hexutil.EncodeBig(p.head.Number)) {
		return p.head
	}
	return &types.Header{Number: big.NewInt(10), GasLimit: 30_000_000, Difficulty: new(big.Int), BaseFee: big.NewInt(1)}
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
	o := publicationObservation{BatchID: id, BatchBlobCount: 13, GroupIndex: 2, Publisher: sender, PreparedAt: time.Now().UTC()}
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

// An external occupant shares the failed publisher's block. ResolveExternal
// also needs its full body and the pre-block account nonce.
type externalBlockChain struct {
	*ethclient.Client
	block       *types.Block
	parentNonce uint64
}

func (c externalBlockChain) BlockByNumber(_ context.Context, n *big.Int) (*types.Block, error) {
	if n.Cmp(c.block.Number()) != 0 {
		return nil, errors.New("unexpected consuming height")
	}
	return c.block, nil
}

func (c externalBlockChain) NonceAtHash(ctx context.Context, sender common.Address, block common.Hash) (uint64, error) {
	if block == c.block.ParentHash() {
		return c.parentNonce, nil
	}
	return c.Client.NonceAtHash(ctx, sender, block)
}

type rpcTransport func(*http.Request) (*http.Response, error)

func (f rpcTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type versionReceiptRPC struct {
	balanceErr     error
	priorHead      *types.Header
	reorgAtFinal   *types.Header
	reorgAtPending *types.Header
	stopAfterPage  bool
	logEnds        []uint64
	logLimit       uint64
	logCalls       int
	fail           common.Hash
	raw            []byte
	publisherRPC
	receipts   map[common.Hash]*types.Receipt
	broadcasts int
	balance    hexutil.Uint64
	blobBase   hexutil.Uint64
	accept     bool
	sendErr    error
	external   *types.Transaction
	pending    *types.Transaction
	logs       []types.Log
	instance   common.Hash
}

func (p *versionReceiptRPC) SendRawTransaction(raw hexutil.Bytes) (common.Hash, error) {
	p.raw = raw
	p.broadcasts++
	if p.sendErr != nil {
		return common.Hash{}, p.sendErr
	}
	if p.accept {
		var tx types.Transaction
		if err := tx.UnmarshalBinary(raw); err != nil {
			return common.Hash{}, err
		}
		return tx.Hash(), nil
	}
	return common.Hash{}, errors.New("broadcast response lost")
}

func (p *versionReceiptRPC) GetTransactionByHash(hash common.Hash) (json.RawMessage, error) {
	if p.pending != nil && p.pending.Hash() == hash {
		return json.Marshal(p.pending)
	}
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

func (p *versionReceiptRPC) GetTransactionCount(sender common.Address, ref rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if p.reorgAtPending != nil && ref.BlockNumber != nil && *ref.BlockNumber == rpc.PendingBlockNumber {
		p.head = p.reorgAtPending
	}
	if p.priorHead != nil && ref.BlockHash != nil && *ref.BlockHash == p.priorHead.Hash() {
		return p.nonce, nil
	}
	return p.publisherRPC.GetTransactionCount(sender, ref)
}

func (p *versionReceiptRPC) GetBlockByNumber(ref string, full bool) *types.Header {
	if p.priorHead != nil && ref == hexutil.EncodeBig(p.priorHead.Number) {
		return p.priorHead
	}
	if ref == "finalized" && p.reorgAtFinal != nil {
		p.head = p.reorgAtFinal
		return p.head
	}
	return p.publisherRPC.GetBlockByNumber(ref, full)
}

func (p *versionReceiptRPC) GetLogs(query struct{ FromBlock, ToBlock hexutil.Uint64 }) ([]types.Log, error) {
	if p.logLimit != 0 {
		p.logCalls++
		first, last := uint64(query.FromBlock), uint64(query.ToBlock)
		if first < 8 {
			return nil, errors.New("query before registry deployment")
		}
		if last-first > p.logLimit {
			return nil, fmt.Errorf("exceed maximum block range %d", p.logLimit)
		}
		p.logEnds = append(p.logEnds, last)
		if p.stopAfterPage && len(p.logEnds) > 1 {
			return nil, context.DeadlineExceeded
		}
		if first > 10 || last < 10 {
			return []types.Log{}, nil
		}
	}
	return p.logs, nil
}
func (p *versionReceiptRPC) GetTransactionReceipt(h common.Hash) (json.RawMessage, error) {
	if h == p.fail {
		return nil, errors.New("incomplete lookup")
	}
	return json.Marshal(p.receipts[h])
}

func (p *versionReceiptRPC) GetCode(address common.Address, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if address != (common.Address{3}) || at.BlockHash == nil {
		return nil, errors.New("expected proxy code at the pinned execution block")
	}
	return hexutil.Bytes{7}, nil
}

func (p *versionReceiptRPC) Call(call struct{ Input hexutil.Bytes }, _ json.RawMessage) hexutil.Bytes {
	if len(call.Input) > 4 {
		if len(p.logs) > 0 {
			return common.BigToHash(big.NewInt(1)).Bytes()
		}
		return common.Hash{}.Bytes()
	}
	if p.instance != (common.Hash{}) && bytes.Equal(call.Input, crypto.Keccak256([]byte("settlementInstance()"))[:4]) {
		return p.instance.Bytes()
	}
	return common.Hash{17}.Bytes()
}

func (p *versionReceiptRPC) BlobBaseFee() hexutil.Uint64 { return max(1, p.blobBase) }

func (p *versionReceiptRPC) EstimateGas(call map[string]json.RawMessage, ref rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if p.balance != 0 || p.blobBase != 0 {
		var cap hexutil.Uint64
		if err := json.Unmarshal(call["maxFeePerBlobGas"], &cap); err != nil {
			return 0, err
		}
		if cap < p.blobBase {
			return 0, errors.New("blob fee cap below base fee")
		}
		if p.balance != 0 && cap*params.BlobTxBlobGasPerBlob >= p.balance {
			return 0, errors.New("insufficient funds for gas * price + value")
		}
	}
	if p.priorHead != nil && ref.BlockHash != nil && *ref.BlockHash == p.priorHead.Hash() {
		return 50000, nil // revocation only affects the new head
	}
	return p.publisherRPC.EstimateGas(call, ref)
}

func (p *versionReceiptRPC) GetBalance(common.Address, rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if p.balance != 0 {
		return p.balance, p.balanceErr
	}
	return 1000000000, p.balanceErr
}

func (*versionReceiptRPC) ChainId() hexutil.Uint64 { return 777 }

type lostPublicationSignature struct {
	txmanager.Backend
	hash, digest common.Hash
}

func (l *lostPublicationSignature) SignTransaction(ctx context.Context, req txmanager.SigningRequest) (*types.Transaction, error) {
	tx, err := l.Backend.SignTransaction(ctx, req)
	if err != nil {
		return nil, err
	}
	l.hash, l.digest = tx.Hash(), req.Digest
	return nil, errors.New("signing response lost")
}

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
	// Start on Osaka. The fork-boundary cases schedule Amsterdam explicitly.
	osaka := *params.AllDevChainProtocolChanges
	osaka.AmsterdamTime, osaka.BogotaTime = nil, nil
	view := settlementView{Chain: &osaka, Head: header, Network: common.Hash{17}}
	view.Address, view.ChainID, view.GenesisHash = to, chain.String(), header.Hash()
	view.Instance = common.Hash{17}
	view.ProxyCodeHash = crypto.Keccak256Hash([]byte{7})
	if _, err = view.verifySigningEndpoint(ctx, client); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"proxy code", "instance", "network"} {
		wrong := view
		switch field {
		case "proxy code":
			wrong.ProxyCodeHash[0] ^= 1
		case "instance":
			wrong.Instance[0] ^= 1
		case "network":
			wrong.Network[0] ^= 1
		}
		if _, err = wrong.verifySigningEndpoint(ctx, client); err == nil {
			t.Fatal("accepted misrouted publication", field)
		}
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
	proof, err := da.BlobGroupProof(hashes, 0)
	if err != nil {
		t.Fatal(err)
	}
	call, err := contract.Pack(publishDAMethod, manifest.Packed(), uint32(0), proof)
	if err != nil {
		t.Fatal(err)
	}
	intent := txmanager.Intent{Purpose: publishDAMethod, Authorization: common.Hash{1}, Publication: &txmanager.Publication{Network: view.Network, Target: view.Key(), BatchID: id, VersionedHashes: hashes}}
	var revoked atomic.Bool
	authorize := func(context.Context, txmanager.View, txmanager.Intent, *types.Transaction) (*txmanager.SpendingApproval, error) {
		if revoked.Load() {
			return nil, errors.New("revoked")
		}
		return &txmanager.SpendingApproval{Expires: time.Now().Add(time.Hour), Daily: big.NewInt(1e9), Cumulative: big.NewInt(1e9), Balance: big.NewInt(1e9), MinimumBalance: new(big.Int)}, nil
	}
	open := func() *txmanager.Manager {
		m, e := txmanager.Open(dir, domain, client, signer)
		if e != nil {
			t.Fatal(e)
		}
		return m
	}
	m := open()
	defer func() { _ = m.Close() }()
	nonce := uint64(1)
	priced := func(fee, tip, blobFee uint64) *types.Transaction {
		return types.NewTx(&types.BlobTx{ChainID: uint256.MustFromBig(chain), Nonce: nonce, Data: call, GasTipCap: uint256.NewInt(tip), GasFeeCap: uint256.NewInt(fee), Gas: 400000, To: to, Value: new(uint256.Int), BlobFeeCap: uint256.NewInt(blobFee), BlobHashes: hashes, Sidecar: sidecar})
	}
	build := func(price uint64) *types.Transaction { return priced(price, price, price) }
	first := build(2)
	malformed := *sidecar
	malformed.Proofs = malformed.Proofs[:1]
	if _, e := (txmanager.Submission{Manager: m, Authorize: authorize}).Submit(ctx, v, intent, first.WithBlobTxSidecar(&malformed), false); e == nil || backend.broadcasts != 0 {
		t.Fatal("accepted incomplete cell proofs", e)
	}
	denyBroadcast := func(context.Context, *types.Transaction) (txmanager.View, error) {
		return txmanager.View{}, txmanager.ErrArchive
	}
	denyArchive := func(_ *publicationAction, ctx context.Context, tx *types.Transaction) (txmanager.View, error) {
		return denyBroadcast(ctx, tx)
	}
	t.Run("correct KMS ARN after restart", func(t *testing.T) {
		endpoint := testrustack.Configure(t)
		kms := testrustack.KMS(t, testrustack.Region)
		correct, address := testrustack.CreateEthereumKey(t, kms)
		wrong, _ := testrustack.CreateEthereumKey(t, kms)
		d := domain
		d.Sender = address
		root := t.TempDir()
		if err := txmanager.Initialize(ctx, root, d, client, v); err != nil {
			t.Fatal(err)
		}
		open := func(arn string) *txmanager.Submission {
			key := signing.WorkingKey{Sender: address, KMSKeyARN: arn}
			mgr, err := txmanager.Open(root, d, client, key)
			if err != nil {
				t.Fatal(err)
			}
			journal := &txmanager.Submission{Manager: mgr, Authorize: authorize, BeforeBroadcast: denyBroadcast}
			return journal
		}
		var revokeOnLookup atomic.Bool
		var signs atomic.Int32
		var active atomic.Pointer[txmanager.Submission]
		proxy := httptest.NewServer(testrustack.Observe(t, endpoint, func(req *http.Request) {
			if req.Header.Get("X-Amz-Target") == "TrentService.GetPublicKey" && revokeOnLookup.Swap(false) {
				revoked.Store(true)
			}
			if req.Header.Get("X-Amz-Target") == "TrentService.Sign" {
				signs.Add(1)
				record, err := active.Load().Record(nonce)
				if err != nil || len(record.Versions) != 1 || record.Versions[0].KeyID != correct || record.Versions[0].SigningAttempts != 1 || len(record.Versions[0].Raw) != 0 {
					t.Error("Sign without a durable request for the correct key", err)
				}
			}
		}))
		defer proxy.Close()
		t.Setenv("AWS_ENDPOINT_URL_KMS", proxy.URL)
		bad := open(wrong)
		active.Store(bad)
		_, err := bad.Submit(ctx, v, intent, first, false)
		_, lookup := bad.Record(nonce)
		if e := bad.Close(); e != nil {
			t.Fatal(e)
		}
		if err == nil || !strings.Contains(err.Error(), "does not match configured sender") || signs.Load() != 0 || !errors.Is(lookup, pebble.ErrNotFound) {
			t.Fatal("wrong KMS key reserved the nonce or reached Sign", err, signs.Load(), lookup)
		}
		fixed := open(correct)
		defer func() { _ = fixed.Close() }()
		active.Store(fixed)
		revokeOnLookup.Store(true)
		_, err = fixed.Submit(ctx, v, intent, first, false)
		_, lookup = fixed.Record(nonce)
		revoked.Store(false)
		if err == nil || !strings.Contains(err.Error(), "revoked") || signs.Load() != 0 || !errors.Is(lookup, pebble.ErrNotFound) {
			t.Fatal("revocation during GetPublicKey failed to stop signing", err, signs.Load(), lookup)
		}
		hash, err := fixed.Submit(ctx, v, intent, first, false)
		if !errors.Is(err, txmanager.ErrArchive) || hash == (common.Hash{}) || signs.Load() != 1 {
			t.Fatal("corrected KMS key could not sign at original nonce", err, signs.Load())
		}
	})
	hash, e := (txmanager.Submission{Manager: m, Authorize: authorize, BeforeBroadcast: denyBroadcast}).Submit(ctx, v, intent, first, false)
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
	if _, err := (txmanager.Submission{Manager: m, Authorize: authorize}).Cancel(ctx, v, nonce, r.ID, common.Hash{8}, big.NewInt(5), big.NewInt(5)); err == nil || backend.broadcasts != 0 {
		t.Fatal("self-cancelled a reserved blob publication", err)
	}
	changed := intent
	wrongTarget := view.SettlementTarget
	wrongTarget.Instance[0] ^= 1
	position := *intent.Publication
	position.Target = wrongTarget.Key()
	changed.Publication = &position
	if _, err := (txmanager.Submission{Manager: m, Authorize: authorize}).Submit(ctx, v, changed, old, false); !errors.Is(err, txmanager.ErrBusy) || backend.broadcasts != 0 {
		t.Fatal("reused an outstanding nonce for a different settlement instance", err)
	}
	revoked.Store(true)
	if _, e = (txmanager.Submission{Manager: m, Authorize: authorize}).Submit(ctx, v, intent, old, false); e == nil || backend.broadcasts != 0 {
		t.Fatal("revoked replay")
	}
	revoked.Store(false)
	if got, e := (txmanager.Submission{Manager: m, Authorize: authorize}).Submit(ctx, v, intent, old, false); e == nil || got != hash || !bytes.Equal(backend.raw, r.Versions[0].Raw) {
		t.Fatal("lost reply or changed replay", e)
	}
	if _, e = (txmanager.Submission{Manager: m, Authorize: authorize}).Submit(ctx, v, intent, build(5), true); e == nil || backend.broadcasts != 2 {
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
		a := publicationRound{account: &account{Domain: domain, TaskDirectory: t.TempDir(), client: client, manager: m}, view: view}
		// The worker stopped between saving this position and writing
		// its signing request. Another position acquired the nonce.
		different := manifest
		different.EndHeight++
		differentID, _ := different.ID()
		watched := publicationObservation{ProvisionalNonce: &nonce, BatchID: differentID, Publisher: sender, Target: view.SettlementTarget, Network: view.Network, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: hashes}
		watched.Manifest = different
		active := watched
		active.Manifest = manifest
		active.BatchID = id
		active.Nonce, active.ProvisionalNonce = &nonce, nil
		for _, o := range []*publicationObservation{&watched, &active} {
			if err = o.saveTracked(m, true); err != nil {
				t.Fatal(err)
			}
		}
		var after string
		for range 2 {
			if err = a.round(ctx, nil, &after, monitor); err != nil {
				t.Fatal(err)
			}
		}
		if err = watched.load(m); err != nil || watched.Nonce != nil || watched.LastCheckedAt.IsZero() || a.reported.BatchID != id || backend.broadcasts != 2 {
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
	external, err := types.SignNewTx(otherKey, types.LatestSignerForChainID(chain), &types.BlobTx{ChainID: uint256.MustFromBig(chain), Nonce: 4, Gas: 400000, GasFeeCap: uint256.NewInt(3), GasTipCap: uint256.NewInt(1), To: to, Value: new(uint256.Int), BlobFeeCap: uint256.NewInt(3), BlobHashes: sidecar.BlobHashes()})
	if err != nil {
		t.Fatal(err)
	}
	backend.external = external
	data, err := event.Inputs.NonIndexed().Pack(uint32(0))
	if err != nil {
		t.Fatal(err)
	}
	entry := types.Log{Address: to, Topics: []common.Hash{event.ID, id}, Data: data, TxHash: external.Hash(), BlockHash: header.Hash()}
	otherData, err := event.Inputs.NonIndexed().Pack(uint32(2))
	if err != nil {
		t.Fatal(err)
	}
	// The execution node has preserved the receipt and log for another part
	// of this Batch, but its transaction hash lookup is unavailable.
	unrelated := types.Log{Address: to, Topics: entry.Topics, Data: otherData, TxHash: common.Hash{2}, BlockHash: header.Hash()}
	backend.logs = []types.Log{unrelated, entry}
	backend.receipts[unrelated.TxHash] = &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: unrelated.TxHash, BlockHash: header.Hash(), BlockNumber: header.Number, Logs: []*types.Log{&unrelated}}
	backend.receipts[external.Hash()] = &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: external.Hash(), BlockHash: header.Hash(), BlockNumber: header.Number, Logs: []*types.Log{&entry}}
	o := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: hashes}
	a := publicationRound{account: &account{client: client}, view: view}
	t.Run("journal carrier without log search", func(t *testing.T) {
		saved := backend.receipts[hash]
		newer := r.Versions[1].Hash
		defer func() {
			backend.receipts[hash], backend.logLimit, backend.fail = saved, 0, newer
			delete(backend.receipts, newer)
		}()
		backend.logLimit = 1
		local := entry
		local.Data, err = event.Inputs.NonIndexed().Pack(uint32(0))
		if err != nil {
			t.Fatal(err)
		}
		for _, winner := range []common.Hash{hash, newer} {
			if winner == newer {
				backend.fail = hash
			}
			local.TxHash = winner
			backend.receipts[winner] = &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: winner, BlockHash: header.Hash(), BlockNumber: header.Number, Logs: []*types.Log{&local}}
			observed := o
			observed.adopt(nonce, r)
			if err := a.reader().observe(ctx, &observed); err != nil || observed.Included == nil || observed.Included.TxHash != winner || backend.logCalls != 0 {
				t.Fatal("failed to use signed version", winner, observed.Included, backend.logCalls, err)
			}
		}
	})
	if err = a.reader().observe(ctx, &o); err != nil || o.Included == nil || o.Included.TxHash != external.Hash() {
		t.Fatal("missing competing carrier", err)
	}
	if err = o.save(m); err != nil {
		t.Fatal(err)
	}
	t.Run("finalized watch survives intake failure", func(t *testing.T) {
		check := func(e error) {
			t.Helper()
			if e != nil {
				t.Fatal(e)
			}
		}
		root := t.TempDir()
		check(txmanager.Initialize(ctx, root, domain, client, v))
		journal, e := txmanager.Open(root, domain, client, nil)
		check(e)
		defer func() { _ = journal.Close() }()
		waiting := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: hashes}
		check(waiting.saveTracked(journal, true))
		check(journal.Close())
		journal, e = txmanager.Open(root, domain, client, nil)
		check(e)
		monitor, e := telemetry.StartWorker("", filepath.Join(root, "status.json"), "publisher")
		check(e)
		defer monitor.Close()
		inbox := filepath.Join(root, "inbox")
		check(os.WriteFile(inbox, []byte("not a directory"), 0600))
		worker := publicationRound{account: &account{Domain: domain, TaskDirectory: inbox, client: client, manager: journal}, view: view}
		var after string
		e = worker.round(ctx, nil, &after, monitor)
		if pathErr, ok := errors.AsType[*os.PathError](e); !ok || pathErr.Path != inbox {
			t.Errorf("missing inbox failure: %v", e)
		}
		check(journal.Close())
		journal, e = txmanager.Open(root, domain, client, nil)
		check(e)
		check(waiting.load(journal))
		watched, e := journal.NextTask("")
		check(e)
		if watched != "" || waiting.Included == nil || waiting.Included.TxHash != external.Hash() || waiting.LastCheckedAt.IsZero() {
			t.Fatal("lost final observation or retained completed watch", watched, waiting.Included)
		}
		// A second task needs Prepared. Both failures must be reported and
		// the unfinished task must remain in the observation rotation.
		worker.manager = journal
		other := publicationObservation{BatchID: common.Hash{5}, Publisher: sender, Network: view.Network, Target: view.SettlementTarget}
		check(other.saveTracked(journal, true))
		e = worker.round(ctx, nil, &after, monitor)
		if pathErr, ok := errors.AsType[*os.PathError](e); !ok || pathErr.Path != inbox || !strings.Contains(e.Error(), "requires a Prepared URL") {
			t.Fatal("lost combined errors", e)
		}
		watched, e = journal.NextTask("")
		check(e)
		if watched != other.key() {
			t.Fatal("lost unfinished task", watched)
		}
	})
	approve := func(t *testing.T, a *publicationAction, permit Permission) {
		t.Helper()
		data, err := json.Marshal(permit)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(a.permit, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	serveBatch := func(t *testing.T, manifest da.BatchManifest) string {
		id, err := manifest.ID()
		if err != nil {
			t.Fatal(err)
		}
		prepared := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/batches/"+id.Hex()+"/blobs/0" {
				_, _ = w.Write(blob[:])
				return
			}
			_ = json.NewEncoder(w).Encode(da.Prepared{ID: id, Manifest: manifest, BlobVersionedHashes: hashes})
		}))
		t.Cleanup(prepared.Close)
		return prepared.URL
	}
	servePrepared := func(t *testing.T) string { return serveBatch(t, manifest) }
	t.Run("renewal interrupted before signing", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		prior, next := uint64(1), uint64(2)
		task := publicationObservation{BatchID: id, Network: view.Network, Target: view.SettlementTarget, Publisher: sender, Nonce: &prior, Authorization: intent.Authorization, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: hashes}
		check(task.save(m))
		defer func() { check(o.save(m)) }()
		check(m.Close())
		budget := big.NewInt(1e9)
		worker := publicationAction{task: &task, publicationRound: &publicationRound{view: view, account: &account{Domain: domain, DailyBudgetWei: budget, MinBalanceWei: new(big.Int), Prepared: servePrepared(t), client: client, permit: filepath.Join(dir, "renew-permit")}}}
		permit := Permission{Target: task.Target, FirstGroup: &task.GroupIndex, LastGroup: &task.GroupIndex, Authorization: common.Hash{2}, Expires: time.Now().Add(time.Hour), GasLimit: 400000, FeeCapWei: budget, TipCapWei: budget, BlobFeeCapWei: budget, CumulativeBudgetWei: budget, MaxNetworkFeeWei: budget}
		approve(t, &worker, permit)
		// Stop at the manager's second spending check, after preflight
		// persisted the nonce proposal and before the first signing request.
		var calls int
		stop := errors.New("stop before signing")
		m, err = txmanager.Open(dir, domain, client, signer)
		worker.readView = func(ctx context.Context) (settlementView, error) {
			calls++
			if calls == 2 {
				return settlementView{}, stop
			}
			return view, nil
		}
		check(err)
		worker.manager = m
		logs := backend.logs
		backend.logs = nil
		defer func() { backend.logs = logs }()
		if e := worker.sendPosition(ctx, next, r); !errors.Is(e, stop) {
			t.Fatal("did not reach interruption", e)
		}
		raw, e := m.Task(task.key())
		check(e)
		var pending publicationObservation
		check(json.Unmarshal(raw, &pending))
		if pending.ProvisionalNonce == nil || *pending.ProvisionalNonce != next || pending.Nonce == nil || *pending.Nonce != prior || pending.Authorization != intent.Authorization {
			t.Fatal("lost consumed round before signing")
		}
		// Reopen exactly what survived on disk, without a final task save.
		check(m.Close())
		m = open()
		worker.manager = m
		worker.task = &publicationObservation{BatchID: id, Network: view.Network, Target: view.SettlementTarget, Publisher: sender}
		check(worker.task.load(m))
		consumed, e := (&positionCheck{worker.reader(), worker.task, primary}).loadPosition(next, nil)
		check(e)
		permit.Authorization = intent.Authorization
		approve(t, &worker, permit)
		before := backend.broadcasts
		if e = worker.sendPosition(ctx, next, consumed); e == nil || !strings.Contains(e.Error(), "renewed publication authority") || backend.broadcasts != before {
			t.Fatal("old permit accepted after restart", e)
		}
	})
	snap, err := m.Snapshot(1, big.NewInt(1000000))
	if err != nil || snap.Counters.CanonicalFeeWei.Int64() != 173072 || snap.Counters.Inclusion != 1 {
		t.Fatal("external charge attributed to worker", err)
	}
	t.Run("retire covered signatures", func(t *testing.T) {
		nonce = 2
		a.manager = m
		a.Domain = domain
		retired := priced(6, 2, 4)
		h, err := (txmanager.Submission{Manager: m, Authorize: authorize, BeforeBroadcast: denyBroadcast}).Submit(ctx, v, intent, retired, false)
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
			var got publicationResult
			if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.BatchID != id || len(got.Carriers) != 1 || got.Carriers[0].TxHash != external.Hash() || got.Offset != 0 || got.Count != 1 || got.AccountPending != pending || backend.broadcasts != 2 {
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
		// Resolve a different transaction from this sender, then remove it.
		// The local Blob signature never left custody.
		check := func(e error) {
			t.Helper()
			if e != nil {
				t.Fatal(e)
			}
		}
		occupant, e := types.SignNewTx(key, types.LatestSignerForChainID(chain), &types.DynamicFeeTx{ChainID: chain, Nonce: nonce, To: &sender, Gas: 21000, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2)})
		check(e)
		head := &types.Header{Number: big.NewInt(11), GasLimit: header.GasLimit, ParentHash: header.Hash(), Difficulty: new(big.Int), BaseFee: big.NewInt(1)}
		block := types.NewBlockWithHeader(head).WithBody(types.Body{Transactions: []*types.Transaction{occupant}})
		backend.head, backend.nonce = head, hexutil.Uint64(nonce+1)
		backend.receipts[occupant.Hash()] = &types.Receipt{TxHash: occupant.Hash(), BlockNumber: head.Number, BlockHash: head.Hash(), Logs: []*types.Log{}, GasUsed: 21000, EffectiveGasPrice: big.NewInt(2)}
		check(m.Close())
		m, e = txmanager.Open(dir, domain, externalBlockChain{client, block, nonce}, nil)
		check(e)
		fork := txmanager.View{Block: head}
		if _, e = m.Reconcile(ctx, fork); !errors.Is(e, txmanager.ErrUnknownNonce) {
			t.Fatal(e)
		}
		_, e = m.Claim(txmanager.Operation{Action: txmanager.ActionReconcile, Apply: true, Nonce: nonce, ID: "occupant"}, common.Hash{})
		check(e)
		_, e = m.ResolveExternal(ctx, fork, nonce, func(txmanager.Record, common.Hash) error { return nil })
		check(e)
		check(m.Close())
		m = open()
		a.manager = m
		delete(backend.receipts, occupant.Hash())
		backend.head, backend.nonce = types.CopyHeader(head), hexutil.Uint64(nonce)
		backend.head.Extra = []byte{1}
		_, e = m.Reconcile(ctx, txmanager.View{Block: backend.head})
		check(e)
		backend.head = nil
		snap, e := m.Snapshot(1, big.NewInt(1000000))
		check(e)
		if snap.Counters.Inclusion != 2 || snap.Counters.Reorg != 1 || snap.Counters.CanonicalFeeWei.Int64() != 173072 {
			t.Fatal("incorrect reorg accounting", snap.Counters)
		}
		record, err := m.Record(nonce)
		if err != nil {
			t.Fatal(err)
		}
		if len(record.PastInclusions) != 1 || !record.PastInclusions[0].External || record.PastInclusions[0].Hash != occupant.Hash() {
			t.Fatal("missing external history")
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
		if _, err = (txmanager.Submission{Manager: m, Authorize: authorize, BeforeBroadcast: denyBroadcast}).Submit(ctx, v, intent, retired, false); err == nil || errors.Is(err, txmanager.ErrArchive) {
			t.Fatal("retired signing request reused", err)
		}
		if nextHash, err := (txmanager.Submission{Manager: m, Authorize: authorize, BeforeBroadcast: denyBroadcast}).Submit(ctx, v, intent, priced(3, 1, 2), false); !errors.Is(err, txmanager.ErrArchive) || nextHash == h {
			t.Fatal("new occupation blocked", err)
		}
		// A 100% bump of all three caps would recreate the retired digest.
		_, previewErr := m.Preview(ctx, client, authorize, signer.KeyID(), v, intent, retired)
		_, submitErr := (txmanager.Submission{Manager: m, Authorize: authorize, BeforeBroadcast: denyBroadcast}).Submit(ctx, v, intent, retired, true)
		if submitErr == nil || !strings.Contains(submitErr.Error(), "retired") || previewErr == nil || previewErr.Error() != submitErr.Error() {
			t.Fatal("retired replacement digest", previewErr, submitErr)
		}
		if _, err := m.Preview(ctx, client, authorize, signer.KeyID(), v, intent, priced(7, 2, 4)); err != nil {
			t.Fatal("different replacement digest blocked", err)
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
	if err = a.reader().observe(ctx, &restored); err != nil || restored.Included != nil || len(restored.PastInclusions) != 1 || restored.PastInclusions[0].TxHash != external.Hash() || backend.broadcasts != 2 {
		t.Fatal("orphaned peer retained", err)
	}
	newAccount := func(t *testing.T) (*publicationAction, Permission) {
		t.Helper()
		backend.logs = nil
		dir := t.TempDir()
		nonce = uint64(backend.nonce)
		if err := txmanager.Initialize(ctx, dir, domain, client, v); err != nil {
			t.Fatal(err)
		}
		budget := big.NewInt(1000000000)
		task := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget, Nonce: &nonce, Authorization: intent.Authorization, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: hashes}
		a := publicationAction{task: &task, operation: txmanager.Operation{Action: txmanager.Replay}, publicationRound: &publicationRound{view: view, account: &account{JournalRoot: dir, Domain: domain, DailyBudgetWei: budget, MinBalanceWei: new(big.Int), client: client, permit: filepath.Join(dir, "permit")}}}
		permit := Permission{Target: task.Target, FirstGroup: &task.GroupIndex, LastGroup: &task.GroupIndex, Authorization: intent.Authorization, Expires: time.Now().Add(time.Hour), GasLimit: 400000, FeeCapWei: budget, TipCapWei: budget, BlobFeeCapWei: budget, CumulativeBudgetWei: budget, MaxNetworkFeeWei: budget}
		m, err := txmanager.Open(dir, domain, client, signer)
		if err != nil {
			t.Fatal(err)
		}
		a.manager = m
		t.Cleanup(func() {
			if a.manager != nil {
				_ = a.manager.Close()
			}
		})
		return &a, permit
	}
	t.Run("publication gas limits", func(t *testing.T) {
		prepared := servePrepared(t)
		t.Run("authorization revoked on descendant before signing", func(t *testing.T) {
			a, p := newAccount(t)
			a.operation.Action, a.task.Nonce, a.Prepared = "", nil, prepared
			approve(t, a, p)
			before := backend.broadcasts
			defer func() { backend.head = nil; backend.priorHead = nil; backend.revoked = false }()
			next := types.CopyHeader(header)
			next.ParentHash, next.Number = header.Hash(), big.NewInt(11)
			backend.priorHead, backend.head, backend.revoked = header, next, true
			a.archive = denyArchive
			if e := a.sendPosition(ctx, nonce, txmanager.Record{}); !errors.Is(e, errViewChanged) {
				t.Fatal("signed against stale ancestor", e)
			}
			a.view.Head = next
			if e := a.sendPosition(ctx, nonce, txmanager.Record{}); e == nil || !strings.Contains(e.Error(), "revoked") {
				t.Fatal("missed revocation", e)
			}
			if _, e := a.manager.Record(nonce); !errors.Is(e, pebble.ErrNotFound) || backend.broadcasts != before {
				t.Fatal("reserved revoked spend", e)
			}
		})
		t.Run("scheduled Amsterdam reserve", func(t *testing.T) {
			a, p := newAccount(t)
			a.operation.Action, a.task.Nonce, a.Prepared = "", nil, prepared
			cfg := *a.view.Chain
			activation := header.Time + 12
			cfg.AmsterdamTime = &activation
			a.view.Chain = &cfg
			p.GasLimit = 300_000
			approve(t, a, p)
			a.archive = denyArchive
			if e := a.sendPosition(ctx, nonce, txmanager.Record{}); e == nil || !strings.Contains(e.Error(), "below registration reserve 400000") {
				t.Fatal("froze insufficient gas", e)
			}
			if _, e := a.manager.Record(nonce); !errors.Is(e, pebble.ErrNotFound) {
				t.Fatal("reserved insufficient gas", e)
			}
			p.GasLimit = 400_000
			approve(t, a, p)
			if e := a.sendPosition(ctx, nonce, txmanager.Record{}); !errors.Is(e, txmanager.ErrArchive) {
				t.Fatal(e)
			}
		})
		t.Run("Amsterdam announced after freeze", func(t *testing.T) {
			a, p := newAccount(t)
			a.operation.Action, a.task.Nonce, a.Prepared = "", nil, prepared
			cfg := *a.view.Chain
			cfg.AmsterdamTime = nil
			a.view.Chain = &cfg
			p.GasLimit = 300_000
			approve(t, a, p)
			a.archive = denyArchive
			if e := a.sendPosition(ctx, nonce, txmanager.Record{}); !errors.Is(e, txmanager.ErrArchive) {
				t.Fatal(e)
			}
			r, e := a.manager.Record(nonce)
			if e != nil {
				t.Fatal(e)
			}
			saved := r.Versions[0]
			next := types.CopyHeader(header)
			next.ParentHash, next.Number, next.Time = header.Hash(), big.NewInt(11), header.Time+12
			cfg.AmsterdamTime = &next.Time
			a.view.Head = next
			defer func() { backend.head = nil; backend.accept = false; backend.revoked = false }()
			backend.head, backend.accept = next, true
			a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
				return txmanager.View{Block: next}, nil
			}
			replay := func(id string) error {
				op := txmanager.Operation{Nonce: nonce, Action: txmanager.Replay, ExpectedHash: saved.Hash, Apply: true, ID: id}
				return a.manager.Apply(op, p.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) })
			}
			before := backend.broadcasts
			backend.revoked = true
			if e = replay("revoked"); e == nil || !strings.Contains(e.Error(), "revoked") || backend.broadcasts != before {
				t.Fatal("skipped simulation", e)
			}
			backend.revoked = false
			if e = replay("retry"); e != nil || backend.broadcasts != before+1 || !bytes.Equal(backend.raw, saved.Raw) {
				t.Fatal("failed frozen fork replay", e)
			}
		})
		t.Run("block limit falls before broadcast", func(t *testing.T) {
			a, p := newAccount(t)
			a.operation.Action, a.task.Nonce, a.Prepared = "", nil, prepared
			cfg := *a.view.Chain
			cfg.AmsterdamTime = new(uint64)
			a.view.Chain = &cfg
			p.GasLimit = header.GasLimit
			approve(t, a, p)
			before := backend.broadcasts
			defer func() { backend.head = nil }()
			a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
				backend.head = &types.Header{ParentHash: header.Hash(), Number: big.NewInt(11), GasLimit: header.GasLimit - 1, Difficulty: new(big.Int), BaseFee: big.NewInt(1)}
				return txmanager.View{Block: backend.head}, nil
			}
			err := a.sendPosition(ctx, nonce, txmanager.Record{})
			if !errors.Is(err, txpool.ErrGasLimit) || backend.broadcasts != before {
				t.Fatal("broadcast above the new block limit", err)
			}
			r, err := a.manager.Record(nonce)
			if err != nil || len(r.Versions) != 1 || len(r.Versions[0].Raw) == 0 || r.HasBroadcastAttempt() {
				t.Fatal("lost or exposed the signed publication", err)
			}
		})
		for _, tc := range []struct {
			name      string
			gas       uint64
			amsterdam bool
			rejection string
		}{
			{"below intrinsic", params.TxGas - 1, false, core.ErrIntrinsicGas.Error()},
			{"below estimate", 49_999, false, "estimated gas 50000 exceeds publication gas limit 49999"},
			{"exact estimate below reserve", 50_000, false, "below registration reserve"},
			{"minimum Osaka reserve", 300_000, false, ""},
			{"below Amsterdam reserve", 399_999, true, "below registration reserve"},
			{"minimum Amsterdam reserve", 400_000, true, ""},
			{"Osaka cap", params.MaxTxGas, false, ""},
			{"above Osaka cap", params.MaxTxGas + 1, false, core.ErrGasLimitTooHigh.Error()},
			{"Amsterdam block limit", header.GasLimit, true, ""},
			{"above block limit", header.GasLimit + 1, true, txpool.ErrGasLimit.Error()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p := newAccount(t)
				a.operation.Action, a.task.Nonce, a.Prepared = "", nil, prepared
				if tc.amsterdam {
					cfg := *a.view.Chain
					cfg.AmsterdamTime = new(uint64)
					a.view.Chain = &cfg
				}
				p.GasLimit = tc.gas
				approve(t, a, p)
				a.archive = denyArchive
				err := a.sendPosition(ctx, nonce, txmanager.Record{})
				r, lookup := a.manager.Record(nonce)
				if tc.rejection == "" {
					if !errors.Is(err, txmanager.ErrArchive) || lookup != nil || len(r.Versions) != 1 || len(r.Versions[0].Raw) == 0 {
						t.Fatal("expected signed publication before archive", err, lookup)
					}
				} else if err == nil || !strings.Contains(err.Error(), tc.rejection) || !errors.Is(lookup, pebble.ErrNotFound) || a.task.Nonce != nil || a.task.ProvisionalNonce != nil {
					t.Fatal("invalid gas must be rejected before reservation", err, lookup)
				}
			})
		}
	})
	checkRoundStatus := func(t *testing.T, a *publicationAction, want string) {
		t.Helper()
		path := filepath.Join(a.JournalRoot, "status.json")
		monitor, err := telemetry.StartWorker("", path, "publisher")
		if err != nil {
			t.Fatal(err)
		}
		defer monitor.Close()
		before := backend.broadcasts
		var after string
		err = a.round(ctx, &Task{BatchID: id}, &after, monitor)
		if e := a.publishStatus(monitor, err); e != nil {
			t.Fatal(e)
		}
		status, e := jsonfile.Read[struct {
			CanSend, CanObserve bool
			LastError           string
		}](path)
		if e != nil || !status.CanObserve || status.CanSend != (want == "") || status.LastError != want || backend.broadcasts != before {
			t.Errorf("expected status %q without broadcasting, got %+v, round %v, read %v", want, status, err, e)
		}
		if want != "" {
			out := httptest.NewRecorder()
			monitor.ServeHTTP(out, httptest.NewRequestWithContext(t.Context(), "GET", "/metrics", nil))
			if !strings.Contains(out.Body.String(), fmt.Sprintf("metis_worker_blocked{service=%q,reason=%q} 1", "publisher", want)) {
				t.Errorf("missing blocked metric for %q", want)
			}
		}
	}
	t.Run("finalize peer during balance outage", func(t *testing.T) {
		worker, permit := newAccount(t)
		approve(t, worker, permit)
		worker.TaskDirectory = t.TempDir()
		monitor, err := telemetry.StartWorker("", filepath.Join(worker.JournalRoot, "status.json"), "publisher")
		if err != nil {
			t.Fatal(err)
		}
		defer monitor.Close()
		backend.balanceErr = errors.New("balance unavailable")
		defer func() { backend.balanceErr, backend.logs = nil, nil }()
		waiting := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: hashes}
		if err := waiting.saveTracked(worker.manager, true); err != nil {
			t.Fatal(err)
		}
		var after string
		before := backend.broadcasts
		for _, covered := range []bool{false, true} {
			if covered {
				backend.logs = []types.Log{entry}
			}
			err := worker.round(ctx, nil, &after, monitor)
			if err == nil || !strings.Contains(err.Error(), "balance unavailable") || backend.broadcasts != before {
				t.Fatal("balance outage did not block spending", err)
			}
			key, err := worker.manager.NextTask("")
			if err != nil || (key == "") != covered {
				t.Fatal("incorrect watch during balance outage", key, covered, err)
			}
		}
		if err := waiting.load(worker.manager); err != nil || waiting.Nonce != nil || waiting.Included == nil || waiting.Included.TxHash != external.Hash() {
			t.Fatal("lost peer coverage", err)
		}
	})
	t.Run("retirement persists finality conflict", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		a, permit := newAccount(t)
		approve(t, a, permit)
		a.archive = denyArchive
		hash, err := a.submission().Submit(ctx, v, intent, build(2), false)
		if !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal(err)
		}
		r, err := a.manager.Record(nonce)
		check(err)
		a.task.adopt(nonce, r)
		check(a.task.saveTracked(a.manager, true))
		task, err := a.manager.Task(a.task.key())
		check(err)
		peer := backend.receipts[external.Hash()]
		defer func() { backend.head, backend.logs, backend.receipts[external.Hash()] = nil, nil, peer }()
		backend.head = types.CopyHeader(header)
		backend.head.Extra = []byte("conflict during retirement")
		a.view.Head = backend.head
		carrier := entry
		carrier.BlockHash = backend.head.Hash()
		backend.logs = []types.Log{carrier}
		backend.receipts[external.Hash()] = &types.Receipt{TxHash: external.Hash(), Status: types.ReceiptStatusSuccessful, BlockNumber: header.Number, BlockHash: carrier.BlockHash, Logs: []*types.Log{&carrier}}
		op := txmanager.Operation{Action: txmanager.ActionReconcile, RetireUnexposed: true, Nonce: nonce, ExpectedHash: hash}
		if err := a.preview(ctx, io.Discard, op, r); !errors.Is(err, txmanager.ErrReorg) {
			t.Fatal("preview missed finality conflict", err)
		}
		if f, err := a.manager.Frozen(); err != nil || f != nil {
			t.Fatal("preview wrote a freeze", f, err)
		}
		op.ID, op.Apply = "retire-conflict", true
		err = a.manager.Apply(op, common.Hash{}, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) })
		if !errors.Is(err, txmanager.ErrReorg) {
			t.Fatal("apply missed finality conflict", err)
		}
		check(a.manager.Close())
		backend.head, backend.logs, a.view.Head = nil, nil, header
		a.manager, err = txmanager.Open(a.JournalRoot, domain, client, signer)
		check(err)
		_, err = a.manager.Reconcile(ctx, v)
		check(err)
		s, err := a.manager.Snapshot(0, nil)
		check(err)
		after, err := a.manager.Task(a.task.key())
		check(err)
		if !bytes.Equal(task, after) || s.NextNonce != nonce || s.ReservedWei != r.PendingExposure().OperatingTotalWei.String() {
			t.Fatal("conflict released the task or reservation")
		}
		if s.Frozen == nil || s.Frozen.Reason != "history_conflict" || s.Frozen.Head != carrier.BlockHash {
			t.Fatal("forgot retirement conflict on restart", s.Frozen)
		}
		if _, err := a.submission().Submit(ctx, v, intent, build(5), true); err == nil || !strings.Contains(err.Error(), "account frozen") {
			t.Fatal("signed after finality conflict", err)
		}
	})
	t.Run("cached finalized tag conflicts with carrier branch", func(t *testing.T) {
		a, permit := newAccount(t)
		approve(t, a, permit)
		if _, err := a.manager.Reconcile(ctx, v); err != nil {
			t.Fatal(err)
		}
		// The finalized tag stays at the original block 10 while latest
		// and the numbered block both move to a fork with peer coverage.
		peer := backend.receipts[external.Hash()]
		defer func() { backend.head, backend.logs, backend.receipts[external.Hash()] = nil, nil, peer }()
		backend.head = types.CopyHeader(header)
		backend.head.Extra = []byte("fork with peer coverage")
		carrier := entry
		carrier.BlockHash = backend.head.Hash()
		backend.logs = []types.Log{carrier}
		backend.receipts[external.Hash()] = &types.Receipt{TxHash: external.Hash(), Status: types.ReceiptStatusSuccessful, BlockNumber: header.Number, BlockHash: carrier.BlockHash, Logs: []*types.Log{&carrier}}
		waiting := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: hashes}
		if err := waiting.saveTracked(a.manager, true); err != nil {
			t.Fatal(err)
		}
		monitor, err := telemetry.StartWorker("", filepath.Join(a.JournalRoot, "status.json"), "publisher")
		if err != nil {
			t.Fatal(err)
		}
		defer monitor.Close()
		var after string
		if err := a.round(ctx, &Task{BatchID: id}, &after, monitor); !errors.Is(err, txmanager.ErrReorg) {
			t.Error("accepted stale finalized tag", err)
		}
		if key, err := a.manager.NextTask(""); err != nil || key != waiting.key() {
			t.Error("retired watch on conflicting branch", key, err)
		}
		if f, err := a.manager.Frozen(); err != nil || f == nil || f.Reason != "history_conflict" {
			t.Fatal("missing finality freeze", f, err)
		}
	})
	t.Run("watch retirement checkpoints finality before restart", func(t *testing.T) {
		a, _ := newAccount(t)
		defer func() { backend.head, backend.reorgAtFinal, backend.logs = nil, nil, nil }()
		backend.head = &types.Header{ParentHash: header.Hash(), Number: big.NewInt(11), GasLimit: header.GasLimit, Difficulty: new(big.Int), BaseFee: big.NewInt(1)}
		a.view.Head = backend.head
		tip := txmanager.View{Block: backend.head}
		next, err := a.manager.Reconcile(ctx, tip) // finalized at 10
		if err != nil {
			t.Fatal(err)
		}
		peer := backend.receipts[external.Hash()]
		defer func() { backend.receipts[external.Hash()] = peer }()
		carrier := entry
		carrier.BlockNumber, carrier.BlockHash = 11, backend.head.Hash()
		backend.logs = []types.Log{carrier}
		backend.receipts[external.Hash()] = &types.Receipt{TxHash: external.Hash(), Status: types.ReceiptStatusSuccessful, BlockNumber: backend.head.Number, BlockHash: carrier.BlockHash, Logs: []*types.Log{&carrier}}
		waiting := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: hashes}
		if err := waiting.saveTracked(a.manager, true); err != nil {
			t.Fatal(err)
		}
		if err := a.process(ctx, Task{BatchID: id}, next, nil); err != nil {
			t.Fatal(err)
		}
		if key, err := a.manager.NextTask(""); err != nil || key != waiting.key() || a.reported.Included == nil {
			t.Fatal("lost watch before carrier finality", key, err)
		}
		backend.reorgAtFinal = backend.head // finalized advances to 11 during observation
		if err := a.process(ctx, Task{BatchID: id}, next, nil); err != nil {
			t.Fatal(err)
		}
		if key, err := a.manager.NextTask(""); err != nil || key != "" || a.reported.Included == nil {
			t.Fatal("finalized carrier still watched", key, err)
		}
		if err := a.manager.Close(); err != nil {
			t.Fatal(err)
		}
		a.manager, err = txmanager.Open(a.JournalRoot, domain, client, signer)
		if err != nil {
			t.Fatal(err)
		}
		backend.reorgAtFinal = nil
		if _, err := a.manager.Reconcile(ctx, tip); !errors.Is(err, txmanager.ErrNewView) {
			t.Error("accepted lagging finalized tag after watch retirement", err)
		}
		backend.head = types.CopyHeader(backend.head)
		backend.head.Extra = []byte("conflicting finalized block")
		if _, err := a.manager.Reconcile(ctx, txmanager.View{Block: backend.head}); !errors.Is(err, txmanager.ErrReorg) {
			t.Error("missed finalized fork after watch retirement", err)
		}
		if f, err := a.manager.Frozen(); err != nil || f == nil || f.Reason != "history_conflict" {
			t.Fatal("missing finality freeze", f, err)
		}
	})
	t.Run("peer reorg during finality check", func(t *testing.T) {
		worker, _ := newAccount(t)
		defer func() { backend.head, backend.reorgAtFinal, backend.logs = nil, nil, nil }()
		backend.logs = []types.Log{entry}
		waiting := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: hashes}
		if err := waiting.saveTracked(worker.manager, true); err != nil {
			t.Fatal(err)
		}
		branch := types.CopyHeader(header)
		branch.Extra = []byte("new canonical branch")
		backend.reorgAtFinal = branch
		err := worker.process(ctx, Task{BatchID: id}, nonce, nil)
		watched, e := worker.manager.NextTask("")
		if !errors.Is(err, errViewChanged) || e != nil || watched != waiting.key() {
			t.Fatal("retired peer coverage from the old branch", watched, err, e)
		}
		if err := waiting.load(worker.manager); err != nil || waiting.Included != nil || len(waiting.PastInclusions) != 1 {
			t.Fatal("retained removed carrier", err)
		}
	})
	t.Run("resume peer search after restart", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		worker, _ := newAccount(t)
		defer func() {
			backend.head, backend.priorHead, backend.logs = nil, nil, nil
			backend.stopAfterPage, backend.logLimit = false, 0
		}()
		waiting := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: view.SettlementTarget, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: hashes}
		check(waiting.saveTracked(worker.manager, true))
		backend.logs = []types.Log{entry}
		backend.head = types.CopyHeader(header)
		backend.head.Number = big.NewInt(17)
		backend.stopAfterPage, backend.logLimit = true, 2
		search := func() error {
			backend.logEnds = nil
			worker.view.Head, worker.view.FromBlock = backend.head, 8
			return worker.process(ctx, Task{BatchID: id}, nonce, nil)
		}
		for pass, want := range []uint64{17, 17, 15} {
			switch pass {
			case 1: // Replacing the anchor invalidates prior pages.
				backend.head.Extra = []byte("replacement branch")
			case 2: // Extending the new branch preserves the cursor.
				backend.priorHead = backend.head
				backend.head = &types.Header{ParentHash: backend.priorHead.Hash(), Number: big.NewInt(18), Difficulty: new(big.Int)}
			}
			err := search()
			if err == nil || !strings.Contains(err.Error(), "deadline exceeded") || len(backend.logEnds) != 2 || backend.logEnds[0] != want {
				t.Fatal("wrong search page after restart", pass, backend.logEnds, err)
			}
			check(worker.manager.Close())
			worker.manager, err = txmanager.Open(worker.JournalRoot, domain, client, nil)
			check(err)
		}
		backend.stopAfterPage = false
		check(search())
		check(waiting.load(worker.manager))
		key, err := worker.manager.NextTask("")
		if err != nil || key != "" || waiting.Included == nil || waiting.Included.TxHash != external.Hash() || waiting.Search != nil || len(backend.logEnds) == 0 || backend.logEnds[0] != 13 {
			t.Fatal("did not finish peer search", key, backend.logEnds, err)
		}
	})
	t.Run("completed reconciliation during outage", func(t *testing.T) {
		a, _ := newAccount(t)
		op := txmanager.Operation{Action: txmanager.ActionReconcile, Nonce: nonce, ID: "offline-reconcile", Apply: true}
		var result bytes.Buffer
		if err := a.manager.Apply(op, common.Hash{}, &result, func(w io.Writer) error { return a.applyTransaction(ctx, w, op) }); err != nil {
			t.Fatal(err)
		}
		if err := a.manager.Close(); err != nil {
			t.Fatal(err)
		}
		a.manager = nil
		a.RPC = "http://127.0.0.1:1"
		file := filepath.Join(a.JournalRoot, "offline.json")
		data, err := json.Marshal(a.Configuration)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
		var replay bytes.Buffer
		if err := Transaction(ctx, &replay, file, "", op); err != nil || replay.String() != result.String() {
			t.Fatal("lost operation without live route", err)
		}
	})
	t.Run("lost signing response with competing coverage", func(t *testing.T) {
		a, permit := newAccount(t)
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		approve(t, a, permit)
		before := backend.broadcasts
		openWith := func(key txmanager.Backend) {
			check(a.manager.Close())
			m, e := txmanager.Open(a.JournalRoot, domain, client, key)
			check(e)
			a.manager = m
		}
		lost := &lostPublicationSignature{Backend: signer}
		openWith(lost)
		a.operation.Action = ""
		a.task.Nonce = nil
		a.Prepared = servePrepared(t)
		if err := a.sendPosition(ctx, nonce, txmanager.Record{}); err == nil || lost.hash == (common.Hash{}) {
			t.Fatal("missing lost signature", err)
		}
		check(a.manager.Close())
		file := filepath.Join(a.JournalRoot, "config.json")
		b, e := json.Marshal(a.Configuration)
		check(e)
		check(os.WriteFile(file, b, 0600))
		var report struct {
			txmanager.PublicRecord
			SigningVersion uint64
			SigningDigest  common.Hash
		}
		var out bytes.Buffer
		check(Transaction(ctx, &out, file, "", txmanager.Operation{Action: txmanager.ActionReport, Nonce: nonce}))
		check(json.Unmarshal(out.Bytes(), &report))
		if report.SigningVersion != 1 || report.SigningDigest != lost.digest || bytes.Contains(out.Bytes(), []byte("Unsigned")) {
			t.Fatal("wrong pending signing request")
		}
		m, e := txmanager.Open(a.JournalRoot, domain, client, signer)
		check(e)
		a.manager = m
		t.Run("exhausted signing status", func(t *testing.T) {
			m.Policy.MaxSignAttempts = 1
			defer func() { m.Policy.MaxSignAttempts = 2 }()
			checkRoundStatus(t, a, "sign_attempts_exhausted")
		})
		backend.logs = []types.Log{entry}
		checkRoundStatus(t, a, "operator_recovery_required")
		r, e := m.Record(nonce)
		check(e)
		exposure := r.PendingExposure().OperatingTotalWei
		if r.Versions[0].SigningAttempts != 1 || exposure.Sign() <= 0 || a.reported.Nonce == nil || *a.reported.Nonce != nonce || a.reported.Included == nil || backend.broadcasts != before {
			t.Fatal("coverage changed liability or retried signing")
		}
		op := txmanager.Operation{Action: txmanager.ActionResumeSigning, Nonce: nonce, Intent: report.ID, ExpectedDigest: report.SigningDigest, Version: report.SigningVersion, AcknowledgeDuplicate: true, Apply: true}
		apply := func(id string) error {
			op.ID = id
			return m.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) })
		}
		for _, change := range []func(*txmanager.Operation){
			func(o *txmanager.Operation) { o.AcknowledgeDuplicate = false },
			func(o *txmanager.Operation) { o.Intent[0] ^= 1 },
			func(o *txmanager.Operation) { o.ExpectedDigest[0] ^= 1 },
			func(o *txmanager.Operation) { o.Version++ },
		} {
			bad := op
			change(&bad)
			if _, err := m.Target(bad); !errors.Is(err, txmanager.ErrBusy) {
				t.Fatal("unbound signing operation", err)
			}
		}
		for _, tc := range []struct {
			id, want       string
			allow, covered bool
			maxAttempts    uint64
		}{
			{"unapproved", "group already covered", false, true, 2},
			{"without-coverage", "signing recovery requires verified external coverage", true, false, 2},
			{"exhausted", "signature attempt limit reached", true, true, 1},
		} {
			permit.AllowDuplicateSpend = tc.allow
			approve(t, a, permit)
			backend.logs = nil
			if tc.covered {
				backend.logs = []types.Log{entry}
			}
			m.Policy.MaxSignAttempts = tc.maxAttempts
			if err := apply(tc.id); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatal(tc.id, err)
			}
			saved, err := m.Record(nonce)
			if err != nil || saved.Versions[0].SigningAttempts != 1 || backend.broadcasts != before {
				t.Fatal(tc.id, "rejection changed signing or broadcast attempts", err)
			}
		}
		m.Policy.MaxSignAttempts = 2
		out.Reset()
		preview := op
		preview.ID, preview.Apply = "", false
		const differentKey = "arn:aws:kms:us-east-1:111122223333:key/other"
		a.KMSKeyARN = differentKey
		if err := a.preview(ctx, io.Discard, preview, r); err == nil || !strings.Contains(err.Error(), "different key") {
			t.Error("preview accepted a different signing key", err)
		}
		a.KMSKeyARN = ""
		check(a.preview(ctx, &out, preview, r))
		var quote struct {
			DuplicateSpend bool
			Reservation    *txmanager.Reservation
		}
		check(json.Unmarshal(out.Bytes(), &quote))
		if !quote.DuplicateSpend || quote.Reservation == nil || quote.Reservation.OperatingTotalWei.Cmp(exposure) != 0 || backend.broadcasts != before {
			t.Fatal("preview omitted duplicate risk or changed exposure")
		}
		a.archive = denyArchive
		if err := apply("recover"); !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal("archive check bypassed", err)
		}
		// The final allowed attempt returned a signature. Completing the
		// archive now uses saved bytes, independent of the configured key.
		signed, e := m.Target(preview)
		check(e)
		a.KMSKeyARN = differentKey
		check(a.preview(ctx, io.Discard, preview, signed))
		a.KMSKeyARN = ""
		snapshot, e := m.Snapshot(0, nil)
		check(e)
		if snapshot.SignLimitError != nil {
			t.Fatal("saved signature still blocked by the attempt limit")
		}
		a.archive = nil
		if err := apply("recover"); err == nil || backend.broadcasts != before {
			t.Fatal("operation replayed", err)
		}
		if err := apply("resume-after-archive"); err == nil || backend.broadcasts != before+1 {
			t.Fatal("missing broadcast with lost RPC reply", err)
		}
		r, e = m.Record(nonce)
		check(e)
		if len(r.Versions) != 1 || r.Versions[0].Digest != report.SigningDigest || r.Versions[0].SigningAttempts != 2 || r.Versions[0].Hash != lost.hash || r.PendingExposure().OperatingTotalWei.Cmp(exposure) != 0 {
			t.Fatal("lost exposure or changed request")
		}
		if _, err := m.Target(op); !errors.Is(err, txmanager.ErrBusy) {
			t.Fatal("recovery allowed after broadcast", err)
		}
		backend.nonce++
		backend.receipts[lost.hash] = &types.Receipt{Status: types.ReceiptStatusFailed, TxHash: lost.hash, BlockHash: header.Hash(), BlockNumber: header.Number, Logs: []*types.Log{}, GasUsed: 21000, EffectiveGasPrice: big.NewInt(2), BlobGasUsed: 131072, BlobGasPrice: big.NewInt(1)}
		defer func() { backend.nonce--; delete(backend.receipts, lost.hash) }()
		next, e := m.Reconcile(ctx, v)
		check(e)
		r, e = m.Record(nonce)
		check(e)
		if next != nonce+1 || r.Included == nil || r.Included.Hash != lost.hash || r.PendingExposure().OperatingTotalWei.Sign() != 0 || r.Included.ExecutionFee.Int64() != 42000 || r.Included.ActualBlobWei.Int64() != 131072 {
			t.Fatal("lost canonical charge or blocked next nonce", next)
		}
	})
	replaceAfterSigningLoss := func(t *testing.T, covered, earlyRise bool) {
		a, permit := newAccount(t)
		permit.AllowDuplicateSpend = true
		approve(t, a, permit)
		if err := a.task.save(a.manager); err != nil {
			t.Fatal(err)
		}
		if err := a.manager.Close(); err != nil {
			t.Fatal(err)
		}
		lost := &lostPublicationSignature{Backend: signer}
		m, err := txmanager.Open(a.JournalRoot, domain, client, lost)
		if err != nil {
			t.Fatal(err)
		}
		a.manager = m
		before := backend.broadcasts
		if _, err = a.submission().Submit(ctx, v, intent, build(2), false); err == nil || lost.hash == (common.Hash{}) {
			t.Fatal("missing lost response", err)
		}
		if err = m.Close(); err != nil {
			t.Fatal(err)
		}
		m, err = txmanager.Open(a.JournalRoot, domain, client, signer)
		if err != nil {
			t.Fatal(err)
		}
		a.manager = m
		a.archive = denyArchive
		apply := func(op txmanager.Operation) error {
			return m.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) })
		}
		bump := txmanager.Operation{Action: txmanager.Replace, Nonce: nonce, ExpectedHash: lost.hash, Apply: true, ID: "reprice"}
		if !covered && earlyRise {
			backend.blobBase = 9
			defer func() { backend.blobBase = 0; backend.accept = false }()
			permit.AllowDuplicateSpend, permit.AllowAutoReplace = false, true
			approve(t, a, permit)
			original, err := m.Record(nonce)
			if err != nil {
				t.Fatal(err)
			}
			op := txmanager.Operation{Action: txmanager.ActionResumeSigning, Nonce: nonce, Intent: original.ID, Version: 1, ExpectedDigest: lost.digest, AcknowledgeDuplicate: true}
			var out bytes.Buffer
			if err := a.preview(ctx, &out, op, original); err != nil || !bytes.Contains(out.Bytes(), []byte(`"SignatureOnly":true`)) || !bytes.Contains(out.Bytes(), []byte(`"DuplicateSpend":false`)) {
				t.Fatal("missing uncovered recovery preview", err)
			}
			m.Policy.BumpCooldown = 0
			resume := func() error { return a.process(ctx, Task{BatchID: id}, nonce, nil) }
			limit := permit.CumulativeBudgetWei
			permit.CumulativeBudgetWei = big.NewInt(1)
			approve(t, a, permit)
			if err := resume(); !errors.Is(err, txmanager.ErrCumulative) {
				t.Fatal("automatic recovery bypassed budget", err)
			}
			permit.CumulativeBudgetWei = limit
			approve(t, a, permit)
			if err := resume(); err != nil {
				t.Fatal("uncovered signing recovery", err)
			}
			r, err := m.Record(nonce)
			if err != nil || len(r.Versions) != 1 || r.Versions[0].Hash != lost.hash || r.Versions[0].Digest != lost.digest || r.Versions[0].SigningAttempts != 2 || r.HasBroadcastAttempt() || backend.broadcasts != before {
				t.Fatal("expected exact signature without send", err)
			}
			permit.AllowAutoReplace = false
			approve(t, a, permit)
			if err := resume(); !errors.Is(err, txmanager.ErrFeeCap) || backend.broadcasts != before {
				t.Fatal("expected fee block without bump permission", err)
			}
			permit.AllowAutoReplace = true
			approve(t, a, permit)
			a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) { return v, nil }
			backend.accept = true
			if err := resume(); err != nil {
				t.Fatal("uncovered replacement", err)
			}
			r, err = m.Record(nonce)
			if err != nil || len(r.Versions) != 2 || r.AutoReplacements != 1 || r.Versions[0].Hash != lost.hash || r.Versions[0].Attempts != 0 || backend.broadcasts != before+1 || !bytes.Equal(backend.raw, r.Versions[1].Raw) {
				t.Fatal("expected only automatic replacement on wire", err)
			}
			return
		}
		if covered {
			backend.logs = []types.Log{entry}
			defer func() { backend.blobBase = 0 }()
			r, err := m.Record(nonce)
			if err != nil {
				t.Fatal(err)
			}
			recover := txmanager.Operation{Action: txmanager.ActionResumeSigning, Nonce: nonce, Intent: r.ID, Version: 1, ExpectedDigest: lost.digest, AcknowledgeDuplicate: true, Apply: true, ID: "recover"}
			if earlyRise {
				backend.blobBase = 9
				a.archive = nil
				preview := recover
				preview.ID, preview.Apply = "", false
				var out bytes.Buffer
				if err := a.preview(ctx, &out, preview, r); err != nil || !bytes.Contains(out.Bytes(), []byte(`"SignatureOnly":true`)) {
					t.Fatal("missing signature-only preview", err)
				}
				limit := permit.CumulativeBudgetWei
				permit.CumulativeBudgetWei = big.NewInt(1)
				approve(t, a, permit)
				denied := recover
				denied.ID = "denied-recovery"
				if err := apply(denied); !errors.Is(err, txmanager.ErrCumulative) {
					t.Fatal("signature recovery bypassed budget", err)
				}
				permit.CumulativeBudgetWei = limit
				approve(t, a, permit)
				out.Reset()
				if err := m.Apply(recover, permit.Authorization, &out, func(out io.Writer) error { return a.applyTransaction(ctx, out, recover) }); err != nil || !bytes.Contains(out.Bytes(), []byte(`"SignatureOnly":true`)) || !bytes.Contains(out.Bytes(), []byte(lost.hash.Hex())) || backend.broadcasts != before {
					t.Fatal("expected saved original signature without broadcast", err, out.String())
				}
			} else if err := apply(recover); !errors.Is(err, txmanager.ErrArchive) {
				t.Fatal("missing archive outage after signing recovery", err)
			}
			backend.blobBase = 9
			recover.ID = "old-prices"
			if err := apply(recover); err == nil || !strings.Contains(err.Error(), "blob fee cap below base fee") {
				t.Fatal("stale prices passed simulation", err)
			}
			r, err = m.Record(nonce)
			if err != nil {
				t.Fatal(err)
			}
			preview := bump
			preview.ID, preview.Apply = "", false
			if err := a.preview(ctx, io.Discard, preview, r); err == nil || !strings.Contains(err.Error(), "--ack-duplicate-spend") {
				t.Fatal("missing explicit duplicate spend acknowledgement", err)
			}
			preview.AcknowledgeDuplicate, bump.AcknowledgeDuplicate = true, true
			permit.AllowDuplicateSpend = false
			approve(t, a, permit)
			if err := a.preview(ctx, io.Discard, preview, r); err == nil {
				t.Fatal("bypassed duplicate spending permission")
			}
			permit.AllowDuplicateSpend = true
			limit := permit.CumulativeBudgetWei
			permit.CumulativeBudgetWei = r.PendingExposure().OperatingTotalWei
			approve(t, a, permit)
			denied := bump
			denied.ID = "over-budget"
			if err := apply(denied); !errors.Is(err, txmanager.ErrCumulative) {
				t.Fatal("expected cumulative budget refusal", err)
			}
			permit.CumulativeBudgetWei = limit
			approve(t, a, permit)
			var out bytes.Buffer
			if err := a.preview(ctx, &out, preview, r); err != nil || !bytes.Contains(out.Bytes(), []byte(`"DuplicateSpend":true`)) {
				t.Fatal("missing duplicate price preview", err)
			}
			backend.accept = true
			defer func() { backend.accept = false }()
			a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
				return v, nil
			}
		} else if _, err = a.submission().Submit(ctx, v, intent, build(2), false); !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal("missing archive outage", err)
		}
		err = apply(bump)
		if covered && err != nil || !covered && !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal("unexpected replacement result", err)
		}
		r, err := m.Record(nonce)
		if err != nil || len(r.Versions) != 2 || r.Versions[0].SigningAttempts != 2 || r.Versions[1].SigningAttempts != 1 || r.HasBroadcastAttempt() != covered {
			t.Fatal("unexpected exposure", err)
		}
		if covered {
			repriced, err := r.Versions[1].Request()
			if err != nil || repriced.BlobGasFeeCap().Uint64() < 9 || r.Versions[0].Hash != lost.hash || r.PendingExposure().OperatingTotalWei.Cmp(repriced.Cost()) != 0 {
				t.Fatal("did not retain original signature and maximum liability", err)
			}
			if backend.broadcasts != before+1 || !bytes.Equal(backend.raw, r.Versions[1].Raw) || r.Versions[0].Attempts != 0 {
				t.Fatal("expected only the approved replacement to be sent")
			}
			return
		}
		backend.logs = []types.Log{entry}
		a.archive = nil
		version, digest := r.InterruptedPublication()
		if version != 2 || digest != r.Versions[1].Digest {
			t.Fatal("lost recovery target after replacement")
		}
		err = apply(txmanager.Operation{Action: txmanager.ActionResumeSigning, Nonce: nonce, Intent: r.ID, Version: version, ExpectedDigest: digest, AcknowledgeDuplicate: true, Apply: true, ID: "send-saved"})
		if err == nil || backend.broadcasts != before+1 || !bytes.Equal(backend.raw, r.Versions[1].Raw) {
			t.Fatal("expected lost reply for exact saved replacement", err)
		}
	}
	t.Run("lost response followed by unbroadcast replacement", func(t *testing.T) { replaceAfterSigningLoss(t, false, false) })
	t.Run("reprice recovered signature after competing coverage", func(t *testing.T) { replaceAfterSigningLoss(t, true, false) })
	t.Run("uncovered price rise before signing recovery", func(t *testing.T) { replaceAfterSigningLoss(t, false, true) })
	t.Run("price rise before signing recovery", func(t *testing.T) { replaceAfterSigningLoss(t, true, true) })
	t.Run("manual duplicate spend", func(t *testing.T) {
		a, permit := newAccount(t)
		m, task := a.manager, a.task
		approve(t, a, permit)
		before := backend.broadcasts
		original, err := a.submission().Submit(ctx, v, intent, build(2), false)
		if err == nil || backend.broadcasts != before+1 {
			t.Fatal("missing first attempt", err)
		}
		backend.logs = []types.Log{entry}
		if _, err = a.submission().Submit(ctx, v, intent, build(5), true); err == nil || backend.broadcasts != before+1 {
			t.Fatal("unapproved duplicate spend", err)
		}
		permit.AllowDuplicateSpend = true
		approve(t, a, permit)
		// A preview must recognize a detached but exposed journal entry
		// under the same duplicate-spend rules as apply.
		task.Nonce = nil
		if err = task.save(m); err != nil {
			t.Fatal(err)
		}
		replay := txmanager.Operation{Action: txmanager.Replay, Nonce: nonce, ExpectedHash: original}
		pending, err := m.Target(replay)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.preview(ctx, io.Discard, replay, pending); err == nil || !strings.Contains(err.Error(), "--ack-duplicate-spend") {
			t.Fatal("duplicate replay without acknowledgement", err)
		}
		if task.Nonce != nil {
			t.Fatal("preview mutated the detached task")
		}
		task.adopt(nonce, pending)
		if _, err = a.submission().Submit(ctx, v, intent, build(5), true); err == nil || !strings.Contains(err.Error(), "--ack-duplicate-spend") || backend.broadcasts != before+1 {
			t.Fatal("duplicate bump without acknowledgement", err)
		}
		replay.AcknowledgeDuplicate = true
		if err = a.preview(ctx, io.Discard, replay, pending); err != nil || backend.broadcasts != before+1 {
			t.Fatal("failed detached replay preview", err)
		}
		// The preview's approval cannot authorize a later operation.
		bump := txmanager.Operation{Action: txmanager.Replace, Nonce: nonce, ExpectedHash: original, Apply: true, ID: "unacknowledged-bump"}
		apply := func(op txmanager.Operation) error {
			return m.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) })
		}
		if err := apply(bump); err == nil || !strings.Contains(err.Error(), "--ack-duplicate-spend") || backend.broadcasts != before+1 {
			t.Fatal("preview leaked duplicate approval", err)
		}
		bump.ID, bump.AcknowledgeDuplicate = "acknowledged-bump", true
		err = apply(bump)
		record, readErr := m.Record(nonce)
		if readErr != nil || len(record.Versions) != 2 {
			t.Fatal("missing replacement", readErr, err)
		}
		replacement := record.Versions[1].Hash
		if err == nil || replacement == original || backend.broadcasts != before+2 {
			t.Fatal("replacement failed after signing", err)
		}
		op := txmanager.Operation{Action: txmanager.ActionReconcile, RetireUnexposed: true, Nonce: nonce, ExpectedHash: replacement}
		if err = m.RetireUnexposed(ctx, client, v, op, external.Hash(), txmanager.TrackedTask{Key: task.key()}); !errors.Is(err, txmanager.ErrBusy) {
			t.Fatal("exposed version retired", err)
		}
	})

	checkManualReplacement := func(t *testing.T, result txmanager.Result) {
		a, permit := newAccount(t)
		permit.AllowAutoReplace = true
		approve(t, a, permit)
		if err := a.task.save(a.manager); err != nil {
			t.Fatal(err)
		}
		defer func() { backend.accept, backend.sendErr, backend.pending = false, nil, nil }()
		backend.accept = true
		original, err := a.submission().Submit(ctx, v, intent, build(2), false)
		if err != nil {
			t.Fatal(err)
		}
		var old types.Transaction
		if err := old.UnmarshalBinary(backend.raw); err != nil {
			t.Fatal(err)
		}
		backend.accept = result == txmanager.Accepted
		if result == txmanager.Underpriced {
			backend.sendErr = txpool.ErrReplaceUnderpriced
		}
		op := txmanager.Operation{Action: txmanager.Replace, Nonce: nonce, ExpectedHash: original, Apply: true, ID: "manual"}
		err = a.manager.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) })
		if result != txmanager.Accepted {
			if err == nil || !strings.Contains(err.Error(), string(result)) {
				t.Fatal("unexpected broadcast result", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		if err := a.manager.Close(); err != nil {
			t.Fatal(err)
		}
		a.manager, err = txmanager.Open(a.JournalRoot, domain, client, signer)
		if err != nil {
			t.Fatal(err)
		}
		if result == txmanager.Accepted {
			var replacement types.Transaction
			if err := replacement.UnmarshalBinary(backend.raw); err != nil {
				t.Fatal(err)
			}
			backend.pending = &replacement
			checkRoundStatus(t, a, "")
			backend.pending = nil
		}
		if result != txmanager.Underpriced {
			checkRoundStatus(t, a, "")
			a.manager.Policy.Backoff = 0
			checkRoundStatus(t, a, "")
			a.manager.Policy.Backoff, a.manager.Policy.StaleAfter = time.Hour, 0
			checkRoundStatus(t, a, "")
			a.manager.Policy.Backoff = 0
		}
		// Any live version can still consume the nonce.
		checkRoundStatus(t, a, "operator_recovery_required")
		backend.pending = &old
		checkRoundStatus(t, a, "")
		backend.pending = nil
		checkRoundStatus(t, a, "operator_recovery_required")
	}
	t.Run("rejected manual replacement", func(t *testing.T) { checkManualReplacement(t, txmanager.Underpriced) })
	t.Run("evicted manual replacement", func(t *testing.T) { checkManualReplacement(t, txmanager.Accepted) })
	t.Run("unknown manual replacement", func(t *testing.T) { checkManualReplacement(t, txmanager.Unknown) })
	t.Run("manual replacement blocked before broadcast", func(t *testing.T) {
		a, permit := newAccount(t)
		permit.AllowAutoReplace = true
		approve(t, a, permit)
		if err := a.task.save(a.manager); err != nil {
			t.Fatal(err)
		}
		original, err := a.submission().Submit(ctx, v, intent, build(2), false)
		if err == nil || original == (common.Hash{}) {
			t.Fatal("expected an earlier broadcast attempt", err)
		}
		a.archive = denyArchive
		op := txmanager.Operation{Action: txmanager.Replace, Nonce: nonce, ExpectedHash: original, Apply: true, ID: "archive-failed"}
		err = a.manager.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) })
		if !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal("replacement did not stop at archive", err)
		}
		if err := a.manager.Close(); err != nil {
			t.Fatal(err)
		}
		a.manager, err = txmanager.Open(a.JournalRoot, domain, client, signer)
		if err != nil {
			t.Fatal(err)
		}
		a.manager.Policy.BumpCooldown = 0
		defer func() { backend.blobBase = 0 }()
		backend.blobBase = 9
		checkRoundStatus(t, a, "operator_recovery_required")
		backend.blobBase = 1
		checkRoundStatus(t, a, "operator_recovery_required")
		r, err := a.manager.Record(nonce)
		if err != nil || len(r.Versions) != 2 || len(r.Versions[1].Raw) == 0 || r.Versions[1].Attempts != 0 || r.AutoReplacements != 0 || r.CanAutoReplace(a.manager.Policy, true) {
			t.Fatal("automatic recovery changed manual replacement", err)
		}
	})
	t.Run("interrupted manual replacement", func(t *testing.T) {
		a, permit := newAccount(t)
		approve(t, a, permit)
		m := a.manager
		if err := a.task.save(m); err != nil {
			t.Fatal(err)
		}
		original, err := a.submission().Submit(ctx, v, intent, build(2), false)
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
		if !errors.Is(err, os.ErrNotExist) || e != nil || len(record.Versions) != 1 {
			t.Fatal("failed key lookup staged a replacement", err, e)
		}
		if err = m.Close(); err != nil {
			t.Fatal(err)
		}
		lost := &lostPublicationSignature{Backend: signer}
		m, err = txmanager.Open(a.JournalRoot, domain, client, lost)
		if err != nil {
			t.Fatal(err)
		}
		a.manager = m
		op.ID = "lost-replacement"
		err = apply()
		record, e = m.Record(nonce)
		if err == nil || lost.hash == (common.Hash{}) || e != nil || len(record.Versions) != 2 || record.Versions[1].Hash != (common.Hash{}) {
			t.Fatal("missing interrupted signature", err, e)
		}
		frozen := record.Versions[1]
		if record.Decide(time.Now().Add(time.Hour), m.Policy, true, true, false) != txmanager.Wait {
			t.Fatal("manual replacement resumed without operator approval")
		}
		if err = m.Close(); err != nil {
			t.Fatal(err)
		}
		m, err = txmanager.Open(a.JournalRoot, domain, client, signer)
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
		a.operation.Action = ""
		prior := uint64(1)
		a.task.Nonce = &prior
		record := txmanager.Record{PublicationSource: txmanager.Explicit, Intent: intent, Included: &txmanager.Inclusion{External: true, Status: types.ReceiptStatusSuccessful}}
		before := backend.broadcasts
		approve(t, a, permit)
		if err := a.sendPosition(ctx, nonce, record); err == nil || backend.broadcasts != before {
			t.Fatal("spent with previous permission", err)
		}
		a.Prepared = servePrepared(t)
		permit.Authorization = common.Hash{2}
		approve(t, a, permit)
		err := a.sendPosition(ctx, nonce, record)
		fresh, e := a.manager.Record(nonce)
		if e != nil || fresh.Intent.Authorization != permit.Authorization || backend.broadcasts != before+1 || *a.task.Nonce != nonce {
			t.Fatal("renewal failed", err, e)
		}
	})
	t.Run("publication reorg with external nonce gap", func(t *testing.T) {
		check := func(e error) {
			t.Helper()
			if e != nil {
				t.Fatal(e)
			}
		}
		a, permit := newAccount(t)
		a.Prepared = servePrepared(t)
		task := Task{BatchID: id}
		head := &types.Header{Number: big.NewInt(11), GasLimit: header.GasLimit, ParentHash: header.Hash(), Difficulty: new(big.Int), BaseFee: big.NewInt(1)}
		a.view.Head, backend.head, backend.accept = head, head, true
		defer func() { backend.nonce, backend.head, backend.accept = hexutil.Uint64(nonce), nil, false }()
		view := txmanager.View{Block: head}
		step := func(next uint64) {
			t.Helper()
			backend.nonce = hexutil.Uint64(next)
			if got, e := a.manager.Reconcile(ctx, view); e != nil || got != next {
				t.Fatalf("cursor %d, want %d: %v", got, next, e)
			}
		}
		run := func(next uint64) error { return a.process(ctx, task, next, nil) }
		approve(t, a, permit)
		check(run(nonce))
		var first types.Transaction
		check(first.UnmarshalBinary(backend.raw))
		gap, later := nonce+1, nonce+2
		occupant, e := types.SignNewTx(key, types.LatestSignerForChainID(chain), &types.DynamicFeeTx{ChainID: chain, Nonce: gap, To: &sender, Gas: 21000, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2)})
		check(e)
		defer func() { delete(backend.receipts, first.Hash()); delete(backend.receipts, occupant.Hash()) }()
		include := func(tx *types.Transaction, status uint64) {
			backend.receipts[tx.Hash()] = &types.Receipt{TxHash: tx.Hash(), Status: status, BlockNumber: head.Number, BlockHash: head.Hash(), Logs: []*types.Log{}, GasUsed: 21000, EffectiveGasPrice: big.NewInt(2), BlobGasUsed: tx.BlobGas(), BlobGasPrice: big.NewInt(1)}
		}
		resolve := func(opID string) {
			t.Helper()
			include(occupant, types.ReceiptStatusSuccessful)
			backend.nonce = hexutil.Uint64(later)
			check(a.manager.Close())
			block := types.NewBlockWithHeader(head).WithBody(types.Body{Transactions: []*types.Transaction{&first, occupant}})
			a.manager, e = txmanager.Open(a.JournalRoot, domain, externalBlockChain{client, block, nonce}, signer)
			check(e)
			if _, err := a.manager.Reconcile(ctx, view); !errors.Is(err, txmanager.ErrUnknownNonce) {
				t.Fatal("unknown occupant", err)
			}
			_, err := a.manager.Claim(txmanager.Operation{Action: txmanager.ActionReconcile, Apply: true, Nonce: gap, ID: opID}, common.Hash{})
			check(err)
			_, err = a.manager.ResolveExternal(ctx, view, gap, func(txmanager.Record, common.Hash) error { return nil })
			check(err)
			check(a.manager.Close())
			a.manager, e = txmanager.Open(a.JournalRoot, domain, client, signer)
			check(e)
			step(later)
		}
		include(&first, types.ReceiptStatusFailed)
		resolve("external")
		permit.Authorization = common.Hash{2}
		approve(t, a, permit)
		check(run(later))
		originalStats, e := a.manager.Snapshot(0, nil)
		check(e)
		before, raw := backend.broadcasts, backend.raw
		delete(backend.receipts, first.Hash())
		delete(backend.receipts, occupant.Hash())
		head.Extra = []byte("fork")
		step(nonce)
		file := a.permit
		a.permit = ""
		check(run(nonce))
		if a.reported.Nonce == nil || *a.reported.Nonce != nonce {
			t.Fatal("lost lowest obligation")
		}
		a.permit = file
		head.Extra = []byte("first only")
		include(&first, types.ReceiptStatusFailed)
		step(gap)
		if err := run(gap); !errors.Is(err, txmanager.ErrBusy) || backend.broadcasts != before {
			t.Fatal("opened another round in the gap", err)
		}
		s, e := a.manager.Snapshot(0, nil)
		check(e)
		r, e := a.manager.Record(later)
		check(e)
		var original types.Transaction
		check(original.UnmarshalBinary(raw))
		if s.Pending != 1 || s.NextNonce != gap || s.ReservedWei != original.Cost().String() || !bytes.Equal(r.Versions[0].Raw, raw) {
			t.Fatal("lost later exposure", s)
		}
		if s.PendingAboveGap != later || !s.Oldest.Equal(r.Versions[0].Created) {
			t.Error("gap hid oldest liability", s.Oldest)
		}
		// Even a fresh permission must wait for the outstanding round.
		permit.Authorization = common.Hash{3}
		approve(t, a, permit)
		if err := run(gap); !errors.Is(err, txmanager.ErrBusy) || backend.broadcasts != before {
			t.Fatal("new authority bypassed the gap", err)
		}
		permit.Authorization = common.Hash{2}
		approve(t, a, permit)
		// The next task in the watch rotation cannot allocate the hole either.
		other := manifest
		other.EncodedLength++
		otherID, e := other.ID()
		check(e)
		a.Prepared = serveBatch(t, other)
		if err := a.process(ctx, Task{BatchID: otherID}, gap, nil); !errors.Is(err, txmanager.ErrBusy) || backend.broadcasts != before {
			t.Fatal("unrelated task filled the gap", err)
		}
		// Return to the exact block before testing a distinct inclusion.
		priorStats, e := a.manager.Snapshot(0, nil)
		check(e)
		head.Extra = nil
		include(&first, types.ReceiptStatusFailed)
		resolve("original")
		back, e := a.manager.Snapshot(0, nil)
		check(e)
		if back.Counters.Inclusion != priorStats.Counters.Inclusion || back.Counters.NetworkFeeWei.Cmp(&priorStats.Counters.NetworkFeeWei) != 0 || back.Counters.CanonicalFeeWei.Cmp(&originalStats.Counters.CanonicalFeeWei) != 0 {
			t.Error("same block counted twice", back.Counters, priorStats.Counters)
		}
		delete(backend.receipts, occupant.Hash())
		head.Extra = []byte("first only")
		include(&first, types.ReceiptStatusFailed)
		step(gap)
		head.Extra = []byte("both included")
		include(&first, types.ReceiptStatusFailed)
		resolve("reinclude")
		distinct, e := a.manager.Snapshot(0, nil)
		check(e)
		if distinct.Counters.Inclusion != back.Counters.Inclusion+2 {
			t.Error("distinct block was not counted", distinct.Counters)
		}
		op := txmanager.Operation{Action: txmanager.Replay, Apply: true, ID: "recover-later", Nonce: later, ExpectedHash: r.Versions[0].Hash}
		check(a.manager.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) }))
		if backend.broadcasts != before+1 || !bytes.Equal(backend.raw, raw) {
			t.Fatal("lost exact replay after closing the gap")
		}
	})
	t.Run("reinclude two failed rounds between polls", func(t *testing.T) {
		a, permit := newAccount(t)
		a.Prepared = servePrepared(t)
		task := Task{BatchID: id}
		head := &types.Header{Number: big.NewInt(11), GasLimit: header.GasLimit, ParentHash: header.Hash(), Difficulty: new(big.Int), BaseFee: big.NewInt(1)}
		a.view.Head, backend.head, backend.accept = head, head, true
		var failed []*types.Receipt
		defer func() {
			for _, receipt := range failed {
				delete(backend.receipts, receipt.TxHash)
			}
			backend.nonce, backend.head, backend.accept = hexutil.Uint64(nonce), nil, false
		}()
		reconcile := func(want uint64) {
			t.Helper()
			backend.nonce = hexutil.Uint64(want)
			if next, e := a.manager.Reconcile(ctx, txmanager.View{Block: head}); e != nil || next != want {
				t.Fatal("cursor", next, e)
			}
		}
		for i := range uint64(2) {
			permit.Authorization = common.Hash{byte(i + 1)}
			approve(t, a, permit)
			if e := a.process(ctx, task, nonce+i, nil); e != nil {
				t.Fatal(e)
			}
			r, e := a.manager.Record(nonce + i)
			if e != nil {
				t.Fatal(e)
			}
			h := r.Versions[0].Hash
			receipt := &types.Receipt{TxHash: h, Status: types.ReceiptStatusFailed, BlockNumber: head.Number, BlockHash: head.Hash(), Logs: []*types.Log{}, GasUsed: 21000, EffectiveGasPrice: big.NewInt(2), BlobGasUsed: 131072, BlobGasPrice: big.NewInt(1)}
			backend.receipts[h] = receipt
			failed = append(failed, receipt)
			reconcile(nonce + i + 1)
		}
		for _, receipt := range failed {
			delete(backend.receipts, receipt.TxHash)
		}
		head.Extra = []byte("alternate")
		reconcile(nonce)
		file := a.permit
		a.permit = ""
		if e := a.process(ctx, task, nonce, nil); e != nil || a.reported.Nonce == nil || *a.reported.Nonce != nonce {
			t.Fatal("did not restore first round", e)
		}
		head.Extra = nil
		for _, receipt := range failed {
			backend.receipts[receipt.TxHash] = receipt
		}
		reconcile(nonce + 2)
		a.permit = file
		before := backend.broadcasts
		approve(t, a, permit)
		if e := a.process(ctx, task, nonce+2, nil); e == nil || !strings.Contains(e.Error(), "renewed publication authority") || backend.broadcasts != before {
			t.Fatal("reused second authorization", e)
		}
		permit.Authorization = common.Hash{3}
		approve(t, a, permit)
		if e := a.process(ctx, task, nonce+2, nil); e != nil || backend.broadcasts != before+1 {
			t.Fatal("fresh authorization", e)
		}
	})
	testFailedRound := func(t *testing.T, finalizeFork bool) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		a, permit := newAccount(t)
		a.Prepared = servePrepared(t)
		task := Task{BatchID: id}
		permit.AllowRebroadcast = true
		approve(t, a, permit)
		backend.accept = true
		defer func() { backend.accept = false }()
		check(a.process(ctx, task, nonce, nil))
		first, err := a.manager.Record(nonce)
		check(err)
		old := first.Versions[0]
		before := backend.broadcasts

		// Keep the finalized checkpoint at 10 while replacing block 11.
		head := &types.Header{Number: big.NewInt(11), GasLimit: header.GasLimit, ParentHash: header.Hash(), Difficulty: new(big.Int), BaseFee: big.NewInt(1)}
		a.view.Head, backend.head = head, head
		backend.nonce++
		backend.receipts[old.Hash] = &types.Receipt{TxHash: old.Hash, Status: types.ReceiptStatusFailed, BlockNumber: head.Number, BlockHash: head.Hash(), Logs: []*types.Log{}, GasUsed: 21000, EffectiveGasPrice: big.NewInt(2), BlobGasUsed: 131072, BlobGasPrice: big.NewInt(1)}
		defer func() { delete(backend.receipts, old.Hash); backend.nonce = hexutil.Uint64(nonce); backend.head = nil }()
		next, err := a.manager.Reconcile(ctx, txmanager.View{Block: head})
		check(err)
		if next != nonce+1 {
			t.Fatal("failed receipt did not advance cursor", next)
		}
		if finalizeFork {
			// The peer carrier at 10 survives while the failed local
			// transaction at 11 disappears before the finalized read.
			defer func() { backend.head, backend.reorgAtFinal, backend.logs = head, nil, nil }()
			backend.logs = []types.Log{entry}
			backend.reorgAtFinal = types.CopyHeader(head)
			backend.reorgAtFinal.Extra = []byte("orphaned local receipt")
			err := a.process(ctx, task, next, nil)
			key, e := a.manager.NextTask("")
			if !errors.Is(err, errViewChanged) || e != nil || key != a.reported.key() || a.reported.Included == nil || a.reported.Included.TxHash != external.Hash() {
				t.Fatal("lost watch after local reorg", key, err, e)
			}
			return
		}
		permit.Authorization = common.Hash{2}
		approve(t, a, permit)
		a.archive = denyArchive
		if err := a.process(ctx, task, next, nil); !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal("retry did not stop at archive", err)
		}
		retry, err := a.manager.Record(next)
		check(err)
		failed := backend.receipts[old.Hash]
		t.Run("retirement requires canonical prior inclusion", func(t *testing.T) {
			branch := types.CopyHeader(head)
			branch.Extra = []byte("different occupant at prior nonce")
			backend.logs = []types.Log{entry}
			defer func() {
				backend.head, a.view.Head, backend.reorgAtPending, backend.logs = head, head, nil, nil
				backend.receipts[old.Hash] = failed
			}()
			op := txmanager.Operation{Action: txmanager.ActionReconcile, Nonce: next, RetireUnexposed: true, ExpectedHash: retry.Versions[0].Hash}
			apply := func(id string) error {
				op.ID, op.Apply = id, true
				return a.manager.Apply(op, common.Hash{}, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) })
			}
			before, err := a.manager.Task(a.task.key())
			if err != nil {
				t.Fatal(err)
			}
			delete(backend.receipts, old.Hash)
			backend.head, a.view.Head = branch, branch
			if err := a.preview(ctx, io.Discard, op, retry); err == nil || !strings.Contains(err.Error(), "reconcile") {
				t.Error("retirement preview missed displaced inclusion", err)
			}
			if err := apply("displaced-prior"); err == nil || !strings.Contains(err.Error(), "reconcile") {
				t.Fatal("retirement removed a reservation on stale history", err)
			}
			// The original history is restored, then changes during the
			// pending nonce lookup after the previous inclusion was checked.
			backend.head, a.view.Head, backend.receipts[old.Hash] = head, head, failed
			backend.reorgAtPending = branch
			if err := apply("reorg-at-pending"); !errors.Is(err, txmanager.ErrNewView) {
				t.Fatal("retired after pinned head changed", err)
			}
			after, err := a.manager.Task(a.task.key())
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("failed retirement detached the task", err)
			}
			snapshot, err := a.manager.Snapshot(0, nil)
			if err != nil || snapshot.NextNonce != next || snapshot.ReservedWei != retry.PendingExposure().OperatingTotalWei.String() || snapshot.Frozen != nil {
				t.Fatal("failed retirement changed account liability", err)
			}
		})
		// An external occupant consumes the second round. Sign a third
		// request, then retire it before the occupant is removed.
		occupant, e := types.SignNewTx(key, types.LatestSignerForChainID(chain), &types.DynamicFeeTx{ChainID: chain, Nonce: next, To: &sender, Gas: 21000, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2)})
		check(e)
		head.Extra = []byte("external occupant")
		failed.BlockHash = head.Hash()
		backend.nonce++
		backend.receipts[occupant.Hash()] = &types.Receipt{TxHash: occupant.Hash(), BlockNumber: head.Number, BlockHash: head.Hash(), Logs: []*types.Log{}, GasUsed: 21000, EffectiveGasPrice: big.NewInt(2)}
		defer func() { delete(backend.receipts, occupant.Hash()) }()
		block := types.NewBlockWithHeader(head).WithBody(types.Body{Transactions: []*types.Transaction{occupant}})
		check(a.manager.Close())
		a.manager, e = txmanager.Open(a.JournalRoot, domain, externalBlockChain{client, block, nonce}, signer)
		check(e)
		fork := txmanager.View{Block: head}
		if _, e = a.manager.Reconcile(ctx, fork); !errors.Is(e, txmanager.ErrUnknownNonce) {
			t.Fatal(e)
		}
		_, e = a.manager.Claim(txmanager.Operation{Action: txmanager.ActionReconcile, Apply: true, Nonce: next, ID: "external-retry"}, common.Hash{})
		check(e)
		_, e = a.manager.ResolveExternal(ctx, fork, next, func(txmanager.Record, common.Hash) error { return nil })
		check(e)
		permit.Authorization = common.Hash{3}
		approve(t, a, permit)
		a.archive = denyArchive
		if e = a.process(ctx, task, next+1, nil); !errors.Is(e, txmanager.ErrArchive) {
			t.Fatal("third round", e)
		}
		third, e := a.manager.Record(next + 1)
		check(e)
		carrier := entry
		carrier.BlockHash = head.Hash()
		peer := backend.receipts[external.Hash()]
		backend.logs = []types.Log{carrier}
		backend.receipts[external.Hash()] = &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: external.Hash(), BlockHash: head.Hash(), BlockNumber: head.Number, Logs: []*types.Log{&carrier}}
		defer func() { backend.receipts[external.Hash()] = peer; backend.logs = nil }()
		last := txmanager.Operation{Action: txmanager.ActionReconcile, Nonce: next + 1, Apply: true, ID: "retire-third", RetireUnexposed: true, ExpectedHash: third.Versions[0].Hash}
		check(a.manager.Apply(last, common.Hash{}, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, last) }))
		delete(backend.receipts, occupant.Hash())
		head.Extra = nil
		failed.BlockHash = head.Hash()
		backend.logs = nil
		delete(backend.receipts, external.Hash())
		backend.nonce--
		next, err = a.manager.Reconcile(ctx, fork)
		check(err)
		if next != nonce+1 {
			t.Fatal("did not restore second round", next)
		}
		// A temporary fork can move the observation back to the first
		// round. Restore the cursor before the next publisher poll.
		delete(backend.receipts, old.Hash)
		backend.nonce--
		head.Extra = []byte("temporary")
		rewound, err := a.manager.Reconcile(ctx, txmanager.View{Block: head})
		check(err)
		file := a.permit
		a.permit = ""
		check(a.process(ctx, task, rewound, nil))
		a.permit = file
		if a.reported.Nonce == nil || *a.reported.Nonce != nonce {
			t.Fatal("temporary fork did not restore the first round")
		}
		head.Extra = nil
		backend.nonce++
		backend.receipts[old.Hash] = failed
		next, err = a.manager.Reconcile(ctx, txmanager.View{Block: head})
		check(err)
		carrier.BlockHash = head.Hash()
		backend.logs = []types.Log{carrier}
		backend.receipts[external.Hash()] = &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: external.Hash(), BlockHash: head.Hash(), BlockNumber: head.Number, Logs: []*types.Log{&carrier}}
		op := txmanager.Operation{Action: txmanager.ActionReconcile, Nonce: next, Apply: true, ID: "retire-retry", RetireUnexposed: true, ExpectedHash: retry.Versions[0].Hash}
		preview := op
		preview.Apply, preview.ID = false, ""
		if err := a.preview(ctx, io.Discard, preview, retry); err != nil {
			t.Fatal("retirement preview after cursor recovery", err)
		}
		check(a.manager.Apply(op, common.Hash{}, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) }))
		check(a.manager.Close())
		a.manager, err = txmanager.Open(a.JournalRoot, domain, client, signer)
		check(err)
		a.archive = nil
		previous := publicationObservation{Network: view.Network, Target: view.SettlementTarget, BatchID: id, Publisher: sender}
		check(previous.load(a.manager))
		if previous.Nonce == nil || *previous.Nonce != nonce || previous.Authorization != intent.Authorization || !reflect.DeepEqual(previous.SignedVersions, []common.Hash{old.Hash}) {
			t.Error("retirement discarded the consumed round")
		}

		backend.logs = nil
		delete(backend.receipts, external.Hash())
		// Change the quote so the retired digest cannot mask authorization reuse.
		head.BaseFee = big.NewInt(2)
		failed.BlockHash = head.Hash()
		next, err = a.manager.Reconcile(ctx, fork)
		check(err)
		permit.Authorization = intent.Authorization
		approve(t, a, permit)
		if e := a.process(ctx, task, next, nil); e == nil || !strings.Contains(e.Error(), "renewed publication authority") || backend.broadcasts != before {
			t.Fatal("reused first authority after two retirements", e)
		}
		delete(backend.receipts, old.Hash)
		backend.nonce--
		head.Extra = []byte("alternate")
		next, err = a.manager.Reconcile(ctx, txmanager.View{Block: head})
		check(err)
		if next != nonce {
			t.Fatal("did not restore old nonce", next)
		}
		a.Prepared = ""
		permit.Authorization = intent.Authorization
		approve(t, a, permit)
		op = txmanager.Operation{Action: txmanager.Replay, Apply: true, ID: "replay-prior", Nonce: nonce, ExpectedHash: old.Hash}
		check(a.manager.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) }))
		if backend.broadcasts != before+1 || !bytes.Equal(backend.raw, old.Raw) || a.reported.Included != nil {
			t.Fatal("failed to restore original signed blob")
		}
	}
	// The finalized fork and the reversible branches require separate journals.
	t.Run("local inclusion reorg during finality check", func(t *testing.T) { testFailedRound(t, true) })
	t.Run("retire retry then orphan both carriers", func(t *testing.T) { testFailedRound(t, false) })
	t.Run("coverage on a different target", func(t *testing.T) {
		a, permit := newAccount(t)
		approve(t, a, permit)
		a.archive = denyArchive
		before := backend.broadcasts
		if _, err := a.submission().Submit(ctx, v, intent, build(2), false); !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal(err)
		}
		defer func() { backend.instance = common.Hash{}; backend.logs = nil }()
		a.view.Instance[0] ^= 1
		backend.instance = a.view.Instance
		backend.logs = nil
		a.TaskDirectory = t.TempDir()
		monitor, err := telemetry.StartWorker("", filepath.Join(a.JournalRoot, "status.json"), "publisher")
		if err != nil {
			t.Fatal(err)
		}
		defer monitor.Close()
		watched := publicationObservation{BatchID: id, Publisher: sender, Network: view.Network, Target: a.view.SettlementTarget, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: hashes}
		if err := watched.saveTracked(a.manager, true); err != nil {
			t.Fatal(err)
		}
		var after string
		if err := a.round(ctx, nil, &after, monitor); !errors.Is(err, txmanager.ErrBusy) || backend.broadcasts != before {
			t.Fatal("uncovered target attempted to spend", err)
		}
		if key, err := a.manager.NextTask(""); err != nil || key != watched.key() {
			t.Fatal("uncovered position dropped from watch", key, err)
		}
		// Observe deadlines at the outgoing RPC boundary without delaying
		// the provider or depending on scheduler timing.
		var carrierDeadline, finalDeadline time.Time
		transport := rpcTransport(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			_ = req.Body.Close()
			req.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte("eth_getTransactionReceipt")) {
				carrierDeadline, _ = req.Context().Deadline()
			}
			if bytes.Contains(body, []byte(`"finalized"`)) {
				finalDeadline, _ = req.Context().Deadline()
			}
			res := httptest.NewRecorder()
			server.ServeHTTP(res, req)
			return res.Result(), nil
		})
		conn, err := rpc.DialOptions(ctx, "http://publisher.test", rpc.WithHTTPClient(&http.Client{Transport: transport}))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		a.client = ethclient.NewClient(conn)
		if err := a.manager.Close(); err != nil {
			t.Fatal(err)
		}
		a.manager, err = txmanager.Open(a.JournalRoot, domain, a.client, signer)
		if err != nil {
			t.Fatal(err)
		}
		backend.logs = []types.Log{entry}
		if err := a.round(ctx, nil, &after, monitor); !errors.Is(err, txmanager.ErrBusy) {
			t.Fatal("missing cross-target send restriction", err)
		}
		if carrierDeadline.IsZero() || !finalDeadline.After(carrierDeadline) {
			t.Fatal("carrier and finality need independent bounded RPC windows", carrierDeadline, finalDeadline)
		}
		if err := watched.load(a.manager); err != nil || watched.Included == nil || watched.Included.TxHash != external.Hash() || watched.Nonce != nil || backend.broadcasts != before {
			t.Fatal("missing independent coverage or borrowed occupation", err)
		}
		if key, err := a.manager.NextTask(""); err != nil || key != "" {
			t.Fatal("finalized peer coverage still watched", key, err)
		}
	})
	t.Run("tightened limits after archive failure", func(t *testing.T) {
		a, permit := newAccount(t)
		approve(t, a, permit)
		a.archive = denyArchive
		if err := a.task.save(a.manager); err != nil {
			t.Fatal(err)
		}
		before := backend.broadcasts
		if _, err := a.submission().Submit(ctx, v, intent, build(2), false); !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal(err)
		}
		for _, limit := range []string{"gas", "fee", "tip", "blob"} {
			p := permit
			switch limit {
			case "gas":
				p.GasLimit--
			case "fee":
				p.FeeCapWei = big.NewInt(1)
			case "tip":
				p.TipCapWei = big.NewInt(1)
			case "blob":
				p.BlobFeeCapWei = big.NewInt(1)
			}
			approve(t, a, p)
			err := a.process(ctx, Task{BatchID: id}, nonce, nil)
			if txmanager.Reason(err) != "fee_cap" || backend.broadcasts != before {
				t.Errorf("%s limit did not block recovery with fee_cap: %v", limit, err)
			}
		}
	})
	t.Run("fee block after archive failure", func(t *testing.T) {
		a, permit := newAccount(t)
		approve(t, a, permit)
		a.archive = denyArchive
		if err := a.task.save(a.manager); err != nil {
			t.Fatal(err)
		}
		if _, err := a.submission().Submit(ctx, v, intent, build(2), false); !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal(err)
		}
		defer func() { backend.head, backend.blobBase = nil, 0 }()
		backend.blobBase = 3
		checkRoundStatus(t, a, "fee_cap")
		permit.AllowAutoReplace = true
		approve(t, a, permit)
		a.manager.Policy.BumpCooldown = time.Hour
		checkRoundStatus(t, a, "") // A replacement is possible after cooldown.
		backend.blobBase = 1
		backend.head = &types.Header{ParentHash: header.Hash(), Number: big.NewInt(11), GasLimit: header.GasLimit, Difficulty: new(big.Int), BaseFee: big.NewInt(3)}
		a.manager.Policy.MaxAutoReplacements = 0
		checkRoundStatus(t, a, "fee_cap")
		r, err := a.manager.Record(nonce)
		if err != nil || r.HasBroadcastAttempt() || len(r.Versions) != 1 || len(r.Versions[0].Raw) == 0 {
			t.Fatal("fee wait changed the unbroadcast signature", err)
		}
	})
	t.Run("fee rise before first broadcast", func(t *testing.T) {
		a, permit := newAccount(t)
		a.Prepared = servePrepared(t)
		permit.AllowAutoReplace = true
		approve(t, a, permit)
		a.manager.Policy.BumpCooldown = 0
		before := backend.broadcasts
		backend.accept = true
		defer func() { backend.head = nil; backend.blobBase = 0; backend.accept = false }()
		a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
			backend.head = &types.Header{ParentHash: header.Hash(), Number: big.NewInt(11), GasLimit: header.GasLimit, Difficulty: new(big.Int), BaseFee: big.NewInt(4)}
			backend.blobBase = 3
			return txmanager.View{Block: backend.head}, nil
		}
		task := Task{BatchID: id}
		if err := a.process(ctx, task, nonce, nil); !errors.Is(err, txmanager.ErrFeeCap) || !errors.Is(err, errViewChanged) || backend.broadcasts != before {
			t.Fatal("expected replanning before initial broadcast", err)
		}
		original, err := a.manager.Record(nonce)
		if err != nil || len(original.Versions) != 1 || len(original.Versions[0].Raw) == 0 || original.HasBroadcastAttempt() {
			t.Fatal("missing unbroadcast version", err)
		}
		a.view.Head = backend.head
		a.Prepared = ""
		permit.MaxNetworkFeeWei = original.PendingExposure().OperatingTotalWei
		approve(t, a, permit)
		if err := a.process(ctx, task, nonce, nil); !errors.Is(err, txmanager.ErrBudget) || backend.broadcasts != before {
			t.Fatal("over-budget initial replacement", err)
		}
		permit.MaxNetworkFeeWei = permit.CumulativeBudgetWei
		approve(t, a, permit)
		if err := a.process(ctx, task, nonce, nil); err != nil {
			t.Fatal(err)
		}
		r, err := a.manager.Record(nonce)
		if err != nil || len(r.Versions) != 2 || r.AutoReplacements != 1 || !bytes.Equal(r.Versions[0].Raw, original.Versions[0].Raw) || r.Versions[0].Attempts != 0 || r.Versions[1].Attempts != 1 || !bytes.Equal(backend.raw, r.Versions[1].Raw) || backend.broadcasts != before+1 {
			t.Fatal("did not preserve and replace unbroadcast signature", err)
		}
	})
	t.Run("competing coverage during archive", func(t *testing.T) {
		a, permit := newAccount(t)
		a.Prepared = servePrepared(t)
		approve(t, a, permit)
		monitor, err := telemetry.StartWorker("", filepath.Join(a.JournalRoot, "status.json"), "publisher")
		if err != nil {
			t.Fatal(err)
		}
		defer monitor.Close()
		peer := backend.receipts[external.Hash()]
		defer func() { backend.head = nil; backend.logs = nil; backend.receipts[external.Hash()] = peer }()
		before := backend.broadcasts
		a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
			head := &types.Header{ParentHash: header.Hash(), Number: big.NewInt(11), GasLimit: header.GasLimit, Difficulty: new(big.Int), BaseFee: big.NewInt(1)}
			backend.head = head
			log := entry
			log.BlockHash = head.Hash()
			backend.logs = []types.Log{log}
			backend.receipts[external.Hash()] = &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: external.Hash(), BlockHash: head.Hash(), BlockNumber: head.Number, Logs: []*types.Log{&log}}
			return txmanager.View{Block: head}, nil
		}
		var result bytes.Buffer
		cycle, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := a.poll(cycle, &result, &Task{BatchID: id}, monitor); err != nil {
			t.Fatal(err)
		}
		var got publicationResult
		if err := json.Unmarshal(result.Bytes(), &got); err != nil || len(got.Carriers) != 1 || got.Carriers[0].TxHash != external.Hash() || !got.AccountPending || backend.broadcasts != before {
			t.Fatal("expected peer coverage with unexposed local liability", result.String(), err)
		}
	})
	t.Run("maximum batch recovery across head advance", func(t *testing.T) {
		a, permit := newAccount(t)
		approve(t, a, permit)
		if err := a.manager.Close(); err != nil {
			t.Fatal(err)
		}
		endpoint := httptest.NewServer(server)
		defer endpoint.Close()
		a.RPC, a.KeystoreFile, a.PasswordFile = endpoint.URL, keyfile, password
		if err := a.open(ctx, false); err != nil {
			t.Fatal(err)
		}
		defer a.client.Close()
		batch := manifest
		batch.EncodedLength = da.MaxBatchBytes
		ordered := make([]common.Hash, da.MaxBatchBlobs)
		for i := range ordered {
			ordered[i] = hashes[0]
		}
		batch.BlobHashesRoot = da.BlobHashRoot(ordered)
		batchID, err := batch.ID()
		if err != nil {
			t.Fatal(err)
		}
		proof, err := da.BlobGroupProof(ordered, 0)
		if err != nil {
			t.Fatal(err)
		}
		data, err := contract.Pack(publishDAMethod, batch.Packed(), uint32(0), proof)
		if err != nil {
			t.Fatal(err)
		}
		sc := types.NewBlobTxSidecar(types.BlobSidecarVersion0, slices.Repeat(sidecar.Blobs, 6), slices.Repeat(sidecar.Commitments, 6), nil)
		if err = sc.ToV1(); err != nil {
			t.Fatal(err)
		}
		tx := types.NewTx(&types.BlobTx{ChainID: uint256.MustFromBig(chain), Nonce: nonce, Data: data, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(2), Gas: 400000, To: to, BlobFeeCap: uint256.NewInt(2), BlobHashes: ordered[:6], Sidecar: sc})
		a.task.BatchID = batchID
		a.task.bindIndex(batch, ordered, time.Now())
		pub := *intent.Publication
		pub.BatchID = batchID
		pub.VersionedHashes = ordered[:6]
		request := intent
		request.Publication = &pub
		before := backend.broadcasts
		hash, err := a.submission().Submit(ctx, v, request, tx, false)
		if !errors.Is(err, txmanager.ErrArchive) || hash == (common.Hash{}) {
			t.Fatal("missing signed version", err)
		}

		// The archive contains the entire Batch. Prepared accepts but never replies.
		t.Setenv("AWS_ACCESS_KEY_ID", "test")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
		t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
		var preparedReads, manifests atomic.Int32
		prepared := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			preparedReads.Add(1)
			<-r.Context().Done()
		}))
		defer prepared.Close()
		a.Prepared = prepared.URL
		rawManifest, err := batch.ABIEncode()
		if err != nil {
			t.Fatal(err)
		}
		var missing atomic.Bool
		missing.Store(true)
		// Require two concurrent reads without depending on machine speed.
		var arrivals atomic.Int32
		both := make(chan struct{})
		storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if missing.Load() && (strings.HasSuffix(r.URL.Path, "/blobs/6") || strings.HasSuffix(r.URL.Path, "/blobs/7")) {
				if arrivals.Add(1) == 2 {
					close(both)
				}
				select {
				case <-both:
				case <-r.Context().Done():
					return
				}
			}
			switch {
			case r.Method == http.MethodPut:
				if strings.Contains(r.URL.Path, "/blobs/") {
					t.Errorf("unexpected rewrite of archived Blob %s", r.URL.Path)
				}
				w.WriteHeader(http.StatusPreconditionFailed)
			case strings.HasSuffix(r.URL.Path, "/manifest.abi"):
				manifests.Add(1)
				_, _ = w.Write(rawManifest)
			case missing.Load() && strings.HasSuffix(r.URL.Path, "/blobs/6"):
				http.NotFound(w, r)
			default:
				_, _ = w.Write(blob[:])
			}
		}))
		defer storage.Close()
		target, err := json.Marshal(dastore.Target{Bucket: "archive", Region: "us-east-1", Endpoint: storage.URL})
		if err != nil {
			t.Fatal(err)
		}
		a.ArchiveConfig = filepath.Join(a.JournalRoot, "archive.json")
		if err := os.WriteFile(a.ArchiveConfig, target, 0600); err != nil {
			t.Fatal(err)
		}
		a.manager.Policy.RPCTimeout = 100 * time.Millisecond
		cycle, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, err = a.submission().Submit(cycle, v, request, tx, false); !errors.Is(err, txmanager.ErrArchive) || !errors.Is(err, context.DeadlineExceeded) || cycle.Err() != nil || backend.broadcasts != before {
			t.Fatal("missing Blob should time out independently of the cycle", err, cycle.Err())
		}
		missing.Store(false)
		backend.accept = true
		defer func() { backend.head = nil; backend.accept = false }()
		latest := view
		latest.Head = &types.Header{ParentHash: header.Hash(), Number: big.NewInt(11), GasLimit: header.GasLimit, Difficulty: new(big.Int), BaseFee: big.NewInt(2)}
		a.readView = func(context.Context) (settlementView, error) {
			if manifests.Load() == 0 {
				return view, nil
			}
			if manifests.Load() != 1 {
				t.Fatal("unverified archive")
			}
			backend.head = latest.Head
			return latest, nil
		}
		recovery, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if got, err := a.submission().Submit(recovery, v, request, tx, false); err != nil || got != hash || backend.broadcasts != before+1 || preparedReads.Load() != 1 {
			t.Fatal("signed recovery at the new head", got, err, backend.broadcasts, preparedReads.Load())
		}
		r, err := a.manager.Record(nonce)
		if err != nil || len(r.Versions) != 1 || r.Versions[0].SigningAttempts != 1 || !bytes.Equal(r.Versions[0].Raw, backend.raw) {
			t.Fatal("changed signed publication", err)
		}
	})
	t.Run("automatic blob replacement exceeds spending limits", func(t *testing.T) {
		a, permit := newAccount(t)
		a.Prepared = servePrepared(t)
		permit.AllowRebroadcast, permit.AllowAutoReplace = true, true
		approve(t, a, permit)
		backend.accept = true
		defer func() { backend.accept = false }()
		p := &a.manager.Policy
		p.Backoff, p.StaleAfter, p.BumpCooldown = 0, 0, 0
		task := Task{BatchID: id}
		send := func() error {
			if _, e := a.manager.Reconcile(ctx, v); e != nil {
				return e
			}
			return a.process(ctx, task, nonce, nil)
		}
		if err := send(); err != nil {
			t.Fatal(err)
		}
		before, raw := backend.broadcasts, backend.raw
		var signed types.Transaction
		if err := signed.UnmarshalBinary(raw); err != nil {
			t.Fatal(err)
		}
		// A replay also has to fit. Neither path can spend one wei more.
		permit.MaxNetworkFeeWei = new(big.Int).Sub(signed.Cost(), big.NewInt(1))
		approve(t, a, permit)
		if err := send(); !errors.Is(err, txmanager.ErrBudget) || backend.broadcasts != before {
			t.Fatal("over-budget replay", err)
		}
		defer func() { backend.balance = 0 }()
		for i, tc := range []struct {
			name                string
			network, cumulative *big.Int
			balance             hexutil.Uint64
		}{
			{"network", signed.Cost(), permit.FeeCapWei, 0},
			{"cumulative", permit.FeeCapWei, signed.Cost(), 0},
			{"balance", permit.FeeCapWei, permit.FeeCapWei, hexutil.Uint64(signed.Cost().Uint64())},
		} {
			permit.MaxNetworkFeeWei, permit.CumulativeBudgetWei = tc.network, tc.cumulative
			backend.balance = tc.balance
			approve(t, a, permit)
			if err := send(); err != nil || backend.broadcasts != before+i+1 || !bytes.Equal(raw, backend.raw) {
				t.Fatal(tc.name, err)
			}
		}
		r, err := a.manager.Record(nonce)
		if err != nil || r.AutoReplacements != 0 || len(r.Versions) != 1 || r.Versions[0].SigningAttempts != 1 {
			t.Fatal("unexpected replacement", err)
		}
	})
	t.Run("capped automatic blob replacement", func(t *testing.T) {
		a, permit := newAccount(t)
		a.Prepared = servePrepared(t)
		permit.AllowRebroadcast, permit.AllowAutoReplace = true, true
		permit.BlobFeeCapWei = big.NewInt(2)
		approve(t, a, permit)
		backend.accept = true
		defer func() { backend.accept = false }()
		p := &a.manager.Policy
		p.Backoff, p.StaleAfter, p.BumpCooldown = 0, 0, 0
		task := Task{BatchID: id}
		if err := a.process(ctx, task, nonce, nil); err != nil {
			t.Fatal(err)
		}
		before, raw := backend.broadcasts, backend.raw
		if _, err := a.manager.Reconcile(ctx, v); err != nil {
			t.Fatal(err)
		}
		// A detached observation cannot borrow a journal entry for another
		// commitment. With the original commitment it can recover offline.
		detached := publicationObservation{Network: view.Network, Target: view.SettlementTarget, Publisher: sender, BatchID: id, Manifest: manifest, BatchBlobCount: len(hashes), BatchHashes: []common.Hash{{9}}}
		a.task = &detached
		if _, err := (&positionCheck{a.reader(), &detached, primary}).loadPosition(nonce, nil); err != nil || detached.Nonce != nil {
			t.Fatal("adopted an unrelated commitment", err)
		}
		detached.BatchHashes = hashes
		if err := detached.save(a.manager); err != nil {
			t.Fatal(err)
		}
		record, err := a.manager.Record(nonce)
		if err != nil {
			t.Fatal(err)
		}
		op := txmanager.Operation{Action: txmanager.Replace, Nonce: nonce, ExpectedHash: record.Versions[0].Hash}
		if err = a.preview(ctx, io.Discard, op, record); !errors.Is(err, txmanager.ErrFeeCap) {
			t.Fatal("manual replacement changed into replay", err)
		}
		backend.revoked = true
		if err := a.process(ctx, task, nonce, nil); err == nil || !strings.Contains(err.Error(), "publisher authorization revoked") || backend.broadcasts != before {
			t.Fatal("replay bypassed simulation", err)
		}
		backend.revoked = false
		a.Prepared = ""
		for _, tc := range []struct {
			name string
			base int64
			blob hexutil.Uint64
		}{
			{"execution", 4, 1}, {"blob", 1, 3},
		} {
			t.Run(tc.name+" fee rises during archive", func(t *testing.T) {
				defer func() { backend.head = nil; backend.blobBase = 0; a.archive = nil }()
				a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
					backend.head = &types.Header{ParentHash: header.Hash(), Number: big.NewInt(11), GasLimit: header.GasLimit, Difficulty: new(big.Int), BaseFee: big.NewInt(tc.base)}
					backend.blobBase = tc.blob
					return txmanager.View{Block: backend.head}, nil
				}
				if err := a.process(ctx, task, nonce, nil); !errors.Is(err, txmanager.ErrFeeCap) || backend.broadcasts != before {
					t.Fatal("replayed above signed fee cap", err, backend.broadcasts)
				}
			})
		}
		t.Run("transaction returns to pool during archive", func(t *testing.T) {
			defer func() { backend.pending = nil; a.archive = nil }()
			a.archive = func(action *publicationAction, _ context.Context, tx *types.Transaction) (txmanager.View, error) {
				backend.pending = tx
				return v, nil
			}
			if err := a.process(ctx, task, nonce, nil); err != nil {
				t.Fatal(err)
			}
			r, err := a.manager.Record(nonce)
			if err != nil || backend.pending == nil || backend.broadcasts != before || r.Versions[0].Attempts != 1 || r.Versions[0].LastSeen.IsZero() || !r.Versions[0].UnseenSince.IsZero() {
				t.Fatal("pending version lost or rebroadcast", err)
			}
		})
		if _, err := a.manager.Reconcile(ctx, v); err != nil {
			t.Fatal(err)
		}
		// The transaction disappeared again. Lose the first replay response.
		backend.accept = false
		if err := a.process(ctx, task, nonce, nil); err == nil || backend.broadcasts != before+1 || !bytes.Equal(raw, backend.raw) {
			t.Fatal("expected lost response for the first exact replay", err)
		}
		if _, err := a.manager.Reconcile(ctx, v); err != nil {
			t.Fatal(err)
		}
		backend.accept = true
		if err := a.process(ctx, task, nonce, nil); err != nil {
			t.Fatal("capped replacement blocked replay after response loss", err)
		}
		r, err := a.manager.Record(nonce)
		if err != nil || backend.broadcasts != before+2 || !bytes.Equal(raw, backend.raw) || r.AutoReplacements != 0 || len(r.Versions) != 1 || r.Versions[0].SigningAttempts != 1 || r.Versions[0].Attempts != 3 {
			t.Fatal("expected two exact replays without signing", err)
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
	data, err := event.Inputs.NonIndexed().Pack(uint32(0))
	if err != nil {
		t.Fatal(err)
	}
	backend := &versionReceiptRPC{external: carrier, logLimit: 2}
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
	backend.head = types.CopyHeader(head)
	backend.head.Number = big.NewInt(17)
	a := publicationRound{account: &account{client: client, Prepared: prepared.URL}, view: settlementView{Head: backend.head, FromBlock: 8}}
	err = a.reader().observe(t.Context(), &observation)
	if err != nil || observation.Included == nil || observation.Included.TxHash != carrier.Hash() {
		t.Fatalf("expected existing carrier without signing: %v, %+v", err, observation.Included)
	}
	calls := backend.logCalls
	if calls < 2 {
		t.Fatal("carrier behind first log page not searched")
	}
	if err = a.reader().observe(t.Context(), &observation); err != nil || backend.logCalls != calls || observation.Included == nil {
		t.Fatal("rescanned known carrier", err, backend.logCalls)
	}
	t.Run("overlapping peer carriers", func(t *testing.T) {
		defer func() { backend.fail, backend.logs = common.Hash{}, []types.Log{log} }()
		unavailable := log
		unavailable.TxHash = common.Hash{41}
		backend.fail = unavailable.TxHash
		backend.logs = []types.Log{unavailable, log}
		fresh := observation
		fresh.Included = nil
		if err := a.reader().observe(t.Context(), &fresh); err != nil || fresh.Included == nil || fresh.Included.TxHash != carrier.Hash() {
			t.Fatal("first lookup hid complete peer evidence", err)
		}
		backend.logs = []types.Log{unavailable}
		fresh.Included = nil
		if err := a.reader().observe(t.Context(), &fresh); err == nil || !strings.Contains(err.Error(), "incomplete lookup") || fresh.Included != nil {
			t.Fatal("lost peer lookup failure", err)
		}
	})
	t.Run("slow local miss before logs", func(t *testing.T) {
		position := observation
		position.Included = nil
		position.SignedVersions = []common.Hash{{45}}
		var misses, pages atomic.Int32
		var slowPeer atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Error(err)
				return
			}
			var delay time.Duration
			switch {
			case bytes.Contains(body, []byte("eth_getTransactionReceipt")) && bytes.Contains(body, []byte(common.Hash{45}.Hex())):
				misses.Add(1)
				delay = 650 * time.Millisecond
			case bytes.Contains(body, []byte("eth_getLogs")):
				pages.Add(1)
				delay = 550 * time.Millisecond
			case slowPeer.Load() && bytes.Contains(body, []byte("eth_getTransactionReceipt")):
				delay = 650 * time.Millisecond
			}
			if delay > 0 {
				select {
				case <-req.Context().Done():
					return
				case <-time.After(delay):
				}
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			rpcServer.ServeHTTP(w, req)
		}))
		defer server.Close()
		worker := a
		worker.view.Head = head
		worker.view.FromBlock = head.Number.Uint64()
		client, err := ethclient.DialContext(t.Context(), server.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		worker.client = client
		observe := func() error {
			ctx, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			return worker.reader().observe(ctx, &position)
		}
		if err := observe(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("missing log timeout", err)
		}
		raw, err := json.Marshal(position)
		if err != nil {
			t.Fatal(err)
		}
		position = publicationObservation{}
		if err = json.Unmarshal(raw, &position); err != nil {
			t.Fatal(err)
		}
		if err := observe(); err != nil || position.Included == nil || position.Included.TxHash != carrier.Hash() || misses.Load() != 1 {
			t.Fatal("local miss starved logs", misses.Load(), err)
		}
		// Reverse the order. Re-fetching the log page before each slow
		// peer receipt would leave it less than half of every round.
		slowPeer.Store(true)
		position = observation
		position.Included = nil
		if err := observe(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("missing peer timeout", err)
		}
		before := pages.Load()
		if err := observe(); err != nil || position.Included == nil || position.Included.TxHash != carrier.Hash() || pages.Load() != before {
			t.Fatal("log page starved peer", err)
		}

	})
	t.Run("stalled peer receipt", func(t *testing.T) {
		stalled := log
		stalled.TxHash = common.Hash{42}
		backend.logs = []types.Log{stalled, log}
		defer func() { backend.logs = []types.Log{log} }()
		var attempts atomic.Int32
		var slow atomic.Bool
		interrupted, cancel := context.WithCancel(t.Context())
		defer cancel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Error(err)
				return
			}
			if bytes.Contains(body, []byte("eth_getTransactionReceipt")) && bytes.Contains(body, []byte(stalled.TxHash.Hex())) {
				if attempts.Add(1) == 1 {
					cancel() // End the first round during this candidate.
				}
				<-req.Context().Done()
				return
			}
			if slow.Load() && bytes.Contains(body, []byte("eth_getTransactionReceipt")) && bytes.Contains(body, []byte(carrier.Hash().Hex())) {
				select {
				case <-req.Context().Done():
					return
				case <-time.After(650 * time.Millisecond):
				}
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			rpcServer.ServeHTTP(w, req)
		}))
		defer server.Close()
		worker := a
		client, err := ethclient.DialContext(t.Context(), server.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		worker.client = client
		fresh := observation
		fresh.Included = nil
		if err := worker.reader().observe(interrupted, &fresh); !errors.Is(err, context.Canceled) || attempts.Load() != 1 {
			t.Fatal("missing interruption", err)
		}
		raw, err := json.Marshal(fresh)
		if err != nil {
			t.Fatal(err)
		}
		var restored publicationObservation
		if err := json.Unmarshal(raw, &restored); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name     string
			position publicationObservation
			want     int32
		}{{"resume within page", restored, 0}, {"independent timeout", observation, 1}} {
			t.Run(tc.name, func(t *testing.T) {
				before := attempts.Load()
				tc.position.Included = nil
				ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
				defer stop()
				if err := worker.reader().observe(ctx, &tc.position); err != nil || tc.position.Included == nil || tc.position.Included.TxHash != carrier.Hash() || attempts.Load()-before != tc.want {
					t.Fatal("stalled candidate blocked peer", attempts.Load(), err)
				}
			})
		}
		for _, local := range []bool{false, true} {
			t.Run(fmt.Sprintf("slow proof after stalled local=%t", local), func(t *testing.T) {
				slow.Store(true)
				position := observation
				position.Included = nil
				if local {
					position.SignedVersions = []common.Hash{stalled.TxHash}
					backend.logs = []types.Log{log}
				}
				for range 3 {
					ctx, stop := context.WithTimeout(t.Context(), time.Second)
					err := worker.reader().observe(ctx, &position)
					stop()
					if err == nil && position.Included != nil && position.Included.TxHash == carrier.Hash() {
						return
					}
					raw, err := json.Marshal(position)
					if err != nil {
						t.Fatal(err)
					}
					position = publicationObservation{}
					if err := json.Unmarshal(raw, &position); err != nil {
						t.Fatal(err)
					}
				}
				t.Fatal("valid carrier never received a full round")
			})
		}
	})
	// A reorg removes the carrier even if the bitmap stays set.
	backend.receipts[carrier.Hash()].BlockHash = common.Hash{99}
	if err = a.reader().observe(t.Context(), &observation); err == nil || backend.logCalls == calls {
		t.Fatal("stale carrier accepted", err)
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
		Network, GenesisHash, Instance, ProxyCodeHash common.Hash
		Address                                       common.Address
		Execution                                     string
	}](path)
	if err != nil {
		t.Fatal(err)
	}
	view := settlementView{Network: route.Network, Chain: params.AllDevChainProtocolChanges}
	view.Address, view.ChainID, view.GenesisHash = route.Address, "754157", route.GenesisHash
	view.Instance, view.ProxyCodeHash = route.Instance, route.ProxyCodeHash
	cfg, err := jsonfile.Strict[Configuration](os.Getenv("METIS_DA_ANVIL_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Prepared = os.Getenv("METIS_DA_ANVIL_PREPARED")
	cfg.ArchiveConfig = os.Getenv("METIS_DA_ARCHIVE_CONFIG")
	a := publicationRound{account: &account{Configuration: cfg, permit: os.Getenv("METIS_DA_ANVIL_PERMISSION")}, view: view}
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
	request := Task{BatchID: id}
	group := os.Getenv("METIS_DA_ANVIL_GROUP")
	if group == "all" {
		request.All = true
	} else {
		n, e := strconv.ParseUint(group, 10, 32)
		if e != nil || n >= da.MaxGroups {
			t.Fatalf("invalid group %q", group)
		}
		request.GroupIndex = uint32(n)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if os.Getenv("METIS_DA_ANVIL_MEASURE") == "" {
		if err = a.run(ctx, os.Stdout, &request); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err = a.open(ctx, false); err != nil {
		t.Fatal(err)
	}
	defer a.close()
	monitor, err := telemetry.StartWorker("", a.StatusFile, "publisher")
	if err != nil {
		t.Fatal(err)
	}
	defer monitor.Close()
	var archive time.Duration
	a.archive = func(action *publicationAction, ctx context.Context, tx *types.Transaction) (txmanager.View, error) {
		start := time.Now()
		defer func() { archive += time.Since(start) }()
		return action.archiveAndResample(ctx, tx)
	}
	start := time.Now()
	if err = a.poll(ctx, io.Discard, &request, monitor); err != nil {
		t.Fatal(err)
	}
	wall := time.Since(start)
	var signs uint64
	for i, c := range a.result.Carriers {
		r, err := a.manager.Record(uint64(i))
		if err != nil || r.Included == nil || r.Included.Hash != c.TxHash {
			t.Fatal("missing local charge", err)
		}
		for _, version := range r.Versions {
			signs += version.SigningAttempts
		}
	}
	var disk int64
	if err = filepath.Walk(a.Domain.Directory(a.JournalRoot), func(_ string, info os.FileInfo, e error) error {
		if e == nil && info.Mode().IsRegular() {
			disk += info.Size()
		}
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if err = json.NewEncoder(os.Stdout).Encode(struct {
		*publicationResult
		SigningAttempts                            uint64
		WallMS, ArchiveAndResampleMS, JournalBytes int64
	}{a.result, signs, wall.Milliseconds(), archive.Milliseconds(), disk}); err != nil {
		t.Fatal(err)
	}
}
