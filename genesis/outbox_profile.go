package genesis

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

// BridgeProfile returns the approved deployments and source parameters.
// The caller receives an independent fee value, including for a zero-price bridge.
func (i *Image) BridgeProfile() (GenericBridge, bool) {
	if i.manifest.GenericBridge == nil {
		return GenericBridge{}, false
	}
	b := *i.manifest.GenericBridge
	b.FixedFeeWei = new(big.Int).Set(b.FixedFeeWei)
	return b, true
}

// OutboxProfile returns the source identity and capacity deployed by this Genesis.
func (i *Image) OutboxProfile() (bridge.SourceDomain, uint64, bool) {
	b := i.manifest.GenericBridge
	if b == nil {
		return bridge.SourceDomain{}, 0, false
	}
	d := b.domain(i.manifest, i.origin, bridge.MetisToEthereum)
	return d, b.EpochCapacity, true
}

// HubProfile returns the approved Ethereum source route for historical openings.
func (i *Image) HubProfile() (BridgeDeployment, bridge.SourceDomain, uint64, bool) {
	b := i.manifest.GenericBridge
	if b == nil {
		return BridgeDeployment{}, bridge.SourceDomain{}, 0, false
	}
	d := b.domain(i.manifest, i.origin, bridge.EthereumToMetis)
	return b.Hub, d, b.EpochCapacity, true
}

// RefundDispatchers returns the approved destination of each direction's terminal receipt.
func (i *Image) RefundDispatchers() (BridgeDeployment, common.Address) {
	return i.manifest.GenericBridge.Receiver, systemAddresses.L2BridgeDispatcher
}

// AcceptedRoute derives the approved historical settlement and Outbox domain from Genesis.
func (i *Image) AcceptedRoute() (checkpoint.AcceptedRoute, bool) {
	b := i.manifest.GenericBridge
	if b == nil {
		return checkpoint.AcceptedRoute{}, false
	}
	return checkpoint.AcceptedRoute{OutboxDomain: i.FrozenExecution().OutboxDomain, Address: b.Settlement.Account, ProxyCodeHash: b.Settlement.CodeHash, Network: i.manifest.Instance, Instance: b.SettlementInstance}, true
}

func (i *Image) RegistryRoute() (checkpoint.RegistryRoute, bool) {
	b := i.manifest.GenericBridge
	if b == nil {
		return checkpoint.RegistryRoute{}, false
	}
	reg := b.HistoryRegistry
	return checkpoint.RegistryRoute{
		Registry: reg.Account, RegistryCodeHash: reg.CodeHash,
		HistoryInstance: b.HistoryInstance,
	}, true
}

// CheckOutboxIdentity binds an execution root to this approved source before a cache lookup.
func (i *Image) CheckOutboxIdentity(root bridge.RootIdentity) error {
	source, capacity, ok := i.OutboxProfile()
	if !ok {
		return errors.New("no approved Outbox")
	}
	if root.SourceDomain != i.FrozenExecution().OutboxDomain || root.OutboxInstanceId != source.OutboxInstanceId || root.BridgeVersion != source.BridgeVersion || root.EpochCapacity != capacity {
		return errors.New("wrong Outbox instance")
	}
	return root.Validate()
}

// VerifyAcceptedRoot checks a direct checkpoint or a sealed epoch against one authenticated Accepted endpoint.
func (i *Image) VerifyAcceptedRoot(post checkpoint.VerifiedAccepted, root bridge.RootIdentity, opening bridge.OutboxOpening) error {
	if !post.Outbox.Present {
		return errors.New("accepted record has no Outbox")
	}
	if post.Outbox.Identity != root.SourceDomain {
		return errors.New("unapproved Outbox domain")
	}
	if err := i.CheckOutboxIdentity(root); err != nil {
		return err
	}
	if root.RootGlobalCount == post.Outbox.Count {
		if root.Root != post.Outbox.Root {
			return errors.New("current Outbox root mismatch")
		}
		return nil
	}
	if root.EpochCount != root.EpochCapacity || root.RootGlobalCount >= post.Outbox.Count {
		return errors.New("not a sealed historical epoch")
	}
	account := i.FrozenExecution().Outbox
	_, err := bridge.VerifyOutboxOpening(post.ExecutionRoot, account, i.CodeHashes()[account], root, opening)
	return err
}
