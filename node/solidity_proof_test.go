package node

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient/gethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/internal/testgenesis"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

// Run the deployed Foundry harness bytecode on the same Amsterdam execution
// profile used by the protocol. The runtime gets only the ABI-encoded opening.
func solidityChecker(t *testing.T, n *Node) func(bool, string, ...any) []byte {
	t.Helper()
	raw, err := os.ReadFile("../contracts/out/ProofFeasibility.t.sol/ProofHarness.json")
	if err != nil {
		t.Fatal(err)
	}
	var artifact struct {
		ABI              abi.ABI
		DeployedBytecode struct{ Object hexutil.Bytes }
	}
	if err = json.Unmarshal(raw, &artifact); err != nil {
		t.Fatal(err)
	}
	return func(reverts bool, method string, args ...any) []byte {
		t.Helper()
		input, err := artifact.ABI.Pack(method, args...)
		if err != nil {
			t.Fatal(err)
		}
		result, _, err := runtime.Execute(artifact.DeployedBytecode.Object, input, &runtime.Config{ChainConfig: n.Config(), Time: n.CurrentHeader().Time, GasLimit: n.CurrentHeader().GasLimit})
		if reverts && !errors.Is(err, vm.ErrExecutionReverted) || !reverts && err != nil {
			t.Fatalf("%s revert=%v: %v", method, reverts, err)
		}
		return result
	}
}

func TestSolidityHistoryProof(t *testing.T) {
	t.Parallel()
	dir := archivedSourceDirectory(t)
	n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, dir))
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), dir, 5, nil); err != nil {
		t.Fatal(err)
	}
	pool, err := txpool.New(n.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	server, err := metisrpc.NewServer(n.InstalledView, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	local := rpc.DialInProc(server)
	defer local.Close()
	client := gethclient.New(local)
	check := solidityChecker(t, n)
	nodes := func(proof []string) [][]byte {
		out := make([][]byte, len(proof))
		for i, elem := range proof {
			out[i] = common.FromHex(elem)
		}
		return out
	}
	address := n.frozen.Origin
	slot := common.Hash{}
	missing := crypto.Keccak256Hash([]byte("unknown slot"))
	one := common.BigToHash(big.NewInt(1))
	var firstProof [][]byte
	for _, height := range []int64{1, 2} {
		h := n.GetHeaderByNumber(uint64(height))
		p, err := client.GetProof(t.Context(), address, []string{slot.Hex(), missing.Hex()}, big.NewInt(height))
		if err != nil {
			t.Fatal(err)
		}
		accountPath := nodes(p.AccountProof)
		result := check(false, "account", h.Root, address, accountPath)
		nonce, balance := common.BigToHash(new(big.Int).SetUint64(p.Nonce)), common.BigToHash(p.Balance)
		if !bytes.Equal(result, bytes.Join([][]byte{one[:], nonce[:], balance[:], p.StorageHash[:], p.CodeHash[:]}, nil)) {
			t.Fatal("Solidity account differs from geth")
		}
		storagePath := nodes(p.StorageProof[0].Proof)
		got := check(false, "storageSlot", p.StorageHash, slot, storagePath)
		// The L1Origin ring advances once in the authenticated source archive.
		want := make([]byte, 64)
		copy(want[:32], one[:])
		binary.BigEndian.PutUint64(want[48:56], uint64(height)) // recordCount
		binary.BigEndian.PutUint64(want[56:], uint64(height-1)) // latestSequence
		if !bytes.Equal(got, want) {
			t.Fatalf("E%d unexpected ring sequence: %x", height, got)
		}
		got = check(false, "storageSlot", p.StorageHash, missing, nodes(p.StorageProof[1].Proof))
		if !bytes.Equal(got, make([]byte, 64)) {
			t.Fatal("missing slot returned a member")
		}
		check(true, "account", h.Root, address, append(accountPath, accountPath[0]))
		check(true, "account", h.Root, address, accountPath[:len(accountPath)-1])
		if height == 1 {
			firstProof = accountPath
		} else {
			check(true, "account", h.Root, address, firstProof)
		}
	}
	h := n.CurrentHeader()
	addr := common.HexToAddress("0x123456")
	p, err := client.GetProof(t.Context(), addr, nil, h.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got := check(false, "account", h.Root, addr, nodes(p.AccountProof)); !bytes.Equal(got, make([]byte, 5*32)) {
		t.Fatal("nonmembership failed")
	}
}

func TestSolidityIMTAgainstGo(t *testing.T) {
	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	defer func() { _ = n.Close() }()
	check := solidityChecker(t, n)
	tree, err := imt.NewEpoch(300, common.Hash{})
	if err != nil {
		t.Fatal(err)
	}
	var leaves []common.Hash
	for i := range 300 {
		leaf := common.BigToHash(big.NewInt(int64(i + 1)))
		leaves = append(leaves, leaf)
		if err := tree.Append(leaf); err != nil {
			t.Fatal(err)
		}
	}
	root := tree.Root()
	for _, r := range [][2]uint64{{0, 1}, {255, 1}, {251, 13}, {256, 44}, {0, 300}} {
		start, width := r[0], r[1]
		end := start + width - 1
		left, err := tree.Proof(300, start)
		if err != nil {
			t.Fatal(err)
		}
		right, err := tree.Proof(300, end)
		if err != nil {
			t.Fatal(err)
		}
		var aux []common.Hash
		for level := range imt.Depth {
			if (start>>level)&1 == 1 {
				aux = append(aux, left[level])
			}
			if (end>>level)&1 == 0 {
				aux = append(aux, right[level])
			}
		}
		check(false, "range", root, uint64(300), start, leaves[start:end+1], aux)
		check(true, "range", root, uint64(300), start, leaves[start:end+1], aux[:len(aux)-1])
		check(true, "range", root, uint64(300), start, leaves[start:end+1], append(aux, common.Hash{}))
	}
}
