package node

import (
	"bytes"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

// Count the entire authenticated parent inventory independently of the next
// block's access set. Both archived H4 candidates start at this same parent.
func TestSameParentWitnessBound(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	n := installed(t, t.TempDir(), img)
	t.Cleanup(func() { _ = n.Close() })
	paths := make(map[protocol.Hash]struct{})
	for _, row := range img.Records {
		paths[protocol.Hash(row.Path)] = struct{}{}
	}
	inputs := make([]storage.ReplayBundle, 0, 2)
	for _, sample := range []string{"full-block-interval", "state-block-interval"} {
		dir := t.TempDir()
		testarchive.Extract(t, "../spec/testvectors/"+sample+"/history.tar.gz", dir)
		if len(inputs) == 0 {
			if err := n.ReplayDirectory(t.Context(), dir, 3, nil); err != nil {
				t.Fatal(err)
			}
			for h := uint64(1); h <= n.Head().H; h++ {
				b, err := n.ExportBundle(h)
				if err != nil {
					t.Fatal(err)
				}
				var w consensus.Witness
				if err := rlp.DecodeBytes(b.Witness, &w); err != nil {
					t.Fatal(err)
				}
				for _, leaf := range w.Proof.Leaves {
					paths[leaf.Path] = struct{}{}
				}
			}
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		b, err := storage.ReadReplayBundle(root, 4)
		_ = root.Close()
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, b)
	}

	parent := n.Head()
	nodes, codes := map[string]struct{}{}, map[string]struct{}{}
	tries := []*trie.ID{trie.StateTrieID(parent.ExecutionRoot)}
	for i := 0; i < len(tries); i++ {
		tree, err := trie.New(tries[i], n.trie)
		if err != nil {
			t.Fatal(err)
		}
		it, err := tree.NodeIterator(nil)
		if err != nil {
			t.Fatal(err)
		}
		for it.Next(true) {
			if it.Hash() != (common.Hash{}) {
				blob := it.NodeBlob()
				if len(blob) == 0 || crypto.Keccak256Hash(blob) != it.Hash() {
					t.Fatal("parent MPT hash mismatch")
				}
				nodes[string(blob)] = struct{}{}
			}
			if i != 0 || !it.Leaf() {
				continue
			}
			var account types.StateAccount
			if err := rlp.DecodeBytes(it.LeafBlob(), &account); err != nil {
				t.Fatal(err)
			}
			if account.Root != types.EmptyRootHash {
				tries = append(tries, trie.StorageTrieID(parent.ExecutionRoot, common.BytesToHash(it.LeafKey()), account.Root))
			}
			if !bytes.Equal(account.CodeHash, types.EmptyCodeHash[:]) {
				code := rawdb.ReadCode(n.el, common.BytesToHash(account.CodeHash))
				if !bytes.Equal(crypto.Keccak256(code), account.CodeHash) {
					t.Fatal("missing parent code")
				}
				codes[string(code)] = struct{}{}
			}
		}
		if err := it.Error(); err != nil {
			t.Fatal(err)
		}
	}
	encodedList := func(items map[string]struct{}) uint64 {
		var size uint64
		for item := range items {
			size += rlp.StringSize(item)
		}
		return rlp.ListSize(size)
	}
	var headerBytes, headerCount uint64
	for header := n.CurrentHeader(); header != nil; header = n.GetHeaderByHash(header.ParentHash) {
		raw, err := rlp.EncodeToBytes(header)
		if err != nil {
			t.Fatal(err)
		}
		headerBytes += uint64(len(raw))
		headerCount++
	}
	if headerCount != parent.E-img.Execution.Number+1 {
		t.Fatal("incomplete parent header chain")
	}
	codeBytes, nodeBytes := encodedList(codes), encodedList(nodes)
	elBound := rlp.ListSize(rlp.ListSize(headerBytes) + codeBytes + nodeBytes + rlp.ListSize(0))

	// Each non-empty opaque sibling contains a distinct occupied parent leaf.
	// The union of genesis keys and all previously opened keys covers every write.
	const normalPaths = state.MaxFrontierLeaves
	maxLeafRLP := rlp.ListSize(2*rlp.ListSize(32) + rlp.ListSize(uint64(state.MaxOpenedValueBytes)))
	const emptyLeafRLP = 69 // two 32-byte strings and empty data, list prefix included
	// The parent inventory pays for either an opened non-empty preimage
	// or an opaque sibling. Maximize over their possible split.
	occupied := uint64(len(paths))
	var frontierBound uint64
	for opened := uint64(0); opened <= min(occupied, normalPaths); opened++ {
		leaves := normalPaths*emptyLeafRLP + opened*(maxLeafRLP-emptyLeafRLP)
		// A byte string of length zero or >= 2 has the same encoded
		// size as a list with that content length. Helpers are 32-byte words.
		helpers := rlp.ListSize(32 * (occupied - opened))
		bitmap := rlp.ListSize(normalPaths * 32) // at most 256 bits per path
		frontierBound = max(frontierBound, rlp.ListSize(rlp.ListSize(leaves)+bitmap+helpers))
	}
	snapshot, err := consensus.NativeValues(*n.native)
	if err != nil {
		t.Fatal(err)
	}
	snapshotBytes, err := rlp.EncodeToBytes(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	parentBytes, err := rlp.EncodeToBytes(parent)
	if err != nil {
		t.Fatal(err)
	}
	total := rlp.ListSize(uint64(len(parentBytes)+len(snapshotBytes)) + frontierBound + elBound)
	if total > 8<<20 {
		t.Fatalf("parent inventory bound exceeds Witness field: %d", total)
	}
	t.Logf("parent=%s nativePathInventory=%d frontierBound=%d codeList=%d (%d codes) stateList=%d (%d nodes) headerList=%d elBound=%d witnessBound=%d", parent.BlockID, len(paths), frontierBound, codeBytes, len(codes), nodeBytes, len(nodes), rlp.ListSize(headerBytes), elBound, total)
	successors := make(map[common.Hash]bool)
	for _, b := range inputs {
		head, err := n.VerifyWitness(t.Context(), b.Record, b.Witness)
		if err != nil || head.H != parent.H+1 {
			t.Fatal("signed successor verification", err)
		}
		if successors[head.BlockID] {
			t.Fatal("expected distinct signed candidates")
		}
		successors[head.BlockID] = true
		var w consensus.Witness
		if err := rlp.DecodeBytes(b.Witness, &w); err != nil {
			t.Fatal(err)
		}
		for c := range w.EL.Codes {
			if _, ok := codes[c]; !ok {
				t.Fatal("candidate uses code outside parent inventory")
			}
		}
		for v := range w.EL.State {
			if _, ok := nodes[v]; !ok {
				t.Fatal("candidate uses MPT node outside parent inventory")
			}
		}
		withPreimage := 0
		for _, leaf := range w.Proof.Leaves {
			if len(leaf.Data) != 0 {
				withPreimage++
			}
		}
		frontierBytes, err := rlp.EncodeToBytes(&w.Proof)
		if err != nil {
			t.Fatal(err)
		}
		elBytes, err := rlp.EncodeToBytes(w.EL)
		if err != nil {
			t.Fatal(err)
		}
		if uint64(len(frontierBytes)) > frontierBound || uint64(len(elBytes)) > elBound {
			t.Fatalf("component exceeds bound: frontier=%d EL=%d", len(frontierBytes), len(elBytes))
		}
		if len(w.Proof.Helpers)%32 != 0 || withPreimage+len(w.Proof.Helpers)/32 > len(paths) || len(w.Proof.Leaves) > normalPaths || uint64(len(b.Witness)) > total {
			t.Fatal("candidate exceeds derived bound")
		}
	}
}
