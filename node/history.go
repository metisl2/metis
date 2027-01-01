package node

import (
	"bytes"
	"errors"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/publication"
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
		if n.deferHistory() && r.Header.Height <= n.base.Head.H {
			if err := n.CheckInstalledRecordHeader(r); err != nil {
				return err
			}
		}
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
func (n *Node) CheckSigningHistory(s *rolesigner.Signer) error {
	if n.base != nil {
		return errors.New("snapshot Full node cannot resume signing")
	}
	err := s.CheckHistory(n.head, n.Records().BlockIDAt, n.signingReplay, n.verifySigningRetirement)
	if conflict, ok := errors.AsType[*rolesigner.HistoryConflict](err); ok {
		return errors.Join(err, n.haltOnConflict(conflict.Evidence))
	}
	return err
}

type replayUse uint8

const (
	observeHistory replayUse = iota
	reconcileSigner
)

func (n *Node) signingReplay(h uint64) (protocol.ReplayRecord, error) {
	return n.authenticatedReplay(h, reconcileSigner)
}

func (n *Node) verifySigningRetirement(a rolesigner.SigningRetirement) error {
	if n.halted || a.NetworkInstanceID != n.image.NetworkInstanceID() || a.Through > n.head.H {
		return errors.New("signer retirement outside installed history")
	}
	installed, err := n.Records().InstalledHeadAt(a.Through)
	if err != nil || installed.BlockID != a.LastBlockID {
		return errors.Join(err, errors.New("signer retirement block mismatch"))
	}
	for _, f := range n.FinalizedCandidates(a.Through - 1) {
		if f.ID != a.AcceptedID || installed.BlockAnchor() != f.Head || f.RegisteredID == (common.Hash{}) || f.Outbox == nil {
			continue
		}
		outbox, err := n.InstalledOutbox(installed)
		if err != nil || outbox != *f.Outbox {
			return errors.Join(err, errors.New("signer retirement Outbox mismatch"))
		}
		return n.checkRetiredPrefix(a.Through, a.AcceptedID)
	}
	return errors.New("signer retirement awaits matching authenticated finalized history")
}

// A journal fence covers every earlier retirement. Cache the required
// programs for the exact authenticated prefix, never their authorization.
type retiredPrefix struct {
	through, generation uint64
	accepted            common.Hash
	policy              publication.ReplayPolicy
}

func (n *Node) checkRetiredPrefix(through uint64, id common.Hash) error {
	// Injected verifiers can change their decision per AcceptedID.
	native := n.coordinator.VerifyFinality == nil && n.authentication != nil
	prefix := retiredPrefix{through: through, accepted: id}
	if native {
		prefix.generation = n.authentication.generation()
		old := n.runtime.retiredPrefix
		if old.through == through && old.accepted == id && old.generation == prefix.generation {
			return old.policy.Check(through)
		}
	}
	for end := through; ; {
		r, err := n.releaseRange(end, id)
		if err != nil {
			return err
		}
		if r.end != end {
			return errors.New("retirement is not a complete settlement")
		}
		if err := n.checkReleaseBindings(r, false); err != nil {
			return err
		}
		if native {
			f := r.certificate
			if err := prefix.policy.RequireSigner(n.image, f.Opening, f.Record, f.Manifests.First()); err != nil {
				return err
			}
		}
		if r.start == 1 {
			break
		}
		end = r.start - 1
		id, _, err = storage.ReadRangeReference(n.cl, storage.FinalizedReplayKey(end))
		if err != nil {
			return errors.Join(err, errors.New("missing previous retirement certificate"))
		}
	}
	if native {
		if prefix.generation != n.authentication.generation() {
			return errHistoryChanged
		}
		if err := prefix.policy.Check(through); err != nil {
			return err
		}
		n.runtime.retiredPrefix = prefix
	}
	return nil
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
	if len(r.SignerKeys) == r.SignatureCount() {
		return &r.SignerKeys[len(r.SignerKeys)-1]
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
	if !prior.EqualInputs(&b) {
		return errors.New("record differs from installed or pending history")
	}
	// The canonical objects and responsibilities are identical. Independently
	// authenticate each replacement representation against its historical role.
	statements, err := b.AuthStatements()
	if err != nil {
		return err
	}
	network := protocol.NetworkInstanceID(n.image.NetworkInstanceID())
	if len(r.SignerKeys) != r.SignatureCount() {
		return errors.New("incomplete signer public key openings")
	}
	sigs := r.RawSignatures()
	if len(sigs) != len(statements) {
		return errors.New("incomplete raw signatures")
	}
	version, err := n.image.Schedule.RequireVersion(prior.Header.ExecutionTime)
	if err != nil {
		return err
	}
	if version != r.BuildContext().ProtocolVersion || prior.Header.ExecutionTime != r.BuildContext().ExecutionTime {
		return errors.New("historical protocol version or execution time differs")
	}
	policy := n.image.Schedule.Rules(version).Signing
	for i, statement := range statements {
		key := r.SignerKeys[len(r.SignerKeys)-1]
		if statement.Purpose == protocol.BidSigning {
			key = r.SignerKeys[0]
		}
		if key.ID(network) != statement.KeyID {
			return errors.New("authentication statement differs from historical role")
		}
		if err := policy.VerifyDigest(statement.Digest, sigs[i], key); err != nil {
			return err
		}
	}
	return b.VerifyKeyRevealWitnesses(n.image.Schedule.Rules(version).Enrollment, network, r.KeyRevealWitnesses)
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
	network := protocol.NetworkInstanceID(n.image.NetworkInstanceID())

	var validator protocol.KeyRecord
	if n.base != nil && prior.Height <= n.base.Head.H {
		installed, id, err := n.validatorResult(prior.Height)
		if err != nil {
			return false, err
		}
		if installed != prior {
			return false, errors.New("historical header differs from authenticated replay")
		}
		if opening != nil && opening.ID(network) == id {
			return consensus.HeaderConflict(prior, incoming, *opening, n.image.Schedule)
		}
		key, err := protocol.ResolveHistoricalKey(network, id, n.PublicKey)
		if err != nil {
			return false, err
		}
		return consensus.HeaderConflict(prior, incoming, key, n.image.Schedule)
	} else {
		parent, err := n.Records().InstalledHeadAt(prior.Height - 1)
		if err != nil {
			return false, err
		}
		native, err := n.NativeAtHead(parent)
		if err != nil {
			return false, err
		}
		validator = native.ValidatorKey
	}
	if opening != nil && opening.Record(network) == validator {
		return consensus.HeaderConflict(prior, incoming, *opening, n.image.Schedule)
	}
	key, err := validator.Resolve(network, n.PublicKey)
	if err != nil {
		return false, err
	}
	return consensus.HeaderConflict(prior, incoming, key, n.image.Schedule)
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

// FirstLiveReceipt retains the local arrival of a previously authenticated signed
// preimage. The coordinator serializes it with header authentication and install.
func (n *Node) FirstLiveReceipt(height uint64, signed []byte, received time.Time) (time.Time, error) {
	first, err := storage.FirstLiveReceipt(n.cl, height, signed, received)
	if err == nil && n.afterSync != nil {
		n.afterSync("live-receipt")
	}
	return first, err
}

// ObservedHeight returns the authenticated, uninstalled successor on this
// parent. Evidence for a different parent cannot drive catch-up.
func (n *Node) ObservedHeight() uint64 {
	if n.observed == nil || n.observed.Header.ParentID != n.head.BlockID || n.observed.Header.Height != n.head.H+1 {
		return 0
	}
	return n.observed.Header.Height
}

// ObserveNextHeader retains the first authenticated result until its height is
// installed. Two signed results establish equivocation even if neither body is available.
func (n *Node) ObserveNextHeader(h protocol.SignedHeader, retainReceipt func() error) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	if err := n.round().AuthenticateNextHeader(h); err != nil {
		return err
	}
	return n.retainAuthenticatedHeader(h, retainReceipt)
}

// A verified record already authenticated the header with its attached key.
// A standalone header needs the local parent key in ObserveNextHeader first.
func (n *Node) retainAuthenticatedHeader(h protocol.SignedHeader, retainReceipt func() error) error {
	// Keep authenticated local time durable before publishing the independent
	// observation key. Recovery may see a receipt without a header, never a
	// new live observation whose original receipt can be replaced.
	if retainReceipt != nil && h.Header.ParentID == n.head.BlockID && (n.observed == nil || n.observed.Header == h.Header) {
		if err := retainReceipt(); err != nil {
			return err
		}
	}
	if n.observed == nil || n.observed.Header != h.Header {
		raw, err := protocol.MarshalSSZ(&h)
		if err != nil {
			return err
		}
		if n.observed != nil {
			// A release can change the rules at the cached execution time.
			// Recheck before using the old observation as evidence. Unavailable
			// rules must leave the installed prefix readable and the cache intact.
			if err := n.round().AuthenticateNextHeader(*n.observed); err != nil {
				return err
			}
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
	n.runtime.coordinator.Lock()
	defer n.runtime.coordinator.Unlock()
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		return err
	}
	if r.Header.Height != height {
		return errors.New("DA record height differs")
	}
	return n.CheckInstalledRecordHeader(r)
}
