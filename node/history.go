package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

// CheckSignedOverlap authenticates a repeated delivery against the same
// row that determines whether a separate penalty rejudgment is required.
// Bind the requested height before treating the header as conflict evidence.
func (n *Node) CheckSignedOverlap(height uint64, raw []byte) (storage.ReplayRow, error) {
	if n.halted {
		return storage.ReplayRow{}, consensus.ErrSafetyHalt
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		return storage.ReplayRow{}, err
	}
	if r.Header.Height != height {
		return storage.ReplayRow{}, fmt.Errorf("signed record differs from published replay inputs: archive returned height %d for %d", r.Header.Height, height)
	}
	return n.checkInstalledRecord(raw, r)
}

// Only original retained bytes take the fast path.
func (n *Node) checkInstalledRecord(raw []byte, r *protocol.Record) (storage.ReplayRow, error) {
	prior, err := n.Records().InstalledPublicReplay(r.Header.Height)
	if err != nil {
		return storage.ReplayRow{}, err
	}
	if prior.Header() != r.Header {
		if err := storage.CheckInstalledReplay(n.cl, prior); err != nil {
			return storage.ReplayRow{}, err
		}
		return storage.ReplayRow{}, n.checkDifferentHeader(prior.Header(), raw, r)
	}
	row, saved, err := n.installedRepresentation(prior)
	if err != nil {
		return storage.ReplayRow{}, err
	}
	if !bytes.Equal(raw, saved) {
		if err := n.verifyRecordRepresentation(&prior, r); err != nil {
			return storage.ReplayRow{}, err
		}
	}
	return row, nil
}

// A signed representation is optional for restored history. Resolve it
// against the same row used for conflict detection and comparison.
func (n *History) installedRepresentation(prior protocol.PublicReplay) (storage.ReplayRow, []byte, error) {
	row, err := storage.OpenReplay(n.cl, prior)
	if err != nil {
		return storage.ReplayRow{}, nil, err
	}
	raw, _, err := storage.EncodeSignedRecord(n.cl, row)
	if errors.Is(err, chainview.ErrSignedRecordUnavailable) {
		return row, nil, nil
	}
	if err != nil {
		return storage.ReplayRow{}, nil, err
	}
	return row, raw, nil
}

// A node may have imported history while its signer was offline. Before opening
// the next auction, reconcile newly installed heights with this signer's journal.
func (n *Node) CheckSigningHistory(s *rolesigner.Signer) error {
	if n.base != nil {
		return errors.New("snapshot Full node cannot resume signing")
	}
	// A signer may already have checked the same blocks on another store.
	// Its watermark says nothing about this store's online authentication.
	checked := func(h uint64) (common.Hash, error) {
		if retired := s.RetiredThrough(); h > retired {
			if err := n.checkSigningPrefix(retired+1, h); err != nil {
				return common.Hash{}, err
			}
		}
		return n.Records().BlockIDAt(h)
	}
	err := s.CheckHistory(n.head, checked, n.signingReplay, n.verifySigningRetirement)
	if conflict, ok := errors.AsType[*rolesigner.HistoryConflict](err); ok {
		return errors.Join(err, n.haltOnConflict(conflict.Evidence))
	}
	return err
}

func (n *Node) signingReplay(h uint64) (protocol.NativeReplay, error) {
	row, err := n.authenticatedRow(h)
	if err != nil {
		return protocol.NativeReplay{}, err
	}
	if !row.online {
		return protocol.NativeReplay{}, errors.New("missing authenticated online history for signer")
	}
	return row.row.RequireNative()
}

func (n *Node) checkSigningPrefix(from, through uint64) error {
	return storage.CheckAcceptedReplays(n.cl, from, through, func(h uint64) error {
		_, err := n.signingReplay(h)
		return err
	})
}

// Offline Accepted recovery can establish historical identity for conflict
// detection. It does not authorize resumption of a local signing journal.
func (n *Node) authenticatedReplay(h uint64) (protocol.PublicReplay, error) {
	stored, err := n.authenticatedRow(h)
	return stored.row.Public(), err
}

func (n *Node) authenticatedRow(h uint64) (installedReplay, error) {
	if h == 0 || h > n.head.H || h <= n.Records().HistoryBaseHeight() {
		return installedReplay{}, errors.New("height outside installed history")
	}
	stored, err := n.working().loadReplay(context.Background(), h)
	if err != nil {
		return installedReplay{}, err
	}
	if err = n.checkInstalledSource(stored); err != nil {
		return installedReplay{}, err
	}
	return stored, nil
}

// Outside forward execution the current head need not be the record's
// parent. Reopen the original Published and the exact candidate preimage
// before relying on this record for a journal check or evidence replacement.
func (n *Node) checkInstalledSource(stored installedReplay) error {
	build := stored.row.Public().Body().BuildContext()
	parent, err := n.InstalledPublication(build.Parent.H)
	if err != nil || parent == nil || parent.Head != build.Parent {
		return errors.Join(err, errors.New("installed replay parent unavailable"))
	}
	return stored.checkSourceInput(n.image, n.cl, parent.AnchorRoot)
}

