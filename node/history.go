package node

import (
	"bytes"
	"errors"
	"reflect"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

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

// The installed or pending record has already passed full verification. A
// second authenticated header establishes equivocation independently of the
// attached body's validity. A changed encoding alone does not establish it.
func (n *Node) checkConflict(known, incoming []byte, r *protocol.Record) error {
	prior, err := protocol.DecodeRecord(known)
	if err != nil {
		return err
	}
	if prior.Header != r.Header {
		installed := protocol.SignedHeader{Header: prior.Header, Signature: prior.Signature}
		candidate := protocol.SignedHeader{Header: r.Header, Signature: r.Signature}
		conflict, err := n.headerConflict(installed, candidate)
		if err != nil {
			return err
		}
		if conflict {
			return n.haltOnConflict(incoming)
		}
	}
	return n.verifyRecordRepresentation(prior, r)
}

// VerifyInstalledRecord opens a Raw record against the installed objects and
// original role keys at height. This read-only check also accepts an equivalent
// signature representation from an independent archive.
func (v *History) VerifyInstalledRecord(height uint64, raw []byte) (*protocol.Record, error) {
	known, err := v.Records().InstalledRecord(height)
	if err != nil {
		return nil, err
	}
	prior, err := protocol.DecodeRecord(known)
	if err != nil || bytes.Equal(raw, known) {
		return prior, err
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		return nil, err
	}
	if err := v.verifyRecordRepresentation(prior, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (n *History) verifyRecordRepresentation(prior, r *protocol.Record) error {
	a, err := prior.ReplayInputs()
	if err != nil {
		return err
	}
	b, err := r.ReplayInputs()
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(a, b) {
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
	sigs := r.RawSignatures()
	if len(sigs) != len(statements) {
		return errors.New("incomplete raw signatures")
	}
	profile, _ := n.image.ProfilesAt(prior.Header.Height)
	policy := protocol.SignaturePolicyFor(profile)
	for i, statement := range statements {
		key := parent.ValidatorKey
		if statement.Purpose == protocol.BidSigning {
			key = parent.Members[statement.Entity].Key
		}
		if statement.Profile != profile || key.ID(protocol.NetworkInstanceID(statement.Instance)) != statement.KeyID {
			return errors.New("authentication statement differs from historical role")
		}
		if err := policy.VerifyDigest(statement.Digest, sigs[i], key); err != nil {
			return err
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

func (n *Node) headerConflict(prior, incoming protocol.SignedHeader) (bool, error) {
	parent, err := n.Records().InstalledHeadAt(prior.Header.Height - 1)
	if err != nil {
		return false, err
	}
	native, err := n.NativeAtHead(parent)
	if err != nil {
		return false, err
	}
	profile, _ := n.image.ProfilesAt(prior.Header.Height)
	return consensus.HeaderConflict(prior, incoming, native.ValidatorKey, profile)
}

// CheckInstalledHeader persists authenticated evidence of a second signed result.
func (n *Node) CheckInstalledHeader(h protocol.SignedHeader) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	prior, err := n.Records().SignedHeaderAt(h.Header.Height)
	if err != nil {
		return err
	}
	if h.Header == prior.Header && bytes.Equal(h.Signature, prior.Signature) {
		return nil
	}
	conflict, err := n.headerConflict(prior, h)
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
	return n.CheckInstalledHeader(protocol.SignedHeader{Header: r.Header, Signature: r.Signature})
}
