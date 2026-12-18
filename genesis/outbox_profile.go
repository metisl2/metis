package genesis

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

// OutboxProfile returns the source identity and capacity deployed by this Genesis at E.
func (i *Image) OutboxProfile(e uint64) (bridge.SourceDomain, uint64, bool) {
	b := i.manifest.GenericBridge
	if b == nil {
		return bridge.SourceDomain{}, 0, false
	}
	d := b.domain(i.manifest, i.origin, bridge.MetisToEthereum)
	if transition := b.L2Transition; transition.ActivationBlock != 0 && e >= transition.ActivationBlock {
		d.OutboxInstanceId = transition.SuccessorInstance
		return d, transition.SuccessorCapacity, true
	}
	return d, b.EpochCapacity, true
}

// HubProfile returns the approved Ethereum source route at a historical L1 height.
func (i *Image) HubProfile(height uint64) (BridgeProxy, bridge.SourceDomain, uint64, bool) {
	b := i.manifest.GenericBridge
	if b == nil {
		return BridgeProxy{}, bridge.SourceDomain{}, 0, false
	}
	d := b.domain(i.manifest, i.origin, bridge.EthereumToMetis)
	if t := b.L1Transition; t.ActivationBlock != 0 && height >= t.ActivationBlock {
		d.OutboxInstanceId = t.SuccessorInstance
		return b.Hub, d, t.SuccessorCapacity, true
	}
	return b.Hub, d, b.EpochCapacity, true
}

// RefundDispatchers returns the approved destination of each direction's terminal receipt.
func (i *Image) RefundDispatchers() (BridgeProxy, common.Address) {
	return i.manifest.GenericBridge.Receiver, systemAddresses.L2BridgeDispatcher
}

// AcceptedRoute derives the approved historical settlement and Outbox schedule from Genesis.
func (i *Image) AcceptedRoute() (checkpoint.AcceptedRoute, bool) {
	b := i.manifest.GenericBridge
	if b == nil {
		return checkpoint.AcceptedRoute{}, false
	}
	return checkpoint.AcceptedRoute{OutboxSchedule: i.FrozenExecution().OutboxSchedule, Address: b.Settlement.Proxy.Account, ProxyCodeHash: b.Settlement.Proxy.CodeHash, Implementation: b.Settlement.Implementation.Account, ImplementationCodeHash: b.Settlement.Implementation.CodeHash, Network: i.manifest.Instance, Instance: b.SettlementInstance, SettlementProfile: b.SettlementProfile}, true
}

func (i *Image) RegistryRoute() (checkpoint.RegistryRoute, bool) {
	b := i.manifest.GenericBridge
	if b == nil {
		return checkpoint.RegistryRoute{}, false
	}
	reg := b.HistoryRegistry
	u := b.RegistryUpgrade
	return checkpoint.RegistryRoute{
		Registry: reg.Proxy.Account, RegistryCodeHash: reg.Proxy.CodeHash,
		RegistryImplementation: reg.Implementation.Account, RegistryImplementationCodeHash: reg.Implementation.CodeHash,
		HistoryInstance: b.HistoryInstance, HistoryProfile: b.HistoryProfile,
		RegistryUpgrade: checkpoint.RegistryUpgrade{ActivationBlock: u.ActivationBlock, Implementation: u.Implementation.Account, CodeHash: u.Implementation.CodeHash},
	}, true
}

func (i *Image) ReceiverAt(number uint64) BridgeProxy {
	b := i.manifest.GenericBridge
	r := b.Receiver
	if u := b.ReceiverUpgrade; u.ActivationBlock != 0 && number >= u.ActivationBlock {
		r.Implementation = u.Implementation
	}
	return r
}

// VerifyAcceptedRoot checks direct checkpoints, sealed epochs and the last
// partial epoch of a predecessor against one authenticated Accepted endpoint.
func (i *Image) VerifyAcceptedRoot(post checkpoint.VerifiedAccepted, root bridge.RootIdentity, opening bridge.OutboxOpening) error {
	active, capacity, ok := i.OutboxProfile(post.E)
	if !ok || !post.Outbox.Present {
		return errors.New("accepted record has no Outbox")
	}
	domain, err := active.Hash()
	if err != nil || domain != post.Outbox.Identity {
		return errors.New("unapproved active Outbox")
	}
	if root.SourceDomain == domain {
		if root.OutboxInstanceId != active.OutboxInstanceId || root.EpochCapacity != capacity {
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
	} else {
		first, cap0, _ := i.OutboxProfile(0)
		id, err := first.Hash()
		if err != nil || id != root.SourceDomain || root.OutboxInstanceId != first.OutboxInstanceId || root.EpochCapacity != cap0 {
			return errors.New("unapproved predecessor Outbox")
		}
	}
	account := i.FrozenExecution().Outbox
	_, err = bridge.VerifyOutboxOpening(post.ExecutionRoot, account, i.CodeHashes()[account], root, opening)
	return err
}
