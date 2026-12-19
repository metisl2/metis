package indexer

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/genesis"
)

func TestFixedBridgeImplementations(t *testing.T) {
	hub := genesis.BridgeProxy{Proxy: genesis.BridgeDeployment{Account: common.Address{1}}, Implementation: genesis.BridgeDeployment{Account: common.Address{2}}}
	dispatcher := genesis.BridgeProxy{Proxy: genesis.BridgeDeployment{Account: common.Address{3}}, Implementation: genesis.BridgeDeployment{Account: common.Address{4}}}
	event := func(proxy, implementation common.Address) *types.Log {
		return &types.Log{Address: proxy, Topics: []common.Hash{upgradedEvent, common.BytesToHash(implementation[:])}}
	}
	receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{
		event(hub.Proxy.Account, hub.Implementation.Account),
		event(dispatcher.Proxy.Account, dispatcher.Implementation.Account),
		event(common.Address{5}, common.Address{6}),
	}}
	if err := checkDeployments(types.Receipts{receipt}, hub, dispatcher); err != nil {
		t.Fatal(err)
	}
	for _, route := range []genesis.BridgeProxy{hub, dispatcher} {
		receipt.Logs = []*types.Log{
			event(route.Proxy.Account, common.Address{7}),
			event(route.Proxy.Account, route.Implementation.Account),
		}
		if err := checkDeployments(types.Receipts{receipt}, hub, dispatcher); err == nil {
			t.Fatalf("accepted temporary implementation change on %s", route.Proxy.Account)
		}
	}
}
