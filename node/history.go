package node

import (
	"bytes"
	"errors"
	"time"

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

// An observer approval alone cannot reconcile a signing journal.
func (n *Node) authenticatedReplay(h uint64, use replayUse) (protocol.ReplayRecord, error) {
	var r protocol.ReplayRecord
	data, err := n.Records().InstalledRecord(h)
	if err == nil {
		signed, err := protocol.DecodeRecord(data)
		if err != nil {
			return r, err
		}
		return signed.ReplayInputs()
	}
	if !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		return r, err
	}
	raw, err := n.cl.Get(storage.ReplayKey(h))
	if err != nil {
		return r, err
	}
	digest, err := protocol.ReplayRecordHash(h, raw)
	if err != nil {
		return r, err
	}
	if err := n.checkReplayAuthority(h, digest, use); err != nil {
		return r, err
	}
	err = protocol.UnmarshalSSZ(&r, raw)
	return r, err
}

func (n *Node) checkReplayAuthority(h uint64, digest common.Hash, use replayUse) error {
	var denied error
	for _, final := range []bool{true, false} {
		key := storage.SignatureReplayKey(h)
		if final {
			key = storage.FinalizedReplayKey(h)
		}
		has, err := n.cl.Has(key)
		if err != nil {
			return err
		}
		if !has {
			continue
		}
		ref, err := n.cl.Get(key)
		if err != nil {
			return err
		}
		if len(ref) != 2*common.HashLength || !bytes.Equal(ref[common.HashLength:], digest[:]) {
			return errors.New("invalid signer replay identity")
		}
		if err := n.working().checkRetainedRange(h, common.Hash(ref[:common.HashLength]), final, use); err != nil {
			// Only a fully verified observer certificate can defer to the
			// independent proof. Identity or commitment failures are fatal.
			if final && errors.Is(err, errObserverOnly) {
				denied = err
				continue
			}
			return err
		}
		return nil
	}
	if denied != nil {
		return denied
	}
	scope := n.recovery.at(h)
	if !scope.unsigned || (use == reconcileSigner && !scope.signing) {
		return errors.New("missing authenticated online history for signer")
	}
	if err := n.recovery.policy.Check(scope.end); err != nil {
		return err
	}
	ref, err := n.cl.Get(storage.AuthenticatedReplayKey(h))
	if err != nil || !bytes.Equal(ref, digest[:]) {
		return errors.Join(err, errors.New("invalid Accepted replay identity"))
	}
	return nil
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

// A journal fence covers every earlier retirement. Reopen those ranges
// once per process, even when the latest program still permits signing.
func (n *Node) checkRetiredPrefix(through uint64, id common.Hash) error {
	w := n.working()
	for end := through; ; {
		if err := w.checkRetainedRange(end, id, true, reconcileSigner); err != nil {
			return err
		}
		if w.finalityRange.end != end {
			return errors.New("retirement is not a complete settlement")
		}
		end = w.finalityRange.start - 1
		if end <= n.runtime.retiredVerifiedThrough {
			break
		}
		ref, err := n.cl.Get(storage.FinalizedReplayKey(end))
		if err != nil || len(ref) != 2*common.HashLength {
			return errors.Join(err, errors.New("missing previous retirement certificate"))
		}
		id = common.Hash(ref[:common.HashLength])
	}
	n.runtime.retiredVerifiedThrough = max(through, n.runtime.retiredVerifiedThrough)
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
	parent, err := n.Records().InstalledHeadAt(prior.Height - 1)
	if err != nil {
		return false, err
	}
	network := protocol.NetworkInstanceID(n.image.NetworkInstanceID())

	var validator protocol.KeyRecord
	if n.base != nil && parent.H < n.base.Head.H {
		installed, err := n.authenticatedReplay(prior.Height, observeHistory)
		if err != nil {
			return false, err
		}
		if installed.Header != prior {
			return false, errors.New("historical header differs from authenticated replay")
		}
		if opening != nil && opening.ID(network) == installed.BuildContext().ValidatorKeyID {
			return consensus.HeaderConflict(prior, incoming, *opening, n.image.Schedule)
		}
		key, err := protocol.ResolveHistoricalKey(network, installed.BuildContext().ValidatorKeyID, n.PublicKey)
		if err != nil {
			return false, err
		}
		return consensus.HeaderConflict(prior, incoming, key, n.image.Schedule)
	} else {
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
