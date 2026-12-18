package l1sync

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
)

func TestSettlementFinalizedRegistration(t *testing.T) {
	t.Parallel()
	id := common.Hash{3}
	slot := checkpoint.RegistrationSlot(id)
	code := crypto.Keccak256Hash([]byte("approved registry"))
	address := common.Address{2}
	var layout route
	layout.Registry, layout.RegistryCodeHash = address, code
	impl := common.Address{5}
	implCode := crypto.Keccak256Hash([]byte("approved implementation"))
	layout.RegistryImplementation, layout.RegistryImplementationCodeHash = impl, implCode
	for _, tc := range []struct {
		name       string
		write      bool
		proofSlot  common.Hash
		checkCode  common.Hash
		want       bool
		errorMatch string
	}{
		{"registered", true, slot, code, true, ""},
		{"absent in finalized state", false, slot, code, false, ""},
		{"different checkpoint", true, common.Hash{4}, code, false, ""},
		{"unapproved registry", true, slot, common.Hash{9}, false, "HistoryRegistry code differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil)
			defer func() { _ = db.Close() }()
			storage := trie.NewEmpty(db)
			if tc.write {
				if err := storage.Update(crypto.Keccak256(slot[:]), []byte{1}); err != nil {
					t.Fatal(err)
				}
			}
			if err := storage.Update(crypto.Keccak256(checkpoint.ImplementationSlot[:]), append([]byte{0x94}, impl[:]...)); err != nil {
				t.Fatal(err)
			}
			state := trie.NewEmpty(db)
			iraw, _ := rlp.EncodeToBytes(&types.StateAccount{Balance: new(uint256.Int), Root: types.EmptyRootHash, CodeHash: implCode[:]})
			if err := state.Update(crypto.Keccak256(impl[:]), iraw); err != nil {
				t.Fatal(err)
			}
			account := types.StateAccount{Balance: new(uint256.Int), Root: storage.Hash(), CodeHash: code[:]}
			raw, err := rlp.EncodeToBytes(&account)
			if err != nil {
				t.Fatal(err)
			}
			if err := state.Update(crypto.Keccak256(address[:]), raw); err != nil {
				t.Fatal(err)
			}
			open := func(tr *trie.Trie, key []byte) []hexutil.Bytes {
				var nodes trienode.ProofList
				if err := tr.Prove(crypto.Keccak256(key), &nodes); err != nil {
					t.Fatal(err)
				}
				proof := make([]hexutil.Bytes, len(nodes))
				for i, node := range nodes {
					proof[i] = hexutil.Bytes(node)
				}
				return proof
			}
			proof := checkpoint.AccountOpening{AccountProof: open(state, address[:])}
			proof.StorageProof = append(proof.StorageProof, struct {
				Key   common.Hash
				Proof []hexutil.Bytes
			}{tc.proofSlot, open(storage, tc.proofSlot[:])})
			proof.StorageProof = append(proof.StorageProof, struct {
				Key   common.Hash
				Proof []hexutil.Bytes
			}{checkpoint.ImplementationSlot, open(storage, checkpoint.ImplementationSlot[:])})
			pair := checkpoint.RegistryOpening{Proxy: proof, Implementation: checkpoint.AccountOpening{AccountProof: open(state, impl[:])}}
			approval := layout
			approval.RegistryCodeHash = tc.checkCode
			ok, err := approval.Verify(state.Hash(), slot, pair)
			if ok != tc.want || tc.errorMatch == "" && err != nil || tc.errorMatch != "" && (err == nil || !strings.Contains(err.Error(), tc.errorMatch)) {
				t.Fatalf("registered %v, error %v", ok, err)
			}
			if _, err := approval.Verify(common.Hash{11}, slot, pair); err == nil {
				t.Fatal("registration proof opened under a different execution root")
			}
			if tc.want {
				upgraded := layout.RegistryRoute
				upgraded.RegistryUpgrade = checkpoint.RegistryUpgrade{ActivationBlock: 100, Implementation: impl, CodeHash: implCode}
				upgraded.RegistryImplementation = common.Address{9}
				if _, err := upgraded.At(99).Verify(state.Hash(), slot, pair); err == nil {
					t.Fatal("premature Registry implementation")
				}
				if ok, err := upgraded.At(100).Verify(state.Hash(), slot, pair); err != nil || !ok {
					t.Fatal("approved Registry implementation rejected", err)
				}
				approval.RegistryImplementationCodeHash = code
				if _, err := approval.Verify(state.Hash(), slot, pair); err == nil {
					t.Fatal("accepted unapproved implementation")
				}
				approval = layout
				mixed := pair
				other := trie.NewEmpty(db)
				if err := other.Update(crypto.Keccak256(impl[:]), iraw); err != nil {
					t.Fatal(err)
				}
				mixed.Implementation.AccountProof = open(other, impl[:])
				if _, err := approval.Verify(state.Hash(), slot, mixed); err == nil {
					t.Fatal("accepted implementation opening from a different state")
				}
				pair.Proxy.StorageProof = pair.Proxy.StorageProof[:1]
				if _, err := approval.Verify(state.Hash(), slot, pair); err == nil {
					t.Fatal("accepted registration without implementation slot")
				}
			}
		})
	}
}

func TestRegistryFinalityConflict(t *testing.T) {
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	s := &Sync{db: db, node: openTestSettlementNode(t), finalized: make(map[uint64]finalizedRecord)}
	if err := s.restore(); err != nil {
		t.Fatal(err)
	}
	anchor := l1source.Anchor{Number: 10, Execution: common.Hash{1}}
	proof := finalityProof{L1: l1source.Anchor{Number: 10, Execution: common.Hash{2}}}
	var r finalizedRecord
	r.Range.ID, r.Range.RegisteredID = common.Hash{3}, common.Hash{4}
	r.Range.Head.H = 7
	if err := s.retainFinalized(anchor, r, proof); !errors.Is(err, l1source.ErrFinalityConflict) || !s.node.History().Halted() || len(s.finalized) != 0 {
		t.Fatal("conflicting registration advanced settlement", err)
	}
	raw, err := db.Get([]byte(finalityConflictKey))
	if err != nil || !bytes.Contains(raw, []byte(anchor.Execution.Hex())) || !bytes.Contains(raw, []byte(proof.L1.Execution.Hex())) {
		t.Fatal("missing conflicting execution anchors", err)
	}
	s.node = openTestSettlementNode(t)
	if err := s.restore(); err == nil || !s.node.History().Halted() {
		t.Fatal("lost settlement halt after reopening", err)
	}
}
