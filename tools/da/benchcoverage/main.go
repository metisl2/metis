// Command benchcoverage measures development settlement on an isolated Anvil chain.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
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
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/da"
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
		tx = &types.DynamicFeeTx{ChainID: chain, Nonce: n, To: to, Gas: 15_500_000, GasFeeCap: big.NewInt(3e9), GasTipCap: big.NewInt(1e9), Data: data}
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

type source struct {
	Start   uint64
	Profile common.Hash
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
type opening struct {
	Z, Y         common.Hash
	CommitmentHi [32]byte
	CommitmentLo [16]byte
	ProofHi      [32]byte
	ProofLo      [16]byte
}
type position struct {
	Index               uint32
	VersionedHash, Z, Y common.Hash
}

func run(label, artifactRoot string, limit uint32) {
	old := label == "old"
	set := load(artifactRoot, "L1Settlement")
	hr := load(artifactRoot, "HistoryRegistry")
	ver := load(artifactRoot, "DevelopmentProofFixtures")
	proxy := load(artifactRoot, "TransparentUpgradeableProxy")
	network, instance, profile, historyID := h(1), h(2), h(3), h(4)
	hist := deploy(hr, network, instance, profile, ^uint64(0), uint64(32))
	verf := deploy(ver)
	var impl common.Address
	if old {
		// The pinned baseline also takes a successor domain and activation height.
		impl = deploy(set, hist, verf, h(0), h(0), uint64(0), h(0))
	} else {
		impl = deploy(set, hist, verf, h(0), h(0))
	}
	gen := anchor{h(10), h(11), h(12), h(13)}
	parent := state{0, gen.ConsensusBlockID, gen.ConsensusStateRoot, 0, gen.ExecutionBlockHash, gen.ExecutionStateRoot, outbox{}}
	post := state{1, h(14), h(15), 0, gen.ExecutionBlockHash, gen.ExecutionStateRoot, outbox{}}
	addr := deploy(proxy, impl, from, pack(set.ABI, "initialize", from, network, instance, profile, []source{{1, profile}}, gen))
	send(&addr, pack(set.ABI, "setDAPublisher", from, true), nil)
	send(&addr, pack(set.ABI, "setProver", from, true), nil)
	empty := h(0)
	get(rpcClient.CallContext(ctx, nil, "anvil_setStorageAt", hist, crypto.Keccak256Hash(historyID[:], empty[:]), h(1)))
	arr, e := abi.NewType("bytes32[]", "", nil)
	get(e)
	blob := kzg4844.Blob{}
	c, e := kzg4844.BlobToCommitment(&blob)
	get(e)
	vh := common.Hash(kzg4844.CalcBlobHashV1(sha256.New(), &c))
	sidecars := buildSidecars(limit, c)
	pointBytes := parse("bytes32")
	positionType, e := abi.NewType("tuple[]", "", []abi.ArgumentMarshaling{{Name: "index", Type: "uint32"}, {Name: "versionedHash", Type: "bytes32"}, {Name: "z", Type: "bytes32"}, {Name: "y", Type: "bytes32"}})
	get(e)
	openD := crypto.Keccak256Hash([]byte("METIS_OPENINGS_V1"))
	sizes := []uint32{1, 9, 128, 129, 133}
	if label == "merkle" {
		sizes = append(sizes, 3)
	}
	for _, n := range sizes {
		var snapshot string
		get(rpcClient.CallContext(ctx, &snapshot, "evm_snapshot"))
		hashes := make([]common.Hash, n)
		for i := range hashes {
			hashes[i] = vh
		}
		positions, openings, packed := buildOpenings(n, &blob, c, vh)
		root := da.BlobHashRoot(hashes)
		if label != "merkle" {
			b, e := (abi.Arguments{{Type: arr}}).Pack(hashes)
			get(e)
			root = crypto.Keccak256Hash(b)
		}
		manifestType := set.ABI.Methods["acceptRange"].Inputs[0].Type
		manifest := reflect.New(manifestType.GetType()).Elem()
		for i, v := range []any{network, uint32(1), h(19), uint64(1), uint64(1), gen.ConsensusBlockID, post.ConsensusBlockID, h(20), 1 + (uint64(n)-1)*da.BlobCapacity, root} {
			field := manifest.Field(i)
			field.Set(reflect.ValueOf(v).Convert(field.Type()))
		}
		m := manifest.Interface()
		b, e := (abi.Arguments{{Type: pointBytes}, {Type: manifestType}}).Pack(crypto.Keccak256Hash([]byte("METIS_BATCH_V1")), m)
		get(e)
		batch := crypto.Keccak256Hash(b)
		stats, schedule := publishScenario(label, set.ABI, addr, m, batch, hashes, sidecars, n, limit)
		positionsBytes, e := (abi.Arguments{{Type: pointBytes}, {Type: positionType}}).Pack(openD, positions)
		get(e)
		opens := crypto.Keccak256Hash(positionsBytes)
		valuesArgs := abi.Arguments{}
		for range 7 {
			valuesArgs = append(valuesArgs, abi.Argument{Type: pointBytes})
		}
		index := 3
		if old {
			index = 4
		}
		anchorType := set.ABI.Methods["acceptRange"].Inputs[index]
		valuesArgs = append(valuesArgs, anchorType, anchorType)
		pub, e := valuesArgs.Pack(network, instance, profile, batch, h(20), opens, historyID, parent, post)
		get(e)
		proof := crypto.Keccak256(pub)
		send(&verf, pack(ver.ABI, "pin", pub, proof), nil)
		var accept []byte
		if old {
			accept = pack(set.ABI, "acceptRange", m, schedule, openings, historyID, post, proof)
		} else {
			accept = pack(set.ABI, "acceptRange", m, packed, historyID, post, proof)
		}
		r := send(&addr, accept, nil)
		zero := bytes.Count(accept, []byte{0})
		fmt.Printf("%s N=%d slices=%d publish=%d first=%d singleton=%d repeat=%d blob=%d publishData=%d/%d accept=%d acceptData=%d/%d total=%d\n", label, n, len(schedule), stats.used, stats.first, stats.singleton, stats.repeated, stats.blob, stats.zero, stats.nonzero, r.GasUsed, zero, len(accept)-zero, stats.used+r.GasUsed)
		get(rpcClient.CallContext(ctx, nil, "evm_revert", snapshot))
	}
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

func buildOpenings(n uint32, blob *kzg4844.Blob, c kzg4844.Commitment, vh common.Hash) ([]position, []opening, []byte) {
	positions := make([]position, n)
	openings := make([]opening, n)
	packed := make([]byte, 0, n*da.PackedOpeningBytes)
	for i := range n {
		z := h(uint64(i + 1))
		positions[i] = position{i, vh, z, common.Hash{}}
		p, y, e := kzg4844.ComputeProof(blob, kzg4844.Point(z))
		get(e)
		openings[i] = opening{z, common.Hash(y), [32]byte(c[:32]), [16]byte(c[32:]), [32]byte(p[:32]), [16]byte(p[32:])}
		item := da.PackOpening(z, common.Hash(y), c, p)
		packed = append(packed, item[:]...)
	}

	return positions, openings, packed
}

type publicationGas struct {
	used, first, singleton, repeated, blob uint64
	zero, nonzero                          int
}

func publishScenario(label string, contract abi.ABI, addr common.Address, m any, batch common.Hash, hashes []common.Hash, sidecars []*types.BlobTxSidecar, n, limit uint32) (publicationGas, []uint32) {
	var stats publicationGas
	put := func(offset, count uint32, duplicate bool) {
		var data []byte
		switch label {
		case "old":
			if stats.first == 0 {
				data = pack(contract, "publishBatch", m, offset, count)
			} else {
				data = pack(contract, "publishDA", batch, offset, count)
			}
		case "flat":
			data = pack(contract, "publishDA", m, offset, hashes)
		case "merkle":
			proof, e := da.BlobRangeProof(hashes, int(offset), int(count))
			get(e)
			data = pack(contract, "publishDA", m, offset, proof)
		}
		r := send(&addr, data, sidecars[count])
		if duplicate {
			stats.repeated = r.GasUsed
			return
		}
		if stats.first == 0 {
			stats.first = r.GasUsed
		}
		if count == 1 {
			stats.singleton = r.GasUsed
		}
		stats.used += r.GasUsed
		stats.blob += r.BlobGasUsed
		zero := bytes.Count(data, []byte{0})
		stats.zero += zero
		stats.nonzero += len(data) - zero
	}
	// The three-Blob case accepts two overlapping transactions with no disjoint cover.
	if label == "merkle" && n == 3 {
		put(1, 2, false)
		put(0, 2, false)
		put(1, 2, true)
		return stats, []uint32{2, 2}
	}
	// Partition the Batch into fork-valid slices and keep the final position
	// in a singleton. Send the pieces in reverse order and measure a duplicate separately.
	var schedule []uint32
	var starts []uint32
	for offset := uint32(0); offset < n-1; {
		count := min(limit, n-1-offset)
		starts = append(starts, offset)
		schedule = append(schedule, count)
		offset += count
	}
	starts = append(starts, n-1)
	schedule = append(schedule, 1)
	for i, count := range slices.Backward(schedule) {
		put(starts[i], count, false)
	}
	put(n-1, 1, true)

	return stats, schedule
}
func parse(s string) abi.Type { t, e := abi.NewType(s, "", nil); get(e); return t }
func main() {
	if len(os.Args) != 4 {
		panic("usage: benchcoverage RPC_URL merkle|old|flat CONTRACT_ARTIFACTS")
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
	run(os.Args[2], os.Args[3], 6)
}
