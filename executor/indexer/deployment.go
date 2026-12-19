package indexer

import (
	"errors"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source/checkpoint"
)

// Open authenticated the account at the approved address under the historical
// state root. ProxyAdmin governance controls implementation compatibility.
func checkProxy(account *checkpoint.OpenedAccount, route genesis.BridgeDeployment) error {
	if account == nil || account.CodeHash != route.CodeHash {
		return errors.New("unapproved historical bridge proxy")
	}
	return nil
}
