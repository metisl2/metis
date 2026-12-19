package indexer

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestGovernedBridgeProxy(t *testing.T) {
	x, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	batch := x.db.NewBatch()
	defer func() { _ = batch.Close() }()
	domain := indexCase(t).domain
	domain.Direction = bridge.EthereumToMetis
	id, err := domain.Hash()
	if err != nil {
		t.Fatal(err)
	}
	route := genesis.BridgeDeployment{Account: common.Address{1}, CodeHash: common.Hash{2}}
	treeSlot, rootSlot := hubKeys(id)
	const capacity = 3
	var frontier imt.Frontier
	empty := frontier.Root(0, common.Hash{})
	account := checkpoint.OpenedAccount{CodeHash: route.CodeHash, Words: map[common.Hash]common.Hash{
		treeSlot: common.BigToHash(big.NewInt(capacity)), rootSlot: empty,
	}}
	materials := ethereumBlock{Header: &types.Header{Number: big.NewInt(1)}}
	var current ethereumPosition
	index := func() error { return materials.indexHub(batch, &current, &account, route, domain, id, capacity) }
	if err = index(); err != nil {
		t.Fatal(err)
	}
	original := current.Root
	upgraded := crypto.Keccak256Hash([]byte("Upgraded(address)"))
	for _, implementation := range []byte{3, 4, 3} {
		materials.Header.Number.Add(materials.Header.Number, big.NewInt(1))
		materials.Receipts = types.Receipts{{Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{
			{Address: route.Account, Topics: []common.Hash{upgraded, common.BytesToHash([]byte{implementation})}},
		}}}
		if err = index(); err != nil || current.Root != original {
			t.Fatalf("upgrade lost active tree: %v", err)
		}
	}
	account.CodeHash = common.Hash{5}
	if index() == nil {
		t.Fatal("accepted a different proxy runtime")
	}
	account.CodeHash = route.CodeHash
	account.Words[rootSlot] = common.Hash{6}
	if index() == nil {
		t.Fatal("accepted changed root without matching messages")
	}
	account.Words[rootSlot] = empty
	account.Words[treeSlot] = common.BigToHash(big.NewInt(capacity + 1))
	if index() == nil {
		t.Fatal("accepted changed epoch capacity")
	}
}
