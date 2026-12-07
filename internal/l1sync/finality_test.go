package l1sync

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"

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
			state := trie.NewEmpty(db)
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
			approval := layout
			approval.RegistryCodeHash = tc.checkCode
			ok, err := verifyRegistryOpening(state.Hash(), approval, slot, proof)
			if ok != tc.want || tc.errorMatch == "" && err != nil || tc.errorMatch != "" && (err == nil || !strings.Contains(err.Error(), tc.errorMatch)) {
				t.Fatalf("registered %v, error %v", ok, err)
			}
			if _, err := verifyRegistryOpening(common.Hash{11}, approval, slot, proof); err == nil {
				t.Fatal("registration proof opened under a different execution root")
			}
		})
	}
}
