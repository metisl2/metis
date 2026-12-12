package rpc_test

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient/gethclient"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"

	"github.com/metisl2/metis/genesis"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

func TestRPCProofAgainstGenesis(t *testing.T) {
	_, n := walletNode(t)
	defer func() { _ = n.Close() }()
	p, err := txpool.New(n.InstalledView, common.Address{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	s, err := metisrpc.NewServer(n.InstalledView, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	client := rpc.DialInProc(s)
	defer client.Close()
	verify := func(root common.Hash, key []byte, nodes []string) []byte {
		t.Helper()
		var path trienode.ProofList
		for _, node := range nodes {
			path = append(path, common.FromHex(node))
		}
		value, err := trie.VerifyProof(root, crypto.Keccak256(key), path.Set())
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	// OpenZeppelin Ownable stores L2OperationsVault's owner in slot zero.
	_, token := genesis.FeeVaultAddresses()
	manifest, err := genesis.ReadManifest("../spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	want := common.BytesToHash(manifest.OperationsVaultOwner[:])
	present, missing := common.Hash{}, crypto.Keccak256Hash([]byte("unknown storage slot"))
	if want == (common.Hash{}) {
		t.Fatal("Genesis Operations Vault Owner missing")
	}
	const shortSlot = "0x0"
	result, err := gethclient.New(client).GetProof(t.Context(), token, []string{present.Hex(), missing.Hex(), shortSlot}, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := n.CurrentHeader().Root
	var account types.StateAccount
	if err := rlp.DecodeBytes(verify(root, token[:], result.AccountProof), &account); err != nil {
		t.Fatal(err)
	}
	if account.Root != result.StorageHash || account.Nonce != result.Nonce || account.Balance.ToBig().Cmp(result.Balance) != 0 || !bytes.Equal(account.CodeHash, result.CodeHash[:]) {
		t.Fatal("account fields differ from authenticated leaf")
	}

	raw := verify(account.Root, present[:], result.StorageProof[0].Proof)
	var stored []byte
	if err := rlp.DecodeBytes(raw, &stored); err != nil || new(big.Int).SetBytes(stored).Cmp(want.Big()) != 0 || result.StorageProof[0].Value.Cmp(want.Big()) != 0 {
		t.Fatal("included storage differs from Genesis", err)
	}
	if raw := verify(account.Root, missing[:], result.StorageProof[1].Proof); raw != nil || result.StorageProof[1].Value.Sign() != 0 {
		t.Fatal("missing slot returned a value")
	}
	full, short := result.StorageProof[0], result.StorageProof[2]
	if full.Key != present.Hex() || short.Key != shortSlot || short.Value.Cmp(want.Big()) != 0 ||
		!bytes.Equal(verify(account.Root, present[:], short.Proof), raw) {
		t.Fatal("short and full storage keys did not open the same slot")
	}
	for _, key := range []string{present.Hex(), shortSlot} {
		var value common.Hash
		if err := client.CallContext(t.Context(), &value, "eth_getStorageAt", token, key); err != nil || value != want {
			t.Fatalf("storage at %q: %s, want %s (%v)", key, value, want, err)
		}
	}
	absent := common.HexToAddress("0x123456")
	missingAccount, err := gethclient.New(client).GetProof(t.Context(), absent, []string{"0x0"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if raw := verify(root, absent[:], missingAccount.AccountProof); raw != nil || len(missingAccount.StorageProof[0].Proof) != 0 {
		t.Fatal("missing account returned a leaf")
	}
}
