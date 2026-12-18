package indexer

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/genesis"
)

// DeploymentUpgrade is an operator-approved compatible implementation and its
// canonical activation transaction. Authorization itself never authenticates the chain.
type DeploymentUpgrade struct {
	Proxy, Implementation                   common.Address
	Previous                                genesis.BridgeDeployment
	NewCodeHash, TransactionHash, BlockHash common.Hash
	BlockNumber                             uint64
}

func deploymentKey(network common.Hash, addr common.Address) []byte {
	return append(append([]byte("e2m/deployment/"), network[:]...), addr[:]...)
}

// ApproveUpgrade binds a reviewed deployment to this exact Genesis. At and
// after activation the index still verifies finalized receipts and storage.
func (x *Index) ApproveUpgrade(image *genesis.Image, u DeploymentUpgrade) error {
	hub, _, _, ok := image.HubProfile(u.BlockNumber)
	if !ok {
		return errors.New("no bridge deployment")
	}
	receiver, _ := image.RefundDispatchers()
	route := hub
	if u.Proxy != hub.Proxy.Account {
		route = receiver
		if image.ReceiverAt(u.BlockNumber).Implementation != (genesis.BridgeDeployment{Account: u.Implementation, CodeHash: u.NewCodeHash}) {
			return errors.New("receiver implementation not authorized at this L1 height")
		}
	}
	if u.Proxy != route.Proxy.Account || u.Implementation == (common.Address{}) || u.NewCodeHash == (common.Hash{}) || u.BlockHash == (common.Hash{}) || u.TransactionHash == (common.Hash{}) || u.BlockNumber <= image.Anchor().Number {
		return errors.New("invalid bridge deployment approval")
	}
	x.ethereumMu.Lock()
	defer x.ethereumMu.Unlock()
	network := image.Commitments.GenesisBlockID
	previous, _, err := x.deploymentAt(network, route, u.BlockNumber-1)
	if err != nil {
		return err
	}
	if previous.Implementation != u.Previous {
		return errors.New("approved upgrade previous implementation differs")
	}
	return x.storeUpgrade(network, u)
}

func (x *Index) storeUpgrade(network common.Hash, u DeploymentUpgrade) error {
	prefix := deploymentKey(network, u.Proxy)
	k := binary.BigEndian.AppendUint64(bytes.Clone(prefix), u.BlockNumber)
	b, err := json.Marshal(u)
	if err != nil {
		return err
	}
	existing, err := x.get(k)
	if err == nil {
		if bytes.Equal(b, existing) {
			return nil
		}
		return errors.New("conflicting deployment approval")
	}
	if !errors.Is(err, pebble.ErrNotFound) {
		return err
	}
	if _, err = x.EthereumAt(u.BlockNumber); err == nil {
		return errors.New("cannot add a new deployment approval to already indexed history")
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return err
	}
	// A later approval may already rely on the implementation at its parent.
	it, err := x.db.NewIter(nil)
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	if it.SeekGE(k) && bytes.HasPrefix(it.Key(), prefix) {
		var next DeploymentUpgrade
		if err = json.Unmarshal(it.Value(), &next); err != nil {
			return err
		}
		if next.Previous != (genesis.BridgeDeployment{Account: u.Implementation, CodeHash: u.NewCodeHash}) {
			return errors.New("deployment differs from the previous implementation approved for the next upgrade")
		}
	}
	if err = it.Error(); err != nil {
		return err
	}
	return x.db.Set(k, b, pebble.Sync)
}

func (x *Index) deploymentAt(network common.Hash, route genesis.BridgeProxy, n uint64) (genesis.BridgeProxy, *DeploymentUpgrade, error) {
	prefix := deploymentKey(network, route.Proxy.Account)
	key := binary.BigEndian.AppendUint64(bytes.Clone(prefix), n)
	it, err := x.db.NewIter(&pebble.IterOptions{LowerBound: prefix})
	if err != nil {
		return route, nil, err
	}
	defer func() { _ = it.Close() }()
	if !it.SeekLT(append(key, 0)) {
		return route, nil, it.Error()
	}
	if !bytes.HasPrefix(it.Key(), prefix) {
		return route, nil, nil
	}
	var u DeploymentUpgrade
	if err = json.Unmarshal(it.Value(), &u); err != nil {
		return route, nil, err
	}
	route.Implementation = genesis.BridgeDeployment{Account: u.Implementation, CodeHash: u.NewCodeHash}
	if n != u.BlockNumber {
		return route, nil, nil
	}
	return route, &u, nil
}

var upgradedEvent = crypto.Keccak256Hash([]byte("Upgraded(address)"))

func checkDeploymentChange(h *types.Header, txs types.Transactions, receipts types.Receipts, route genesis.BridgeProxy, u *DeploymentUpgrade) error {
	seen := false
	for i, r := range receipts {
		for _, l := range r.Logs {
			if l.Address != route.Proxy.Account || len(l.Topics) == 0 || l.Topics[0] != upgradedEvent {
				continue
			}
			if r.Status != types.ReceiptStatusSuccessful || len(l.Topics) != 2 || l.Topics[1] != common.BytesToHash(route.Implementation.Account[:]) || len(l.Data) != 0 {
				return errors.New("unapproved Ethereum bridge implementation change")
			}
			if u == nil {
				continue
			}
			if seen || h.Hash() != u.BlockHash || txs[i].Hash() != u.TransactionHash { // #nosec G602 -- indexRefunds verified equal transaction and receipt lengths.
				return errors.New("approved Ethereum bridge upgrade transaction mismatch")
			}
			seen = true
		}
	}
	if u != nil && !seen {
		return errors.New("missing approved Ethereum bridge upgrade receipt")
	}
	return nil
}
