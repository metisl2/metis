package genesis

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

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
func (i *Image) HubProfile() (BridgeProxy, bridge.SourceDomain, uint64, bool) {
	b := i.manifest.GenericBridge
	if b == nil {
		return BridgeProxy{}, bridge.SourceDomain{}, 0, false
	}
	d := b.domain(i.manifest, i.origin, bridge.EthereumToMetis)
	return b.Hub, d, b.EpochCapacity, true
}

// RefundDispatchers returns the approved destination of each direction's terminal receipt.
func (i *Image) RefundDispatchers() (BridgeProxy, common.Address) {
	return i.manifest.GenericBridge.Receiver, systemAddresses.L2BridgeDispatcher
}

// AcceptedRoute derives the approved historical settlement and Outbox domain from Genesis.
func (i *Image) AcceptedRoute() (checkpoint.AcceptedRoute, bool) {
	b := i.manifest.GenericBridge
	if b == nil {
		return checkpoint.AcceptedRoute{}, false
	}
	return checkpoint.AcceptedRoute{OutboxDomain: i.FrozenExecution().OutboxDomain, Address: b.Settlement.Proxy.Account, ProxyCodeHash: b.Settlement.Proxy.CodeHash, Implementation: b.Settlement.Implementation.Account, ImplementationCodeHash: b.Settlement.Implementation.CodeHash, Network: i.manifest.Instance, Instance: b.SettlementInstance, SettlementProfile: b.SettlementProfile}, true
}

func (i *Image) RegistryRoute() (checkpoint.RegistryRoute, bool) {
	b := i.manifest.GenericBridge
	if b == nil {
		return checkpoint.RegistryRoute{}, false
	}
	reg := b.HistoryRegistry
	return checkpoint.RegistryRoute{
		Registry: reg.Proxy.Account, RegistryCodeHash: reg.Proxy.CodeHash,
		RegistryImplementation: reg.Implementation.Account, RegistryImplementationCodeHash: reg.Implementation.CodeHash,
		HistoryInstance: b.HistoryInstance, HistoryProfile: b.HistoryProfile,
	}, true
}

// VerifyAcceptedRoot checks a direct checkpoint or a sealed epoch against one authenticated Accepted endpoint.
func (i *Image) VerifyAcceptedRoot(post checkpoint.VerifiedAccepted, root bridge.RootIdentity, opening bridge.OutboxOpening) error {
	source, capacity, ok := i.OutboxProfile()
	if !ok || !post.Outbox.Present {
		return errors.New("accepted record has no Outbox")
	}
	domain, err := source.Hash()
	if err != nil || domain != post.Outbox.Identity {
		return errors.New("unapproved Outbox domain")
	}
	if root.SourceDomain != domain || root.OutboxInstanceId != source.OutboxInstanceId || root.CommitmentVersion != source.CommitmentVersion || root.EpochCapacity != capacity {
		return errors.New("wrong Outbox profile")
	}
	if root.RootGlobalCount == post.Outbox.Count {
		if root.Root != post.Outbox.Root {
			return errors.New("current Outbox root mismatch")
		}
		return nil
	}
	if root.EpochCount != capacity || root.RootGlobalCount >= post.Outbox.Count {
		return errors.New("not a sealed historical epoch")
	}
	account := i.FrozenExecution().Outbox
	_, err = bridge.VerifyOutboxOpening(post.ExecutionRoot, account, i.CodeHashes()[account], root, opening)
	return err
}
