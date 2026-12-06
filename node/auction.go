package node

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

func (n *Node) open(start, attempt uint64) (protocol.Open, error) {
	return consensus.Open(n.head, n.native.ValidatorKey, n.image, n.CurrentHeader(), n.source.parentRoot, start, attempt)
}

func (n *Node) Produce(ctx context.Context, clock consensus.Clock, validator, sequencer *rolesigner.Signer, input protocol.Input) ([]byte, error) {
	key := sequencer.PublicKey()
	for index, member := range n.native.Members {
		if bytes.Equal(member.Key[:], key) {
			return n.ProduceAuction(ctx, clock, validator, []consensus.Offer{{Index: index, Signer: sequencer, Input: input}})
		}
	}
	return nil, errors.New("unknown sequencer signer")
}
func (n *Node) ProduceAuction(ctx context.Context, clock consensus.Clock, validator *rolesigner.Signer, offers []consensus.Offer) ([]byte, error) {
	if n.halted {
		return nil, consensus.ErrSafetyHalt
	}
	validator.Coordinator().Lock()
	defer validator.Coordinator().Unlock()
	if !bytes.Equal(validator.PublicKey(), n.native.ValidatorKey[:]) {
		return nil, errors.New("wrong validator")
	}
	if err := n.checkSigningHistory(validator); err != nil {
		return nil, err
	}
	saved, err := n.resumeProduction(ctx, validator)
	if err != nil || saved != nil {
		return saved, err
	}
	return n.auction().Produce(ctx, clock, validator, offers)
}

func (n *Node) resumeProduction(ctx context.Context, validator *rolesigner.Signer) ([]byte, error) {
	// A partially installed record already owns this height, including when it
	// arrived through historical import. Resolve it before issuing any new intent.
	raw, err := storage.PendingRecord(n.cl)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			return nil, err
		}
		if err = validator.CheckInstalledDecision(r); err != nil {
			return nil, err
		}
		sealed, err := n.RecoverResult(ctx, validator)
		if err != nil {
			return nil, err
		}
		// Import compares any signed retry with the pending canonical record and
		// installs the exact bytes already reserved by the joint commit.
		if sealed == nil {
			sealed = raw
		}
		if err = n.Import(ctx, sealed); err != nil {
			return nil, err
		}
		return raw, nil
	}
	return n.RecoverResult(ctx, validator)
}

// RecoverResult resumes the frozen production intent for the next height, including its
// original T_cons. It never consults a clock or substitutes fresh transaction bytes.
func (n *Node) RecoverResult(ctx context.Context, s *rolesigner.Signer) ([]byte, error) {
	if n.halted {
		return nil, consensus.ErrSafetyHalt
	}
	return n.round().RecoverResult(ctx, s)
}

// ImportLive additionally applies the receiver's PBTS window before first propagation.
// Historical replay imports keep their original time and have no wall-clock dependency.
func (n *Node) ImportLive(ctx context.Context, data []byte, received uint64) error {
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		return err
	}
	if err := consensus.CheckReceiptTime(r.Header.Time, received); err != nil {
		return err
	}
	return n.Import(ctx, data)
}

func (n *Node) round() consensus.Round {
	return consensus.Round{
		Head: n.head, Native: n.native, Image: n.image, Chain: n,
		Planned: n.planned, ParentPublication: n.source.parentRoot, Published: n.source.parent, AppliedPublication: n.source.applied,
		Frozen: n.frozen, CollectWitness: true, OpenCandidateState: n.openCandidateState,
	}
}

func (n *Node) verify(ctx context.Context, r *protocol.Record) (transition, error) {
	replay := *n
	parent := *n.native
	parent.Tree.Track()
	replay.native = &parent
	result, err := replay.round().Verify(ctx, r, protocol.BlockIDDomain(n.profile.BlockDomain))
	if err != nil {
		return transition{}, err
	}
	anchor, err := n.planned(r.Open.PublicationPlan)
	if err != nil {
		return transition{}, err
	}
	return transition{anchor, r.Open.PublicationPlan, result.Head, result.Native, result.Candidate}, nil
}

func (n *Node) auction() *consensus.Auction {
	return &consensus.Auction{
		Round: n.round(), Halted: n.halted,
		PrepareOpen: n.prepareOpen, PublicPlan: n.PublicPlan,
		Publish: n.publishAuction, PinSource: n.pinL1Source, HaltOnConflict: n.haltOnConflict, CheckSigningHistory: n.checkSigningHistory,
	}
}

func (n *Node) BuildPoolBid(ctx context.Context, clock consensus.Clock, s *rolesigner.Signer, p consensus.TransactionSource, o protocol.Open, sig protocol.NativeSignature, index uint64, prices consensus.PoolBidPrices) (protocol.SignedBid, error) {
	a := n.auction()
	sequences := make([]uint64, 0, len(n.runtime.keyReveals))
	for sequence := range n.runtime.keyReveals {
		rec, ok := n.native.Request(sequence)
		if !ok || rec.Status != state.PendingKey {
			delete(n.runtime.keyReveals, sequence)
			continue
		}
		sequences = append(sequences, sequence)
	}
	slices.Sort(sequences)
	for _, seq := range sequences[:min(len(sequences), protocol.MaxKeyRevealsPerCandidate)] {
		a.KeyReveals = append(a.KeyReveals, n.runtime.keyReveals[seq])
	}
	return a.BuildPoolBid(ctx, clock, s, p, o, sig, index, prices)
}

// AdmitKeyReveal queues authenticated material for a later execution candidate.
// The caller holds the coordinator, including during bid construction.
func (n *Node) AdmitKeyReveal(v protocol.KeyReveal) error {
	r, err := n.native.PendingKeyRequest(v.Sequence)
	if err != nil {
		return err
	}
	if _, err = v.AuthenticatedKey(r, n.frozen.Hub); err != nil {
		return err
	}
	if n.runtime.keyReveals == nil {
		n.runtime.keyReveals = make(map[uint64]protocol.KeyReveal)
	}
	const maxQueuedKeyReveals = 1024
	if _, exists := n.runtime.keyReveals[v.Sequence]; !exists && len(n.runtime.keyReveals) >= maxQueuedKeyReveals {
		return errors.New("sequencer key reveal pool full")
	}
	v.PublicKey = bytes.Clone(v.PublicKey)
	v.Proof = bytes.Clone(v.Proof)
	n.runtime.keyReveals[v.Sequence] = v
	return nil
}

func (n *Node) SelectedInput(s *rolesigner.Signer, r *protocol.Record, plan []byte, index uint64) ([]byte, error) {
	return n.auction().SelectedInput(s, r, plan, index)
}
func (n *Node) Transactions(pool consensus.TransactionSource, o protocol.Open, beneficiary common.Address) ([][]byte, error) {
	return n.auction().Transactions(pool, o, beneficiary)
}

// VerifyOpenEnvelope checks the signed auction context before fetching its witness.
func (n *Node) VerifyOpenEnvelope(o *protocol.SignedOpen) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	if err := n.round().ValidateOpenEnvelope(o.Open); err != nil {
		return err
	}
	return protocol.VerifySignature(protocol.OpenSigning, &o.Open, o.Signature, n.native.ValidatorKey[:])
}
