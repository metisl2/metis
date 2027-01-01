// Command benchcoverage measures development settlement on an isolated Anvil chain.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"

	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/prover"
)

var (
	ctx       = context.Background()
	rpcClient *rpc.Client
	el        *ethclient.Client
	key       *ecdsa.PrivateKey
	chain     *big.Int
	from      common.Address
)

type artifact struct {
	ABI  abi.ABI
	Code struct{ Object hexutil.Bytes }
}

func get(err error) {
	if err != nil {
		panic(err)
	}
}
func pack(a abi.ABI, method string, args ...any) []byte {
	b, e := a.Pack(method, args...)
	get(e)
	return b
}
func h(n uint64) common.Hash { return common.BigToHash(new(big.Int).SetUint64(n)) }
func load(root, name string) artifact {
	var raw struct {
		ABI      json.RawMessage
		Bytecode struct{ Object hexutil.Bytes }
	}
	suffix := ".json"
	if name == "TransparentUpgradeableProxy" {
		root = "contracts/out"
		suffix = ".default.json"
	}
	dir, e := os.OpenRoot(root)
	get(e)
	defer func() { get(dir.Close()) }()
	b, e := dir.ReadFile(filepath.Join(name+".sol", name+suffix))
	get(e)
	get(json.Unmarshal(b, &raw))
	a, e := abi.JSON(strings.NewReader(string(raw.ABI)))
	get(e)
	return artifact{a, raw.Bytecode}
}
func send(to *common.Address, data []byte, blob *types.BlobTxSidecar) *types.Receipt {
	n, e := el.NonceAt(ctx, from, nil)
	get(e)
	var tx types.TxData
	if blob == nil {
		gas := uint64(15_500_000)
		if to == nil {
			gas = 40_000_000
		}
		tx = &types.DynamicFeeTx{ChainID: chain, Nonce: n, To: to, Gas: gas, GasFeeCap: big.NewInt(3e9), GasTipCap: big.NewInt(1e9), Data: data}
	} else {
		tx = &types.BlobTx{ChainID: uint256.MustFromBig(chain), Nonce: n, To: *to, Gas: 1_500_000, GasFeeCap: uint256.NewInt(3e9), GasTipCap: uint256.NewInt(1e9), BlobFeeCap: uint256.NewInt(3e9), Value: new(uint256.Int), Data: data, BlobHashes: blob.BlobHashes(), Sidecar: blob}
	}
	signed, e := types.SignNewTx(key, types.LatestSignerForChainID(chain), tx)
	get(e)
	get(el.SendTransaction(ctx, signed))
	for {
		r, e := el.TransactionReceipt(ctx, signed.Hash())
		if e == nil {
			if r.Status != 1 {
				panic(fmt.Sprintf("reverted: %s %x", signed.Hash(), data[:4]))
			}
			return r
		}
		if !errors.Is(e, ethereum.NotFound) {
			panic(e)
		}
		select {
		case <-ctx.Done():
			panic(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}
func deploy(a artifact, args ...any) common.Address {
	return send(nil, append(a.Code.Object, pack(a.ABI, "", args...)...), nil).ContractAddress
}

type anchor struct{ ConsensusBlockID, ConsensusStateRoot, ExecutionBlockHash, ExecutionStateRoot common.Hash }
type outbox struct {
	Present        bool
	Identity, Root common.Hash
	Count          uint64
}
type state struct {
	ConsensusHeight                        uint64
	ConsensusBlockID, ConsensusStateRoot   common.Hash
	ExecutionHeight                        uint64
	ExecutionBlockHash, ExecutionStateRoot common.Hash
	Outbox                                 outbox
}
type deployment struct {
	contract, fixture                                 abi.ABI
	address, verifier                                 common.Address
	network, instance, proofConfig, historyID, prefix common.Hash
	plan                                              protocol.Schedule
	parent                                            state
	registration                                      *types.Receipt
}

// Only seed Anvil's EIP-4788 observation. The actual Registry authenticates
// the captured Gloas branch, registers the checkpoint and selects its version.
func registerCheckpoint(registry common.Address, contract abi.ABI) (common.Hash, *types.Receipt) {
	evidence, err := jsonfile.Read[l1source.Evidence]("spec/genesis/evidence.json")
	get(err)
	data := evidence.Light.Data
	observed, finalized := data.Attested.Beacon.Header, data.Finalized.Beacon.Header
	header, err := el.HeaderByNumber(ctx, nil)
	get(err)
	timestamp := header.Time - 1
	const beaconRootRingLength = 8191
	slot := timestamp % beaconRootRingLength
	get(rpcClient.CallContext(ctx, nil, "anvil_setStorageAt", params.BeaconRootsAddress, h(slot), h(timestamp)))
	get(rpcClient.CallContext(ctx, nil, "anvil_setStorageAt", params.BeaconRootsAddress, h(slot+beaconRootRingLength), observed.Hash()))
	epoch := binary.LittleEndian.Uint64(data.Branch[0][:8])
	tx := pack(contract, "registerFinalizedCheckpoint", new(big.Int).SetUint64(timestamp), observed, epoch, finalized, data.Branch)
	r := send(&registry, tx, nil)
	if len(r.Logs) != 1 || r.Logs[0].Topics[0] != contract.Events["CheckpointRegistered"].ID {
		panic("missing checkpoint registration")
	}
	return r.Logs[0].Topics[1], r
}

func newDeployment(artifactRoot string, network common.Hash, gen anchor) deployment {
	set := load(artifactRoot, "L1Settlement")
	hr := load(artifactRoot, "HistoryRegistry")
	ver := load(artifactRoot, "DevelopmentProofFixtures")
	proxy := load(artifactRoot, "TransparentUpgradeableProxy")
	d := deployment{contract: set.ABI, fixture: ver.ABI, network: network, instance: h(2),
		parent: state{0, gen.ConsensusBlockID, gen.ConsensusStateRoot, 0, gen.ExecutionBlockHash, gen.ExecutionStateRoot, outbox{}}}
	genesis, err := el.HeaderByNumber(ctx, big.NewInt(0))
	get(err)
	authority, err := jsonfile.Read[l1source.Authority]("spec/genesis/authority.json")
	get(err)
	if !authority.Preset.Valid() {
		panic("unsupported Beacon preset for benchmark checkpoint")
	}
	registry := deploy(hr, genesis.Hash(), d.instance, authority.Preset.SlotsPerEpoch(), uint32(checkpoint.HistoryV1))
	d.verifier = deploy(ver)
	impl := deploy(set, registry, h(0), true)
	d.plan, err = protocol.NewSchedule(protocol.ProtocolV1, 0, nil)
	get(err)
	d.prefix, err = prover.ScheduleCommitment(d.plan, protocol.ProtocolV1)
	get(err)
	profile := prover.ProofConfig{HistoryVersion: checkpoint.HistoryV1, SettlementProgram: prover.SettlementProgram{
		AggregationProgramID: h(21), ChildProgramsCommitment: h(22), VerificationKeyCommitment: h(23), BackendJournalSchema: h(24),
	}}
	program, err := profile.SettlementProgram.Commitment()
	get(err)
	d.proofConfig, err = profile.Hash(protocol.ProtocolV1, da.DevelopmentCodecVersion)
	get(err)
	config := struct {
		Verifier   common.Address
		ConfigHash common.Hash
	}{d.verifier, d.proofConfig}
	init := pack(set.ABI, "initialize", from, network, d.instance, uint32(protocol.ProtocolV1), config, program, gen)
	d.historyID, d.registration = registerCheckpoint(registry, hr.ABI)
	d.address = deploy(proxy, impl, from, init)
	send(&d.address, pack(set.ABI, "setDAPublisher", from, true), nil)
	send(&d.address, pack(set.ABI, "setProver", from, true), nil)
	return d
}

type rangeEvidence struct {
	Registration        *types.Receipt   `json:"registration,omitempty"`
	Publications        []*types.Receipt `json:"publications"`
	BlobVersionedHashes []common.Hash    `json:"blobVersionedHashes"`
	PublicValues        hexutil.Bytes    `json:"publicValues"`
	Calldata            hexutil.Bytes    `json:"calldata"`
	Acceptance          *types.Receipt   `json:"acceptance"`
}

func (e rangeEvidence) save(work *os.Root, name string) {
	raw, err := json.MarshalIndent(e, "", "  ")
	get(err)
	get(work.WriteFile(name+".json", append(raw, '\n'), 0o600))
}

func (d deployment) pin(post state, words ...common.Hash) ([]byte, []byte) {
	anchorType := d.contract.Methods["currentAnchor"].Outputs[0]
	anchors, err := (abi.Arguments{anchorType, anchorType}).Pack(d.parent, post)
	get(err)
	pub := make([]byte, 0, len(words)*common.HashLength+len(anchors))
	for _, word := range words {
		pub = append(pub, word[:]...)
	}
	pub = append(pub, anchors...)
	proof := crypto.Keccak256(pub)
	send(&d.verifier, pack(d.fixture, "pin", pub, proof), nil)
	return pub, proof
}

type settlementClaim struct {
	Batches                                      []common.Hash
	Range, ReplayCommitment, HistoryCheckpointID common.Hash
	Post                                         state
}

func (d deployment) settle(e *rangeEvidence, manifests da.SettledManifests, post state) {
	claims, err := manifests.Claims(d.plan)
	get(err)
	ids := make([]common.Hash, len(manifests))
	for i, m := range manifests {
		ids[i], err = m.ID()
		get(err)
	}
	pub, proof := d.pin(post, d.network, d.instance, d.proofConfig, d.prefix, claims.BatchCommitment,
		claims.ReplayCommitment, claims.RangePublicationCommitment, d.historyID)
	claim := settlementClaim{ids, claims.Range, claims.ReplayCommitment, d.historyID, post}
	e.PublicValues = pub
	e.Calldata = pack(d.contract, "acceptRange", d.proofConfig, claim, proof)
	e.Acceptance = send(&d.address, e.Calldata, nil)
	if len(e.Acceptance.Logs) != 1 {
		panic("expected one range receipt")
	}
	log := e.Acceptance.Logs[0]
	event := d.contract.Events["RangeAccepted"]
	items, err := event.Inputs.NonIndexed().Unpack(log.Data)
	get(err)
	eventIDs := items[5].([][32]byte)
	if log.Address != d.address || log.Topics[0] != event.ID || log.Topics[2] != claims.BatchCommitment ||
		items[0] != manifests.First().StartHeight || items[1] != post.ConsensusHeight || items[4] != [32]byte(d.proofConfig) ||
		!slices.EqualFunc(eventIDs, ids, func(a [32]byte, b common.Hash) bool { return a == b }) {
		panic("wrong range event or batch order")
	}
	end := protocol.Head{
		H: post.ConsensusHeight, BlockID: post.ConsensusBlockID, ConsensusRoot: post.ConsensusStateRoot,
		E: post.ExecutionHeight, ExecutionHash: post.ExecutionBlockHash, ExecutionRoot: post.ExecutionStateRoot,
	}
	record := checkpoint.VerifiedAccepted{StateAnchor: end.Anchor(protocol.OutboxCheckpoint{}), BatchCommitment: claims.BatchCommitment, ProofConfigHash: d.proofConfig}
	get(record.CheckID(checkpoint.AcceptedRoute{Network: d.network, Instance: d.instance}, log.Topics[1]))
	query := func(height uint64) ([]byte, error) {
		return el.CallContract(ctx, ethereum.CallMsg{To: &d.address, Data: pack(d.contract, "readAcceptedRecord", height)}, e.Acceptance.BlockNumber)
	}
	raw, err := query(post.ConsensusHeight)
	get(err)
	if !bytes.Equal(raw, append(record.RecordABI(), log.Topics[1][:]...)) {
		panic("wrong AcceptedRecord or AcceptedID")
	}
	for _, m := range manifests[:len(manifests)-1] {
		_, err := query(m.EndHeight)
		revert, ok := ethclient.RevertErrorData(err)
		if !ok || !bytes.Equal(revert, d.contract.Errors["InvalidRange"].ID.Bytes()[:4]) {
			panic("internal endpoint did not revert with InvalidRange")
		}
	}
}

func run(label, artifactRoot string, limit uint32, work *os.Root) {

	gen := anchor{h(10), h(11), h(12), h(13)}
	d := newDeployment(artifactRoot, h(1), gen)
	post := state{1, h(14), h(15), 0, gen.ExecutionBlockHash, gen.ExecutionStateRoot, outbox{}}
	blob := kzg4844.Blob{}
	c, err := kzg4844.BlobToCommitment(&blob)
	get(err)
	vh := common.Hash(kzg4844.CalcBlobHashV1(sha256.New(), &c))
	sidecars := buildSidecars(limit, c)
	capacity := uint64(da.BlobCapacity)
	sizes := []uint32{1, 3, 9, 128, 129, 133}
	for _, n := range sizes {
		var snapshot string
		get(rpcClient.CallContext(ctx, &snapshot, "evm_snapshot"))
		hashes := make([]common.Hash, n)
		for i := range hashes {
			hashes[i] = vh
		}
		root := da.BlobHashRoot(hashes)
		length := 1 + (uint64(n)-1)*capacity
		m := da.BatchManifest{
			NetworkInstanceID: d.network, DACodecVersion: da.DevelopmentCodecVersion, AuthListCommitment: h(19),
			StartHeight: 1, EndHeight: 1, StartExecutionTime: 999, EndExecutionTime: 999,
			ParentBlockID: gen.ConsensusBlockID, LastBlockID: post.ConsensusBlockID,
			ReplayCommitment: h(20), EncodedLength: length, BlobHashesRoot: root,
		}
		stats := publishScenario(d, m, hashes, sidecars)
		evidence := rangeEvidence{Registration: d.registration, Publications: stats.receipts, BlobVersionedHashes: hashes}
		d.settle(&evidence, da.SettledManifests{m}, post)
		evidence.save(work, fmt.Sprintf("%s-%d", label, n))
		zero := bytes.Count(evidence.Calldata, []byte{0})
		r := evidence.Acceptance
		fmt.Printf("%s N=%d groups=%d publish=%d first=%d repeat=%d blob=%d publishData=%d/%d accept=%d acceptData=%d/%d total=%d\n", label, n, da.GroupCount(len(hashes)), stats.used, stats.first, stats.repeated, stats.blob, stats.zero, stats.nonzero, r.GasUsed, zero, len(evidence.Calldata)-zero, stats.used+r.GasUsed)
		get(rpcClient.CallContext(ctx, nil, "evm_revert", snapshot))
	}
}

// Publish 64 different signed-history Batches as actual type-3 transactions.
// The acceptance cost still uses a pinned 32-byte development proof.
func runMaximumRange(artifactRoot string, work *os.Root) {
	read := func(height int) []byte {
		raw, err := work.ReadFile(fmt.Sprintf("history/%d.ssz", height))
		get(err)
		return raw
	}
	first, err := protocol.DecodeRecord(read(1))
	get(err)
	image, err := genesis.BuildApproved(filepath.Join(work.Name(), "history"), artifactRoot)
	get(err)
	published := image.GenesisAnchorRoot()
	parent := first.BuildContext().Parent
	if parent.BlockID != image.Commitments.GenesisBlockID {
		panic("different benchmark genesis")
	}
	d := newDeployment(artifactRoot, first.Header.NetworkInstanceID, anchor{parent.BlockID, parent.ConsensusRoot, parent.ExecutionHash, parent.ExecutionRoot})
	e := rangeEvidence{Registration: d.registration}
	var manifests da.SettledManifests
	var gas, blobGas uint64
	for height := 1; height <= da.MaxSettlementBatches; height++ {
		m, blobs, err := da.BuildBatch([][]byte{read(height)}, d.plan, published, nil)
		get(err)
		if len(blobs) != 1 {
			panic("expected one Blob per signed record")
		}
		c, err := kzg4844.BlobToCommitment(&blobs[0])
		get(err)
		proofs, err := kzg4844.ComputeCellProofs(&blobs[0])
		get(err)
		sidecar := types.NewBlobTxSidecar(types.BlobSidecarVersion1, blobs, []kzg4844.Commitment{c}, proofs)
		get(kzg4844.VerifyCellProofs(sidecar.Blobs, sidecar.Commitments, sidecar.Proofs))
		get(m.VerifyBlobHashes(sidecar.BlobHashes()))
		data := pack(d.contract, "publishDA", m.Packed(), uint32(0), []common.Hash{})
		r := send(&d.address, data, sidecar)
		checkPublication(d, m, r, 0, true)
		e.Publications = append(e.Publications, r)
		e.BlobVersionedHashes = append(e.BlobVersionedHashes, sidecar.BlobHashes()...)
		manifests = append(manifests, m)
		gas += r.GasUsed
		blobGas += r.BlobGasUsed
	}
	next, err := protocol.DecodeRecord(read(len(manifests) + 1))
	get(err)
	end := next.BuildContext().Parent
	if end.BlockID != manifests.Last().LastBlockID {
		panic("wrong final block")
	}
	d.settle(&e, manifests, state{end.H, end.BlockID, end.ConsensusRoot, end.E, end.ExecutionHash, end.ExecutionRoot, outbox{}})
	e.save(work, fmt.Sprintf("range-%d", len(manifests)))
	fmt.Printf("merkle batches=%d publish=%d blob=%d accept=%d calldata=%d receipt=%s\n", len(manifests), gas, blobGas, e.Acceptance.GasUsed, len(e.Calldata), e.Acceptance.TxHash)
}

func buildSidecars(limit uint32, commitment kzg4844.Commitment) []*types.BlobTxSidecar {
	sidecars := make([]*types.BlobTxSidecar, limit+1)
	for i := uint32(1); i <= limit; i++ {
		bl := make([]kzg4844.Blob, i)
		cs := make([]kzg4844.Commitment, i)
		for j := range cs {
			cs[j] = commitment
		}
		s := types.NewBlobTxSidecar(types.BlobSidecarVersion0, bl, cs, nil)
		get(s.ToV1())
		sidecars[i] = s
	}

	return sidecars
}

type publicationGas struct {
	receipts                    []*types.Receipt
	used, first, repeated, blob uint64
	zero, nonzero               int
}

func checkPublication(d deployment, m da.BatchManifest, r *types.Receipt, g int, first bool) {
	id, err := m.ID()
	get(err)
	raw, err := m.ABIEncode()
	get(err)
	_, count, err := da.GroupBounds(m.BlobCount(), g)
	get(err)
	if r.Type != types.BlobTxType || r.Status != 1 || r.BlobGasUsed != uint64(count)*params.BlobTxBlobGasPerBlob { // #nosec G115 -- group and extent are bounded by the 256-Blob Batch limit.
		panic("wrong publication receipt")
	}
	check := func(l *types.Log, name string, data []byte) {
		if l.Address != d.address || !slices.Equal(l.Topics, []common.Hash{d.contract.Events[name].ID, id}) || !bytes.Equal(l.Data, data) {
			panic("invalid " + name)
		}
	}
	logs := r.Logs
	if first {
		check(logs[0], "BatchRegistered", raw)
		logs = logs[1:]
	}
	if len(logs) != 1 {
		panic("wrong event count")
	}
	check(logs[0], "DAPublished", h(uint64(g)).Bytes()) // #nosec G115 -- group and extent are bounded by the 256-Blob Batch limit.
}

func publishScenario(d deployment, m da.BatchManifest, hashes []common.Hash, sidecars []*types.BlobTxSidecar) publicationGas {
	var stats publicationGas
	put := func(g int, duplicate bool) {
		_, count, err := da.GroupBounds(len(hashes), g)
		get(err)
		proof, err := da.BlobGroupProof(hashes, g)
		get(err)
		data := pack(d.contract, "publishDA", m.Packed(), uint32(g), proof) // #nosec G115 -- group and extent are bounded by the 256-Blob Batch limit.
		r := send(&d.address, data, sidecars[count])
		checkPublication(d, m, r, g, len(stats.receipts) == 0)
		stats.receipts = append(stats.receipts, r)
		if duplicate {
			stats.repeated = r.GasUsed
			return
		}
		if stats.first == 0 {
			stats.first = r.GasUsed
		}
		stats.used += r.GasUsed
		stats.blob += r.BlobGasUsed
		zero := bytes.Count(data, []byte{0})
		stats.zero += zero
		stats.nonzero += len(data) - zero
	}
	tail := da.GroupCount(len(hashes)) - 1
	for g := tail; g >= 0; g-- {
		put(g, false)
	}
	put(tail, true)
	return stats
}
func main() {
	if len(os.Args) != 5 || os.Args[2] != "merkle" {
		panic("usage: benchcoverage RPC_URL merkle CONTRACT_ARTIFACTS WORK")
	}
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var err error
	rpcClient, err = rpc.Dial(os.Args[1])
	get(err)
	el = ethclient.NewClient(rpcClient)
	chain, err = el.ChainID(ctx)
	get(err)
	key, err = crypto.GenerateKey()
	get(err)
	from = crypto.PubkeyToAddress(key.PublicKey)
	get(rpcClient.CallContext(ctx, nil, "anvil_setBalance", from, "0x1000000000000000000000000000"))
	work, err := os.OpenRoot(os.Args[4])
	get(err)
	defer func() { get(work.Close()) }()
	run(os.Args[2], os.Args[3], da.BlobsPerGroup, work)
	runMaximumRange(os.Args[3], work)
}
