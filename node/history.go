package node

import (
	"bytes"
	"errors"
	"reflect"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

// Repeated delivery can authenticate an equivalent representation after an
// unsigned restore. Only original retained bytes take the fast path.
func (n *Node) checkInstalledRecord(raw []byte, r *protocol.Record) error {
	records := n.Records()
	saved, err := records.InstalledRecord(r.Header.Height)
	if errors.Is(err, chainview.ErrSignedRecordUnavailable) {
		prior, err := records.InstalledReplay(r.Header.Height)
		if err != nil {
			return err
		}
		return n.checkReplayConflict(&prior, raw, r)
	}
	if err != nil || bytes.Equal(raw, saved) {
		return err
	}
	return n.checkConflict(saved, raw, r)
}

// A node may have imported history while its signer was offline. Before opening
// the next auction, reconcile newly installed heights with this signer's journal.
func (n *Node) checkSigningHistory(s *rolesigner.Signer) error {
	if n.base != nil {
		return errors.New("snapshot Full node cannot resume signing")
	}
	return s.CheckHistory(n.head, func(h uint64) (common.Hash, error) {
		raw, err := n.cl.Get(storage.CommitKey(h))
		return common.BytesToHash(raw), err
	}, n.Records().InstalledRecord)
}

func (n *Node) checkConflict(known, incoming []byte, r *protocol.Record) error {
	record, err := protocol.DecodeRecord(known)
	if err != nil {
		return err
	}
	prior, err := record.ReplayInputs()
	if err != nil {
		return err
	}
	return n.checkReplayConflict(&prior, incoming, r)
}

// The installed or pending result has already been verified. An authenticated
// conflicting header establishes equivocation independently of its body.
func (n *Node) checkReplayConflict(prior *protocol.ReplayRecord, incoming []byte, r *protocol.Record) error {
	if prior.Header != r.Header {
		candidate := protocol.SignedHeader{Header: r.Header, Signature: r.Signature}
		conflict, err := n.headerConflict(prior.Header, candidate, validatorOpening(r))
		if err != nil {
			return err
		}
		if conflict {
			return n.haltOnConflict(incoming)
		}
	}
	return n.verifyRecordRepresentation(prior, r)
}

func validatorOpening(r *protocol.Record) *protocol.SigningKey {
	if len(r.SignerKeys) == protocol.ArchiveSignerKeyCount {
		return &r.SignerKeys[1]
	}
	return nil
}

// VerifyInstalledRecord opens a Raw record against the installed objects and
// original role keys at height. This read-only check also accepts an equivalent
// signature representation from an independent archive.
func (v *History) VerifyInstalledRecord(height uint64, raw []byte) (*protocol.Record, error) {
	known, err := v.Records().InstalledRecord(height)
	if err != nil && !errors.Is(err, chainview.ErrSignedRecordUnavailable) {
		return nil, err
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil || bytes.Equal(raw, known) {
		return r, err
	}
	prior, err := v.Records().InstalledReplay(height)
	if err != nil {
		return nil, err
	}
	if err := v.verifyRecordRepresentation(&prior, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (n *History) verifyRecordRepresentation(prior *protocol.ReplayRecord, r *protocol.Record) error {
	b, err := r.ReplayInputs()
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(*prior, b) {
		return errors.New("record differs from installed or pending history")
	}
	// The canonical objects and responsibilities are identical. Independently
	// authenticate each replacement representation against its historical role.
	statements, err := b.AuthStatements(protocol.BlockIDDomain(n.profile.BlockDomain))
	if err != nil {
		return err
	}
	parent, err := n.NativeAtHead(prior.Open.Parent)
	if err != nil {
		return err
	}
	network := protocol.NetworkInstanceID(n.profile.Instance)
	bidder := parent.Members[b.Winner.Bid.SequencerIndex].Key
	if err := r.ValidateSignerKeys(network, bidder, parent.ValidatorKey); err != nil {
		return err
	}
	sigs := r.RawSignatures()
	if len(sigs) != len(statements) {
		return errors.New("incomplete raw signatures")
	}
	profile, _ := n.image.ProfilesAt(prior.Header.Height)
	policy := protocol.SignaturePolicyFor(profile)
	for i, statement := range statements {
		key := r.SignerKeys[1]
		ref := parent.ValidatorKey
		if statement.Purpose == protocol.BidSigning {
			key, ref = r.SignerKeys[0], bidder
		}
		if statement.Profile != profile || ref.KeyID != statement.KeyID {
			return errors.New("authentication statement differs from historical role")
		}
		if err := policy.VerifyDigest(statement.Digest, sigs[i], key); err != nil {
			return err
		}
	}
	pops, err := b.KeyRevealAuthStatements()
	if err != nil {
		return err
	}
	if len(r.KeyRevealWitnesses) != len(pops) {
		return errors.New("signed record contains an incorrect key reveal witness count")
	}
	for i, pop := range pops {
		ref := protocol.KeyRevealCommitment{Sequence: pop.Context.Entity, Algorithm: pop.Algorithm, KeyID: pop.Context.KeyID, PoPCommitment: pop.PoPCommitment}
		outcome, err := policy.VerifyKeyRevealWitness(network, ref, pop.Context.Digest, &r.KeyRevealWitnesses[i])
		if err != nil {
			return err
		}
		if outcome != pop.Outcome {
			return errors.New("key reveal witness differs from committed outcome")
		}
	}
	return nil
}

func (n *Node) haltOnConflict(incoming []byte) error {
	n.markHalted()
	return errors.Join(consensus.ErrSafetyHalt, storage.StoreConflictEvidence(n.cl, incoming))
}

// Mark the published snapshot without exposing any in-progress working state.
func (n *Node) markHalted() {
	n.halted = true
	if n.runtime != nil {
		if previous := n.runtime.published.Load(); previous != nil {
			view := *previous
			view.halted = true
			n.runtime.published.Store(&view)
		}
	}
}

func (n *Node) headerConflict(prior protocol.ResultHeader, incoming protocol.SignedHeader, opening *protocol.SigningKey) (bool, error) {
	parent, err := n.Records().InstalledHeadAt(prior.Height - 1)
	if err != nil {
		return false, err
	}
	native, err := n.NativeAtHead(parent)
	if err != nil {
		return false, err
	}
	profile, _ := n.image.ProfilesAt(prior.Height)
	network := protocol.NetworkInstanceID(n.profile.Instance)
	if opening != nil && opening.Record(network) == native.ValidatorKey {
		return consensus.HeaderConflict(prior, incoming, *opening, profile)
	}
	key, err := native.ValidatorKey.Resolve(network, n.PublicKey)
	if err != nil {
		return false, err
	}
	return consensus.HeaderConflict(prior, incoming, key, profile)
}

// CheckInstalledHeader persists authenticated evidence of a second signed result.
func (n *Node) CheckInstalledHeader(h protocol.SignedHeader) error {
	return n.checkInstalledHeader(h, nil)
}

// CheckInstalledRecordHeader uses the archive's detached Validator opening
// when authenticating a signed header against installed history.
func (n *Node) CheckInstalledRecordHeader(r *protocol.Record) error {
	return n.checkInstalledHeader(protocol.SignedHeader{Header: r.Header, Signature: r.Signature}, validatorOpening(r))
}

func (n *Node) checkInstalledHeader(h protocol.SignedHeader, opening *protocol.SigningKey) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	prior, err := n.Records().SignedHeaderAt(h.Header.Height)
	reference := prior.Header
	if errors.Is(err, chainview.ErrSignedRecordUnavailable) {
		input, readErr := n.Records().InstalledReplay(h.Header.Height)
		if readErr != nil {
			return readErr
		}
		reference, err = input.Header, nil
	}
	if err != nil {
		return err
	}
	if h.Header == prior.Header && len(prior.Signature) != 0 && bytes.Equal(h.Signature, prior.Signature) {
		return nil
	}
	conflict, err := n.headerConflict(reference, h, opening)
	if err != nil {
		return err
	}
	if !conflict {
		return nil
	}
	raw, err := protocol.MarshalSSZ(&h)
	if err != nil {
		return err
	}
	return n.haltOnConflict(raw)
}

// ObserveNextHeader retains the first authenticated result until its height is
// installed. Two signed results establish equivocation even if neither body is available.
func (n *Node) ObserveNextHeader(h protocol.SignedHeader) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	if err := n.round().AuthenticateNextHeader(h); err != nil {
		return err
	}
	if n.observed == nil || n.observed.Header != h.Header {
		raw, err := protocol.MarshalSSZ(&h)
		if err != nil {
			return err
		}
		if n.observed != nil {
			return n.haltOnConflict(raw)
		}
		if err := storage.StoreObservedHeader(n.cl, raw); err != nil {
			return err
		}
		n.observed = &h
	}
	// A signed result on a different parent is evidence even though it cannot be installed.
	if h.Header.ParentID != n.head.BlockID {
		return errors.Join(consensus.ErrInvalidSignedHeader, errors.New("header outside current parent"))
	}
	return nil
}

// ObserveSettlementRecord checks a conflicting Raw DA record for objective
// equivocation against an installed signature. It never installs L2 data.
func (n *Node) ObserveSettlementRecord(height uint64, raw []byte) error {
	n.Coordinator().Lock()
	defer n.Coordinator().Unlock()
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		return err
	}
	if r.Header.Height != height {
		return errors.New("DA record height differs")
	}
	return n.CheckInstalledRecordHeader(r)
}
