// Command publication measures one DA tree implementation on isolated Anvil forks.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/da"
)

var ctx = context.Background()

func must[T any](x T, err error) T {
	if err != nil {
		panic(err)
	}
	return x
}
func ok(b bool, msg string) {
	if !b {
		panic(msg)
	}
}

var key = must(crypto.HexToECDSA(os.Getenv("BENCH_PUBLISHER")))
var other = must(crypto.HexToECDSA(os.Getenv("BENCH_OTHER")))
var from = crypto.PubkeyToAddress(key.PublicKey)

type artifact struct {
	ABI      abi.ABI
	Bytecode struct{ Object hexutil.Bytes }
}

func read(path string) []byte { return must(os.ReadFile(path)) } // #nosec G304 -- local benchmark artifacts only
func load(name string) artifact {
	var a artifact
	if e := json.Unmarshal(read(name), &a); e != nil {
		panic(e)
	}
	return a
}
func (a artifact) pack(s string, args ...any) []byte { return must(a.ABI.Pack(s, args...)) }
func hash(n int64) common.Hash                       { return common.BigToHash(big.NewInt(n)) }
func dom(s string) common.Hash                       { return crypto.Keccak256Hash([]byte("METIS_" + s)) }

type chain struct {
	el      *ethclient.Client
	fork    string
	profile string // compiler target and publication gas limit
	id      *big.Int
}

func (c *chain) send(to *common.Address, data []byte, s *types.BlobTxSidecar) *types.Receipt {
	return c.transact(key, to, data, s)
}
func (c *chain) transact(signer *ecdsa.PrivateKey, to *common.Address, data []byte, s *types.BlobTxSidecar) *types.Receipt {
	r, _ := c.mine(signer, to, data, s)
	ok(r.Status == 1, fmt.Sprintf("revert %s %s %x", c.fork, r.TxHash, data[:4]))
	return r
}

