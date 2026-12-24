package executorrun

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient/simulated"

	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txmanager"
)

func TestPaidRevertIsolation(t *testing.T) {
	node := simulated.NewBackend(nil)
	defer func() { _ = node.Close() }()
	client := node.Client().(txmanager.Chain)
	header, err := client.HeaderByNumber(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	domain := txmanager.Domain{Genesis: header.Hash(), ChainID: big.NewInt(1337), Sender: common.Address{1}}
	root := t.TempDir()
	if err := txmanager.Initialize(t.Context(), root, domain, client, txmanager.View{Block: header}); err != nil {
		t.Fatal(err)
	}
	open := func() *txmanager.Manager {
		m, err := txmanager.Open(root, domain, client, nil)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := open()
	permit := scheduler.Permission{Authorization: common.Hash{1}, Indexed: true}
	generic := bridge.Message{MessageType: bridge.GenericCallKind, ID: common.Hash{2}}
	asset := bridge.Message{MessageType: bridge.AssetTransferKind, ID: common.Hash{3}}
	rec := txmanager.Record{Intent: txmanager.Intent{Messages: []common.Hash{generic.ID, asset.ID}}, Versions: []txmanager.Version{{Hash: common.Hash{4}, Purpose: purpose, Authorization: permit.Authorization}, {Hash: common.Hash{5}, Purpose: txmanager.CancelPurpose}}, Included: &txmanager.Inclusion{Hash: common.Hash{4}, Block: common.Hash{6}, Status: types.ReceiptStatusFailed}}
	check := func(p scheduler.Permission, msg bridge.Message, batch, want bool) {
		t.Helper()
		allowed, err := retryAllowed(m, p, msg, batch)
		if err != nil || allowed != want {
			t.Fatal(msg.ID, batch, allowed, err)
		}
	}
	store := func() {
		t.Helper()
		if err := recordRevert(m, rec); err != nil {
			t.Fatal(err)
		}
	}
	rec.Included.External = true
	store()
	rec.Included.External = false
	rec.Included.Hash = common.Hash{5}
	store()
	rec.Included.Hash = common.Hash{4}
	rec.Included.Status = types.ReceiptStatusSuccessful
	store()
	check(permit, generic, true, true)
	rec.Included.Status = types.ReceiptStatusFailed
	store()
	for _, msg := range []bridge.Message{generic, asset} {
		check(permit, msg, true, false)
		check(permit, msg, false, true)
	}
	rec.Intent.Messages = []common.Hash{generic.ID}
	store()
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = open()
	defer func() { _ = m.Close() }()
	check(permit, generic, true, false)
	check(permit, generic, false, false)
	check(permit, asset, false, true)
	permit.Authorization = common.Hash{7}
	check(permit, generic, false, false)
	permit.Indexed = false
	check(permit, generic, true, false)
	check(permit, generic, false, true)
	permit.Authorization = common.Hash{1}
	check(permit, generic, false, false)
}
