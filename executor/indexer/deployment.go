package indexer

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/genesis"
)

var upgradedEvent = crypto.Keccak256Hash([]byte("Upgraded(address)"))

// Proxy creation also emits Upgraded. Only the implementation pinned by
// Genesis is valid, including when several changes occur in one block.
func checkDeployments(receipts types.Receipts, hub, dispatcher genesis.BridgeProxy) error {
	for _, r := range receipts {
		for _, l := range r.Logs {
			if len(l.Topics) == 0 || l.Topics[0] != upgradedEvent {
				continue
			}
			var expected common.Address
			switch l.Address {
			case hub.Proxy.Account:
				expected = hub.Implementation.Account
			case dispatcher.Proxy.Account:
				expected = dispatcher.Implementation.Account
			default:
				continue
			}
			if r.Status != types.ReceiptStatusSuccessful || len(l.Topics) != 2 || l.Topics[1] != common.BytesToHash(expected[:]) || len(l.Data) != 0 {
				return errors.New("unapproved Ethereum bridge implementation change")
			}
		}
	}
	return nil
}