func (c *chain) mine(signer *ecdsa.PrivateKey, to *common.Address, data []byte, s *types.BlobTxSidecar) (*types.Receipt, *types.Transaction) {
	from := crypto.PubkeyToAddress(signer.PublicKey)
	n := must(c.el.NonceAt(ctx, from, nil))
	var tx types.TxData
	if s == nil {
		tx = &types.DynamicFeeTx{ChainID: c.id, Nonce: n, To: to, Data: data, Gas: map[bool]uint64{true: 40000000, false: 15500000}[c.fork == "amsterdam" && to == nil], GasFeeCap: big.NewInt(3e9), GasTipCap: big.NewInt(1e9)}
	} else {
		limit := uint64(300_000)
		if c.profile == "amsterdam" {
			limit = 400_000
		}
		tx = &types.BlobTx{ChainID: uint256.MustFromBig(c.id), Nonce: n, To: *to, Gas: limit, GasFeeCap: uint256.NewInt(3e9), GasTipCap: uint256.NewInt(1e9), BlobFeeCap: uint256.NewInt(3e9), Data: data, Value: new(uint256.Int), Sidecar: s, BlobHashes: s.BlobHashes()}
	}
	signed := must(types.SignNewTx(signer, types.LatestSignerForChainID(c.id), tx))
	if e := c.el.SendTransaction(ctx, signed); e != nil {
		panic(fmt.Sprintf("%s tx nonce=%d %v", c.fork, n, e))
	}
	for range 500 {
		r, e := c.el.TransactionReceipt(ctx, signed.Hash())
		if errors.Is(e, ethereum.NotFound) {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if e != nil {
			panic(e)
		}
		ok(r.TxHash == signed.Hash(), "receipt hash")
		return r, signed
	}
	panic("receipt timeout")
}
func (c *chain) deploy(a artifact, args ...any) common.Address {
	return c.send(nil, append(a.Bytecode.Object, a.pack("", args...)...), nil).ContractAddress
}
func (c *chain) rpc(method string, out any, args ...any) {
	if err := c.el.Client().CallContext(ctx, out, method, args...); err != nil {
		panic(err)
	}
}
func (c *chain) snapshot() func() {
	var id string
	c.rpc("evm_snapshot", &id)
	return func() { var reverted bool; c.rpc("evm_revert", &reverted, id); ok(reverted, "snapshot") }
}

func (c *chain) deployTarget(scheme string, p da.Prepared, upgrades int) (artifact, common.Address) {
	loadContract := func(name string) artifact {
		return load(filepath.Join(scheme, "contracts", c.profile, name+".sol", name+".json"))
	}
	a := loadContract("L1Settlement")
	history := c.deploy(loadContract("PublicationFixture"))
	impl := c.deploy(a, history, hash(0), true)
	program := hash(21)
	type approval struct {
		Verifier   common.Address
		ConfigHash common.Hash
	}
	config := func(version uint32) approval {
		var b []byte
		for _, h := range []common.Hash{dom("SETTLEMENT_PROFILE_CONFIG_V1"), hash(int64(version)), hash(1), dom("DA_BLOB_KZG_V1"), dom("BLOB_ROOT_V1"), hash(1), program, dom("SETTLEMENT_PUBLIC_VALUES_V2")} {
			b = append(b, h[:]...)
		}
		return approval{history, crypto.Keccak256Hash(b)}
	}
	gen := struct{ ConsensusBlockID, ConsensusStateRoot, ExecutionBlockHash, ExecutionStateRoot common.Hash }{p.Parent.BlockID, p.Parent.ConsensusRoot, p.Parent.ExecutionHash, p.Parent.ExecutionRoot}
	init := a.pack("initialize", from, p.Manifest.NetworkInstanceID, hash(5), uint32(1), config(1), program, gen)
	to := c.deploy(loadContract("TransparentUpgradeableProxy"), impl, crypto.PubkeyToAddress(other.PublicKey), init)
	for _, addr := range []common.Address{from, crypto.PubkeyToAddress(other.PublicKey)} {
		c.send(&to, a.pack("setDAPublisher", addr, true), nil)
	}
	for j := range upgrades {
		v := uint32(2 + j)
		cfg := config(v)
		c.transact(other, &to, a.pack("approveProofConfig", v, uint32(1), cfg, program), nil)
		entry := struct {
			Timestamp uint64
			Version   uint32
		}{4000000000 + uint64(j), v}
		c.transact(other, &to, a.pack("appendUpgrade", entry, cfg.ConfigHash), nil)
	}
	return a, to
}

type evidence struct {
	Offset, Count, ZeroBytes int
	Sender                   common.Address
	Nonce                    uint64
	BatchID                  common.Hash
	Data                     hexutil.Bytes
	Hashes                   []common.Hash
	Bitmap                   string
	Receipt                  *types.Receipt
}
type segment struct {
	offset int
	side   *types.BlobTxSidecar
}

func (c *chain) measure(a artifact, to common.Address, scheme string, upgrades int, p da.Prepared, scenario string, parts []segment) {
	defer c.snapshot()()
	m := p.Manifest
	raw := must(m.ABIEncode())
	id := must(m.ID())
	var ev []evidence
	want := new(big.Int)
	var rollback func()
	for j, part := range parts {
		start, s := part.offset, part.side
		count := len(s.Blobs)
		proof := must(da.BlobRangeProof(p.BlobVersionedHashes, start, count))
		data := a.pack("publishDA", m.Packed(), uint32(start), proof) // #nosec G115 -- verified Batch positions are below 256
		signer := key
		short := j != 0 || scenario == "missing"
		if scenario == "competition" && j == 1 {
			signer = other
			short = false
		}
		if scenario == "reorg" {
			short = false
			switch j {
			case 0:
				rollback = c.snapshot()
				signer = other
			case 2:
				rollback()
				want.SetInt64(0)
			}
		}
		if short {
			word := da.PackTotalAndOffset(uint32(m.BlobCount()), uint32(start)) // #nosec G115 -- verified Batch extent
			data = a.pack("publishDACompact", must(m.MetadataCommitment()), word, proof)
		}
		r, signed := c.mine(signer, &to, data, s)
		sender := must(types.Sender(types.LatestSignerForChainID(c.id), signed))
		ok(sender == crypto.PubkeyToAddress(signer.PublicKey), "publication sender")
		ok(r.Type == 3 && r.BlobGasUsed == params.BlobTxBlobGasPerBlob*uint64(count), "blob gas")
		if scenario == "missing" {
			ok(r.Status == 0 && len(r.Logs) == 0, "compact without registration")
		} else if want.Sign() == 0 {
			ok(len(r.Logs) == 2, "first events")
			lg := r.Logs[0]
			ok(lg.Address == to && lg.Topics[0] == a.ABI.Events["BatchRegistered"].ID && lg.Topics[1] == id && bytes.Equal(lg.Data[64:], raw), "registration")
		} else {
			ok(len(r.Logs) == 1, "extra event")
		}
		if scenario != "missing" {
			ok(r.Status == 1, "failed publication")
			l := r.Logs[len(r.Logs)-1]
			ok(l.Address == to && l.Topics[0] == a.ABI.Events["DAPublished"].ID && l.Topics[1] == id && len(l.Data) == 64 && common.BytesToHash(l.Data[:32]) == hash(int64(start)) && common.BytesToHash(l.Data[32:]) == hash(int64(count)), "publication")
			for k := range count {
				want.SetBit(want, start+k, 1)
			}
		}
		got := new(big.Int).SetBytes(must(c.el.CallContract(ctx, ethereum.CallMsg{To: &to, Data: a.pack("publishedBitmap", id)}, r.BlockNumber)))
		ok(got.Cmp(want) == 0, "bitmap")
		ev = append(ev, evidence{
			Offset: start, Count: count, ZeroBytes: bytes.Count(data, []byte{0}),
			Sender: sender, Nonce: signed.Nonce(), BatchID: id, Data: data,
			Hashes: s.BlobHashes(), Bitmap: got.Text(16), Receipt: r,
		})
	}
	if scenario == "reorg" {
		ok(ev[1].Receipt.TxHash == ev[2].Receipt.TxHash, "frozen full retry")
	}
	tag := fmt.Sprintf("%s-%d-%s-%d-%s", c.fork, upgrades, scenario, m.BlobCount(), scheme)
	if err := os.WriteFile("receipts/"+tag+".json", must(json.MarshalIndent(ev, "", "  ")), 0600); err != nil {
		panic(err)
	}
	fmt.Println(tag, len(ev), "receipts")
}

func main() {
	var scheme string
	switch os.Args[1] {
	case "A":
		scheme = "A"
	case "C":
		scheme = "C"
	default:
		panic("expected scheme A or C")
	}
	var chains []*chain
	for i, fork := range []string{"osaka", "amsterdam"} {
		el := must(ethclient.Dial(os.Args[i+2]))
		c := &chain{el: el, fork: fork, profile: fork, id: must(el.ChainID(ctx))}
		for _, addr := range []common.Address{from, crypto.PubkeyToAddress(other.PublicKey)} {
			c.rpc("anvil_setBalance", nil, addr, "0x3635c9adc5dea00000")
		}
		chains = append(chains, c)
	}
	files := must(filepath.Glob("batches/*.json"))
	for _, file := range files {
		base := file[:len(file)-5]
		n := must(strconv.Atoi(filepath.Base(base)))
		var p da.Prepared
		if err := json.Unmarshal(read(file), &p); err != nil {
			panic(err)
		}
		ok(n > 0 && n <= da.MaxBatchBlobs && p.Manifest.BlobCount() == n && len(p.BlobVersionedHashes) == n, "batch extent")
		raw := read(base + ".blobs")
		ok(len(raw) == n*len(kzg4844.Blob{}), "blob size")
		piece := func(start, count int) segment {
			bs := make([]kzg4844.Blob, count)
			com := make([]kzg4844.Commitment, count)
			for j := range bs {
				copy(bs[j][:], raw[(start+j)*len(bs[j]):])
				com[j] = must(kzg4844.BlobToCommitment(&bs[j]))
			}
			s := types.NewBlobTxSidecar(types.BlobSidecarVersion0, bs, com, nil)
			if err := s.ToV1(); err != nil {
				panic(err)
			}
			ok(slices.Equal(s.BlobHashes(), p.BlobVersionedHashes[start:start+count]), "KZG hashes")
			return segment{start, s}
		}
		split := func(limit int) []segment {
			var parts []segment
			for start := 0; start < n; start += limit {
				parts = append(parts, piece(start, min(limit, n-start)))
			}
			return parts
		}
		// The complete split verifies every KZG hash in order before rebinding
		// the shared payload to the tree compiled into this process.
		normal := split(6)
		if scheme == "C" {
			ok(must(p.Manifest.ID()) == p.ID && p.Manifest.VerifyBlobHashes(p.BlobVersionedHashes) == nil, "exported manifest")
		}
		p.Manifest.BlobHashesRoot = da.BlobHashRoot(p.BlobVersionedHashes)
		p.ID = must(p.Manifest.ID())
		ok(p.Manifest.VerifyBlobHashes(p.BlobVersionedHashes) == nil, "local manifest")
		runCases(chains, scheme, p, normal, piece, split)
	}
}

func runCases(chains []*chain, scheme string, p da.Prepared, normal []segment, piece func(int, int) segment, split func(int) []segment) {
	n := p.Manifest.BlobCount()
	for _, c := range chains {
		for _, upgrades := range []int{0, 16} {
			restore := c.snapshot()
			a, to := c.deployTarget(scheme, p, upgrades)
			c.measure(a, to, scheme, upgrades, p, "normal", normal)
			if n == 19 {
				c.measure(a, to, scheme, upgrades, p, "sparse", []segment{piece(12, 2), piece(3, 1)})
				c.measure(a, to, scheme, upgrades, p, "limit2", split(2))
				c.measure(a, to, scheme, upgrades, p, "competition", normal)
				c.measure(a, to, scheme, upgrades, p, "missing", normal[1:2])
			}
			if n == 193 {
				c.measure(a, to, scheme, upgrades, p, "maxproof", []segment{piece(127, 2)})
			}
			if n == 255 || n == 133 || n == 193 {
				worst := piece(63, 2)
				if n != 255 {
					worst = piece(61, 6)
				}
				c.measure(a, to, scheme, upgrades, p, "reorg", []segment{normal[0], worst, worst})
			}
			restore()
		}
	}
	// Replay the Osaka continuation as the first publication on Amsterdam.
	// Preserve the deployed Osaka bytecode, proxy, nonce and signed gas limit.
	if n == 193 || n == 255 {
		replay := *chains[1]
		replay.profile = "osaka"
		defer replay.snapshot()()
		a, to := replay.deployTarget(scheme, p, 16)
		interval := piece(61, 6)
		if n == 255 {
			interval = piece(63, 2)
		}
		replay.measure(a, to, scheme, 16, p, "frozen", []segment{interval})
	}
}