func (s installedReplay) checkSourceInput(image *genesis.Image, db storage.SourceReader, published common.Hash) error {
	if err := s.checkHistoryLink(db, published); err != nil {
		return err
	}
	if update, _ := s.row.Public().Publication(published); update {
		plan := s.row.Public().Body().BuildContext().PublicationPlan
		raw, err := image.ReadAnchorInput(db, plan)
		if err != nil {
			return err
		}
		anchor, err := image.PublishedAnchor(raw, plan)
		if err != nil {
			return err
		}
		return checkReplayEndpoint(image, db, anchor, s.row.Public().Header().Height)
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
		if err := n.working().checkRetainedRange(a.Through, a.AcceptedID, true); err != nil {
			return err
		}
		// The settlement certifies its range even when retired heights in
		// this store were installed exclusively by offline replay.
		return n.checkSigningPrefix(1, a.Through)
	}
	return errors.New("signer retirement awaits matching authenticated finalized history")
}

func (n *Node) checkConflict(record *protocol.Record, incoming []byte, r *protocol.Record) error {
	if record.Header != r.Header {
		return n.checkDifferentHeader(record.Header, incoming, r)
	}
	prior, err := record.PublicReplay()
	if err != nil {
		return err
	}
	return n.verifyRecordRepresentation(&prior, r)
}

// An authenticated conflicting header establishes equivocation independently
// of the availability of either delivery or its detached witnesses.
func (n *Node) checkDifferentHeader(prior protocol.ResultHeader, incoming []byte, r *protocol.Record) error {
	candidate := protocol.SignedHeader{Header: r.Header, Signature: r.Signature}
	conflict, err := n.headerConflict(prior, candidate, validatorOpening(r))
	if err != nil {
		return err
	}
	if !conflict {
		return consensus.ErrInvalidSignedHeader
	}
	return n.haltOnConflict(incoming)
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
	prior, err := v.Records().InstalledPublicReplay(height)
	if err != nil {
		return nil, err
	}
	_, known, err := v.installedRepresentation(prior)
	if err != nil {
		return nil, err
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil || bytes.Equal(raw, known) {
		return r, err
	}
	if err := v.verifyRecordRepresentation(&prior, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (n *History) verifyRecordRepresentation(prior *protocol.PublicReplay, r *protocol.Record) error {
	b, err := r.PublicReplay()
	if err != nil {
		return err
	}
	if !prior.Equal(b) {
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
	version, err := n.image.Schedule.RequireVersion(prior.Header().ExecutionTime)
	if err != nil {
		return err
	}
	if version != r.BuildContext().ProtocolVersion || prior.Header().ExecutionTime != r.BuildContext().ExecutionTime {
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
	if n.forwardConflict != nil {
		// Let the owner persist the evidence before the replay unwinds.
		err := n.forwardConflict(RecoveryConflict{image: n.image, evidence: incoming})
		if errors.Is(err, consensus.ErrSafetyHalt) {
			return err
		}
		return errors.Join(consensus.ErrSafetyHalt, err)
	}
	return errors.Join(consensus.ErrSafetyHalt, storage.StoreConflictEvidence(n.cl, incoming))
}

// RecoveryConflict carries authenticated evidence from an isolated replay.
// Only the node that verified the conflict can construct a valid value.
type RecoveryConflict struct {
	image    *genesis.Image
	evidence []byte
}

// HaltFromRecovery runs under the owner's installation coordinator.
func (n *Node) HaltFromRecovery(conflict RecoveryConflict) error {
	if conflict.image != n.image || len(conflict.evidence) == 0 {
		return errors.New("missing authenticated recovery conflict")
	}
	if n.Halted() {
		return consensus.ErrSafetyHalt
	}
	return n.haltOnConflict(conflict.evidence)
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
		installed, err := n.authenticatedReplay(prior.Height)
		if err != nil {
			return false, err
		}
		if installed.Header() != prior {
			return false, errors.New("historical header differs from authenticated replay")
		}
		if opening != nil && opening.ID(network) == installed.Body().BuildContext().ValidatorKeyID {
			return consensus.HeaderConflict(prior, incoming, *opening, n.image.Schedule)
		}
		key, err := protocol.ResolveHistoricalKey(network, installed.Body().BuildContext().ValidatorKeyID, n.PublicKey)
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
	replay, err := n.Records().InstalledPublicReplay(h.Header.Height)
	if err != nil {
		return err
	}
	if h.Header == replay.Header() {
		prior, err := storage.LoadSignedHeader(n.cl, replay)
		if err != nil && !errors.Is(err, chainview.ErrSignedRecordUnavailable) {
			return err
		}
		if len(prior.Signature) != 0 && bytes.Equal(h.Signature, prior.Signature) {
			return nil
		}
	} else if err := storage.CheckInstalledReplay(n.cl, replay); err != nil {
		return err
	}
	conflict, err := n.headerConflict(replay.Header(), h, opening)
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
