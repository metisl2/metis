package executorrun

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestHistoricalOutboxOpening(t *testing.T) {
	for _, tc := range []struct {
		name             string
		count, rootCount uint64
		sealed           bool
	}{
		{"active full epoch", 3, 3, false},
		{"sealed epoch", 6, 3, true},
		{"closed partial epoch", 2, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := bridge.RootIdentity{SourceDomain: common.Hash{1}, EpochCapacity: 3, EpochCount: tc.rootCount,
				RootGlobalCount: tc.rootCount, Root: common.Hash{2}}
			outbox, code := common.Address{3}, common.Hash{4}
			state, opening := outboxProof(t, outbox, code, root, tc.count, tc.sealed)
			got, err := verifyOutboxOpening(state, outbox, code, root, opening)
			if err != nil || got != tc.count {
				t.Fatalf("historical opening = %d, %v; want %d", got, err, tc.count)
			}
			bad := opening
			bad.Count = slices.Clone(opening.Count)
			slices.Reverse(bad.Count)
			if _, err := verifyOutboxOpening(state, outbox, code, root, bad); err == nil {
				t.Fatal("accepted reversed MPT nodes")
			}
			bad.Root = append(slices.Clone(opening.Root), opening.Root[0])
			bad.Count = opening.Count
			if _, err := verifyOutboxOpening(state, outbox, code, root, bad); err == nil {
				t.Fatal("accepted extra MPT node")
			}
			if _, err := verifyOutboxOpening(state, outbox, common.Hash{5}, root, opening); err == nil {
				t.Fatal("accepted wrong Outbox code")
			}
			root.Root[0] ^= 1
			if _, err := verifyOutboxOpening(state, outbox, code, root, opening); err == nil {
				t.Fatal("accepted wrong epoch root")
			}
		})
	}
}

func outboxProof(t *testing.T, outbox common.Address, code common.Hash, root bridge.RootIdentity, count uint64, sealed bool) (common.Hash, publication.OutboxOpening) {
	t.Helper()
	db := triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil)
	t.Cleanup(func() { _ = db.Close() })
	storage := trie.NewEmpty(db)
	prove := func(tr *trie.Trie, key []byte) [][]byte {
		var path trienode.ProofList
		if err := tr.Prove(crypto.Keccak256(key), &path); err != nil {
			t.Fatal(err)
		}
		nodes := make([][]byte, len(path))
		for i, n := range path {
			nodes[i] = n
		}
		return nodes
	}
	word := func(n uint64) []byte { return common.LeftPadBytes(binary.BigEndian.AppendUint64(nil, n), 32) }
	domain := crypto.Keccak256Hash([]byte("METIS_OUTBOX_TREE_V1"))
	countKey := crypto.Keccak256Hash(domain[:], root.SourceDomain[:])
	var slot uint256.Int
	slot.SetBytes(countKey[:])
	if sealed {
		slot.AddUint64(&slot, 35)
		base := slot.Bytes32()
		slot.SetBytes(crypto.Keccak256(word(root.Epoch), base[:]))
	} else {
		slot.AddUint64(&slot, 2)
	}
	rootKey := slot.Bytes32()
	packed := append(binary.BigEndian.AppendUint64(nil, count), binary.BigEndian.AppendUint64(nil, root.EpochCapacity)...)
	for _, entry := range []struct{ key, value []byte }{{countKey[:], packed}, {rootKey[:], root.Root[:]}} {
		raw, err := rlp.EncodeToBytes(bytes.TrimLeft(entry.value, "\x00"))
		if err != nil {
			t.Fatal(err)
		}
		storage.MustUpdate(crypto.Keccak256(entry.key), raw)
	}
	state := trie.NewEmpty(db)
	account, err := rlp.EncodeToBytes(&types.StateAccount{Balance: new(uint256.Int), Root: storage.Hash(), CodeHash: code[:]})
	if err != nil {
		t.Fatal(err)
	}
	state.MustUpdate(crypto.Keccak256(outbox[:]), account)
	return state.Hash(), publication.OutboxOpening{
		Account: prove(state, outbox[:]), Count: prove(storage, countKey[:]), Root: prove(storage, rootKey[:]),
	}
}

type testOutboxProofRPC struct {
	proof  checkpoint.AccountOpening
	block  common.Hash
	outbox common.Address
	error  error
	calls  atomic.Int64
}

func (p *testOutboxProofRPC) GetProof(_ context.Context, account common.Address, keys []common.Hash, at rpc.BlockNumberOrHash) (checkpoint.AccountOpening, error) {
	p.calls.Add(1)
	if account != p.outbox || len(keys) != 2 || len(p.proof.StorageProof) != 2 || keys[0] != p.proof.StorageProof[0].Key ||
		keys[1] != p.proof.StorageProof[1].Key || at.BlockHash == nil || *at.BlockHash != p.block || !at.RequireCanonical {
		return checkpoint.AccountOpening{}, errors.New("unexpected Outbox proof request")
	}
	return p.proof, p.error
}

func TestHistoricalOutboxArchiveFallback(t *testing.T) {
	id := bridge.RootIdentity{SourceDomain: common.Hash{1}, EpochCapacity: 3, EpochCount: 3, RootGlobalCount: 3, Root: common.Hash{2}}
	outbox, code, block := common.Address{3}, common.Hash{4}, common.Hash{5}
	state, opening := outboxProof(t, outbox, code, id, 6, true)
	var post checkpoint.VerifiedAccepted
	post.ExecutionHash, post.ExecutionRoot = block, state
	serve := func(failure error) (string, *testOutboxProofRPC) {
		target := &testOutboxProofRPC{outbox: outbox, block: block, error: failure}
		var proof checkpoint.AccountOpening
		convert := func(nodes [][]byte) []hexutil.Bytes {
			raw := make([]hexutil.Bytes, len(nodes))
			for i, node := range nodes {
				raw[i] = node
			}
			return raw
		}
		tree := bridge.OutboxTreeSlot(id.SourceDomain)
		proof.AccountProof = convert(opening.Account)
		proof.StorageProof = append(proof.StorageProof,
			struct {
				Key   common.Hash
				Proof []hexutil.Bytes
			}{tree, convert(opening.Count)},
			struct {
				Key   common.Hash
				Proof []hexutil.Bytes
			}{bridge.OutboxRootSlot(tree, id.Epoch, true), convert(opening.Root)},
		)
		target.proof = proof
		server := rpc.NewServer()
		if err := server.RegisterName("eth", target); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(server.Stop)
		http := httptest.NewServer(server)
		t.Cleanup(http.Close)
		return http.URL, target
	}
	primary, unavailable := serve(errors.New("pruned state"))
	archive, available := serve(nil)
	bundle := demandBundle{accepted: post, outbox: outbox, outboxCode: code}
	if _, err := bundle.openHistorical(t.Context(), proofConfig{RPC: primary, ArchiveRPC: archive}, id, 6, true); err != nil || unavailable.calls.Load() != 1 || available.calls.Load() != 1 {
		t.Fatalf("primary %d, Archive %d: %v", unavailable.calls.Load(), available.calls.Load(), err)
	}
}
