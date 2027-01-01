package node

import (
	"context"
	"errors"
	"fmt"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func (v *History) context() context.Context {
	if v.readContext != nil {
		return v.readContext
	}
	return context.Background()
}

// WithContext preserves the pinned head and backend while scoping expensive
// historical verification to a single request.
func (v History) WithContext(ctx context.Context) *History {
	v.readContext = ctx
	return &v
}

// A checkpointed store cannot resume a signer. Rotation advances the
// execution base independently of the original import floor.
func (v *History) deferHistory() bool {
	return v.base != nil && (v.historyBase == nil || v.base.Head.H > v.historyBase.Head.H)
}

// TransportRecords exposes candidates only for content-addressed transport.
// A receiver must independently authenticate all inputs before using them.
func (v *History) TransportRecords() chainview.Records { return v.rawRecords() }

func (v *History) Records() chainview.Records {
	records := v.rawRecords().WithContext(v.context())
	if through := v.authenticateThrough(); through != 0 {
		return records.AuthenticateThrough(through, recordVerifier{v})
	}
	return records
}

func (v *History) authenticateThrough() uint64 {
	if v.offline {
		return v.head.H
	}
	if v.deferHistory() {
		return v.base.Head.H
	}
	return 0
}

type recordVerifier struct{ view *History }

func (a recordVerifier) Endpoint(ctx context.Context, h uint64) (protocol.Head, error) {
	if err := ctx.Err(); err != nil {
		return protocol.Head{}, err
	}
	n := a.view.WithContext(ctx)
	if !n.offline || h != n.head.H {
		if head, ok, err := n.knownEndpoint(h); ok || err != nil {
			return head, err
		}
	}
	r, err := n.authenticatedReplay(h, observeHistory)
	if err != nil {
		return protocol.Head{}, err
	}
	return n.rawRecords().HeadAt(r.Header)
}

func (a recordVerifier) Replay(ctx context.Context, h uint64) (protocol.ReplayRecord, error) {
	return a.view.WithContext(ctx).authenticatedReplay(h, observeHistory)
}

func (a recordVerifier) Signed(ctx context.Context, h uint64, raw []byte) error {
	n := a.view.WithContext(ctx)
	_, err := n.originalReplay(h, raw)
	return err
}

func (a recordVerifier) Header(ctx context.Context, s protocol.SignedHeader) error {
	_, err := a.view.WithContext(ctx).verifyResultSigner(s)
	return err
}

// A Validator's signed result is independently usable for equivocation
// checks. Missing Bid or reveal openings still block a full signed export.
func (n *History) validatorResult(h uint64) (protocol.ResultHeader, protocol.Hash, error) {
	s, err := n.rawRecords().SignedHeaderAt(h)
	if errors.Is(err, storage.ErrSignedRecordUnavailable) {
		r, err := n.authenticatedReplay(h, observeHistory)
		if err != nil {
			return protocol.ResultHeader{}, protocol.Hash{}, err
		}
		return r.Header, r.BuildContext().ValidatorKeyID, nil
	}
	if err != nil || s.Header.Height != h {
		return protocol.ResultHeader{}, protocol.Hash{}, errors.Join(err, errors.New("invalid retained result header"))
	}
	id, err := n.verifyResultSigner(s)
	return s.Header, id, err
}

func (n *History) verifyResultSigner(s protocol.SignedHeader) (protocol.Hash, error) {
	if err := n.context().Err(); err != nil {
		return protocol.Hash{}, err
	}
	r, err := n.rawRecords().InstalledReplay(s.Header.Height)
	if err != nil {
		return protocol.Hash{}, err
	}
	if r.Header != s.Header {
		return protocol.Hash{}, errors.New("signed header differs from installed replay")
	}
	if err = n.checkRecord(s.Header.Height, &r); err != nil {
		return protocol.Hash{}, err
	}
	id := r.BuildContext().ValidatorKeyID
	network := protocol.NetworkInstanceID(n.image.NetworkInstanceID())
	key, err := protocol.ResolveHistoricalKey(network, id, n.PublicKey)
	if err != nil {
		return protocol.Hash{}, err
	}
	return id, protocol.VerifySignature(n.image.Schedule.RulesAt(s.Header.ExecutionTime).Signing, protocol.ResultSigning, &s.Header, s.Signature, key)
}

// Bind the original execution context (including historical role IDs) to
// the committed header before using its signature openings. No pre-rotation
// state trie or current roster participates in the check.
func (n *History) checkRecord(h uint64, r *protocol.ReplayRecord) error {
	c := r.BuildContext()
	if r.Header.Height != h || c.Height != h || c.NetworkInstanceID != n.image.NetworkInstanceID() || r.Header.ExecutionTime != c.ExecutionTime || r.Header.ParentID != c.Parent.BlockID {
		return fmt.Errorf("replay context differs at H%d", h)
	}
	if err := n.image.Schedule.CheckProduction(c, r.Attempt()); err != nil {
		return err
	}
	root, err := r.BodyRoot()
	if err != nil || root != r.Header.BodyRoot {
		return errors.Join(err, errors.New("historical body commitment mismatch"))
	}
	if _, err = r.CheckPayload(); err != nil {
		return err
	}
	head, err := n.rawRecords().HeadAt(r.Header)
	if err != nil {
		return err
	}
	if n.base != nil && n.base.Head.H == h && head != n.base.Head || h == n.head.H && head != n.head {
		return errors.New("historical record differs from checkpoint")
	}
	return nil
}

func (n *History) originalReplay(h uint64, raw []byte) (protocol.ReplayRecord, error) {
	var empty protocol.ReplayRecord
	if err := n.context().Err(); err != nil {
		return empty, err
	}
	signed, err := protocol.DecodeRecord(raw)
	if err != nil {
		return empty, err
	}
	r, err := signed.ReplayInputs()
	if err != nil {
		return empty, err
	}
	if err = n.checkRecord(h, &r); err != nil {
		return empty, err
	}
	if err = n.verifyRecordRepresentation(&r, signed); err != nil {
		return empty, err
	}
	// Publication can retire the sidecar while signatures are checked.
	// A caller requesting the native representation must retry against
	// the new custody state instead of receiving a stale signed record.
	if ok, err := n.cl.Has(storage.SignatureSidecarKey(h)); err != nil || !ok {
		return empty, errors.Join(err, storage.ErrSignedRecordUnavailable)
	}
	return r, n.context().Err()
}

func (n *History) authenticatedReplay(h uint64, use replayUse) (protocol.ReplayRecord, error) {
	r, _, err := n.checkedReplay(h, use)
	return r, err
}

func (n *History) checkedReplay(h uint64, use replayUse) (protocol.ReplayRecord, *replayCursor, error) {
	var empty protocol.ReplayRecord
	if err := n.context().Err(); err != nil {
		return empty, nil, err
	}
	r, cursor, err := n.readAuthenticated(h, use)
	if err != nil {
		if n.metrics != nil && !errors.Is(err, context.Canceled) {
			n.metrics.HistoryFailures.WithLabelValues(telemetry.Result(err)).Inc()
			n.metrics.Logger.Debug("Historical replay authentication failed", "height", h, "error", err)
		}
		return empty, nil, fmt.Errorf("authenticate H%d: %w", h, err)
	}
	return r, cursor, nil
}

// Unsigned reads return the evidence used so a delayed commit can
// recheck its mutable permissions without reconstructing the interval.
func (n *History) readAuthenticated(h uint64, use replayUse) (protocol.ReplayRecord, *replayCursor, error) {
	var r protocol.ReplayRecord
	// Avoid fetching a potentially large Replay twice after release. A
	// sidecar key selects a candidate, never a trusted representation.
	signed, err := n.cl.Has(storage.SignatureSidecarKey(h))
	if err != nil {
		return r, nil, err
	}
	if signed {
		data, err := n.rawRecords().InstalledRecord(h)
		if err == nil {
			r, err = n.originalReplay(h, data)
			return r, nil, err
		}
		if !errors.Is(err, storage.ErrSignedRecordUnavailable) {
			return r, nil, err
		}
	}
	w := n.working(nil, new(replayCursor))
	w.restoring = &n.recovery
	raw, err := w.replayFor(h, use)
	if err != nil {
		return r, nil, err
	}
	if raw == nil {
		if _, err := storage.ReadRequired(n.cl, storage.ReplayKey(h)); err != nil {
			return r, nil, err
		}
		return r, nil, errors.New("missing authenticated online history for signer or observer")
	}
	if err = protocol.UnmarshalSSZ(&r, raw); err != nil {
		return r, nil, err
	}
	return r, w.replayCursor, n.checkRecord(h, &r)
}

// replayPermission identifies the mutable authority used for one read.
// It is not a cached grant. Signed records and independent proofs need
// no release approval within the same generation.
type replayPermission struct {
	certificate    *finalizedRangeEvidence
	offlineThrough uint64
}

func (v *History) replayPermission(h uint64, cursor *replayCursor) replayPermission {
	if cursor == nil || cursor.signatureRange.start != 0 {
		return replayPermission{}
	}
	if f := cursor.finalityRange; f.certificate != nil && f.denied == nil {
		return replayPermission{certificate: f.certificate}
	}
	return replayPermission{offlineThrough: v.recovery.at(h).end}
}

func (p replayPermission) check(v *History) error {
	if p.certificate != nil {
		return v.checkCertificatePermission(p.certificate)
	}
	if p.offlineThrough != 0 {
		return v.recovery.policy.Check(p.offlineThrough)
	}
	return nil
}

func (v *History) checkCertificatePermission(f *finalizedRangeEvidence) error {
	if v.coordinator.VerifyFinality != nil {
		cert, err := readFinalizedCertificate(v.cl, v.image.NetworkInstanceID(), f.Record.ID)
		if err != nil {
			return err
		}
		_, err = v.coordinator.verifyFinality(v.image, &cert)
		return err
	}
	_, err := f.Opening.CheckReplayPolicy(v.image, f.Record, f.Manifests.First())
	return err
}
