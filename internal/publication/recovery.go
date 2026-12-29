package publication

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

// Evidence is a verified prefix for one restore. Only the publication verifier
// owns the input maps and the checked ranges. Callers receive independent copies
// of all mutable Batch fields. Nothing serialized carries verification authority.
type Evidence struct {
	proof  publicationProof
	image  *genesis.Image
	ranges map[common.Hash]*verifiedRange
	// The first use of each program bounds the approval check to the
	// requested prefix without walking every settlement at each commit.
	programs map[historyProgram]*verifiedRange
}

type publicationProof struct {
	Route   settlementview.Identity
	Index   Index
	Headers map[uint64]*types.Header
	Blocks  map[uint64]publicationBlock
}

func (e *Evidence) Route() settlementview.Identity { return e.proof.Route }
func (e *Evidence) Target() common.Hash            { return e.proof.Index.AcceptedID }

// SameProof is scoped to a single verification, even for identical targets
// restored from independent mounts.
func (e *Evidence) SameProof(other *Evidence) bool {
	return e != nil && other != nil && e.ranges[e.Target()] != nil && e.ranges[e.Target()] == other.ranges[e.Target()]
}

// MarshalJSON preserves the complete original proof for a conflict report.
func (e *Evidence) MarshalJSON() ([]byte, error) { return json.Marshal(e.proof) }

// Keep the checked fields separate from all caller-owned slices. In particular
// editing a Manifest after checking its Blob roots cannot preserve finality.
type verifiedRange struct {
	id       common.Hash
	accepted checkpoint.VerifiedAccepted
	batches  []Batch
	evidence *Evidence
	policy   programPolicy
}

func (s *Settlement) retain(evidence *Evidence, policy programPolicy) {
	batches := slices.Clone(s.Batches)
	for i, b := range batches {
		batches[i].BlobVersionedHashes = slices.Clone(b.BlobVersionedHashes)
		batches[i].BeaconBlobs = slices.Clone(b.BeaconBlobs)
		for j, locations := range b.BeaconBlobs {
			batches[i].BeaconBlobs[j] = slices.Clone(locations)
		}
	}
	s.finalized = &verifiedRange{id: s.AcceptedID, accepted: s.Accepted, batches: batches, evidence: evidence, policy: policy}
}

// Finalized reports whether the complete finalized publication check succeeded
// for these exact endpoints and ordered Batch inputs.
func (s Settlement) Finalized() bool { return s.matches(s.finalized) }
func (s Settlement) matches(v *verifiedRange) bool {
	return v != nil && s.AcceptedID == v.id && s.Accepted == v.accepted && slices.EqualFunc(s.Batches, v.batches, func(a, b Batch) bool {
		return a.BatchID == b.BatchID && a.Manifest == b.Manifest && slices.Equal(a.BlobVersionedHashes, b.BlobVersionedHashes) && slices.EqualFunc(a.BeaconBlobs, b.BeaconBlobs, slices.Equal[[]BeaconBlobLocation])
	})
}

// NativeOnly distinguishes explicitly approved older programs from unknown
// ones. Neither authorizes replay without a complete native witness.
func (s Settlement) NativeOnly() bool {
	return s.finalized != nil && s.finalized.policy.history() == requireNative && s.Finalized()
}

// KnownHistoryPrograms checks the policies of the entire verified prefix
// used by an archive audit. Only Recovery can authorize omitting a witness.
func KnownHistoryPrograms(prefix []Settlement) bool {
	for _, s := range prefix {
		if !s.Finalized() || s.finalized.policy.history() != requireNative && s.finalized.policy.history() != recoverFromDA {
			return false
		}
	}
	return len(prefix) != 0
}

// FinalizedEvidence authenticates the offline signature and Reveal obligations
// even for programs that require a native History at every UPDATE.
func (s Settlement) FinalizedEvidence() (*Evidence, error) {
	if s.finalized == nil {
		return nil, nil
	}
	if !s.Finalized() || s.finalized.evidence == nil {
		return nil, errors.New("settlement differs from the finalized publication")
	}
	return s.finalized.evidence, nil
}

// Recovery returns the subset of finality evidence authorized to replace
// native History. Safe publications and unapproved programs always require it.
func (s Settlement) Recovery() (*Evidence, error) {
	e, err := s.FinalizedEvidence()
	if err != nil || e == nil || s.finalized.policy.history() != recoverFromDA {
		return nil, err
	}
	return e, nil
}

// Interval returns only the facts needed to verify the installed replay.
// A later target never lends its own program to an earlier AcceptedID.
type Interval struct {
	Accepted  checkpoint.VerifiedAccepted
	Manifests da.SettledManifests
	DAHistory bool
	Penalty   PenaltyRange
}

func (e *Evidence) Interval(image *genesis.Image, id common.Hash) (Interval, error) {
	if e == nil || e.image != image || id == (common.Hash{}) {
		return Interval{}, errors.New("missing finalized recovery evidence for this image")
	}
	v := e.ranges[id]
	if v == nil || len(v.batches) == 0 {
		return Interval{}, errors.New("unverified history evidence")
	}
	m := make(da.SettledManifests, len(v.batches))
	for i, b := range v.batches {
		m[i] = b.Manifest
	}
	return Interval{v.accepted, m, v.policy.history() == recoverFromDA, PenaltyRange{image, v}}, nil
}

// ForImage reauthenticates a prefix handed to another independently opened
// image. Normal replay and each Archive restore share one image throughout.
func (e *Evidence) ForImage(ctx context.Context, image *genesis.Image) (*Evidence, error) {
	if e == nil || e.image == nil {
		return nil, errors.New("missing verified publication")
	}
	if e.image == image {
		return e, nil
	}
	return e.proof.reopen(ctx, image)
}

// CheckPolicy rechecks local approval through id at commit without replaying L1.
func (e *Evidence) CheckPolicy(id common.Hash) error {
	v := e.ranges[id]
	if v == nil || len(v.batches) == 0 {
		return errors.New("unverified history evidence")
	}
	route, err := approveRoute(e.Route(), e.image)
	if err != nil {
		return err
	}
	approve, err := recoveryApproval(route)
	if err != nil {
		return err
	}
	for program, first := range e.programs {
		if first.accepted.H <= v.accepted.H && program.policy(approve) != first.policy {
			return fmt.Errorf("historical recovery approval changed at H%d", first.accepted.H)
		}
	}
	return nil
}

type historyProgram struct {
	config  common.Hash
	version protocol.ProtocolVersion
	codec   protocol.DACodecVersion
}

func (p historyProgram) policy(approve approveProgram) programPolicy {
	if approve == nil {
		return unknownProgram
	}
	return approve(p.config, p.version, p.codec)
}

func (proof publicationProof) reopen(ctx context.Context, image *genesis.Image) (*Evidence, error) {
	r, err := approveRoute(proof.Route, image)
	if err != nil {
		return nil, err
	}
	verified := &Evidence{proof: proof}
	if _, err := verified.verify(ctx, image, r, ""); err != nil {
		return nil, err
	}
	return verified, nil
}

// TargetScope controls which finalized endpoint must be proved.
type TargetScope uint8

const (
	ExactEndpoint TargetScope = iota
	FinalizedPrefix
)

// VerifyFinalized authenticates the publication chain through the specified
// Accepted endpoint. Offline replay requires an exact end. A recovery archive
// may prove the same prefix under a later authenticated settlement.
func VerifyFinalized(ctx context.Context, image *genesis.Image, routeFile, dir string, through uint64, id common.Hash, scope TargetScope) ([]Settlement, error) {
	r, err := ReadRoute(routeFile, image)
	if err != nil {
		return nil, err
	}
	index, err := jsonfile.Read[Index](filepath.Join(dir, "publications.json"))
	if err != nil {
		return nil, err
	}
	if through == 0 || dir == "" || scope != FinalizedPrefix && id != index.AcceptedID {
		return nil, errors.New("publication evidence authenticates a different target")
	}
	e := &Evidence{proof: publicationProof{Route: r.Identity, Index: index}}
	settlements, err := e.verify(ctx, image, r, dir)
	if err != nil {
		return nil, err
	}
	for i, s := range settlements {
		if s.Accepted.H == through && s.AcceptedID == id {
			return settlements[:i+1], nil
		}
	}
	return nil, errors.New("requested AcceptedID absent from finalized publication history")
}

// Read the archival body only at heights referenced by authenticated logs.
// Retain one shared prefix for all ranges regardless of History policy.
func (e *Evidence) verify(ctx context.Context, image *genesis.Image, r Route, dir string) ([]Settlement, error) {
	final, target, err := e.proof.Index.VerifyTarget(image.SourceAuthority(), r)
	if err != nil {
		return nil, err
	}
	approve, err := recoveryApproval(r)
	if err != nil {
		return nil, err
	}
	if dir != "" {
		e.proof.Headers = make(map[uint64]*types.Header)
		e.proof.Blocks = make(map[uint64]publicationBlock)
	}
	carriers, err := verifyPublicationChain(ctx, r, Point{final.Number, final.Execution}, e.proof.Index.Ranges,
		func(_ context.Context, number uint64) (*types.Header, error) {
			if dir == "" {
				return e.proof.Headers[number], nil
			}
			h, err := jsonfile.Read[*types.Header](filepath.Join(dir, fmt.Sprintf("%d.header.json", number)))
			e.proof.Headers[number] = h
			return h, err
		},
		func(_ context.Context, h *types.Header, logs []types.Log, carriers map[Event]Carrier) error {
			n := h.Number.Uint64()
			data, ok := e.proof.Blocks[n]
			if dir != "" {
				body, err := jsonfile.Read[publicationBlock](filepath.Join(dir, fmt.Sprintf("%d.block.json", n)))
				if err != nil {
					return err
				}
				data = body
				e.proof.Blocks[n] = data
			} else if !ok {
				return fmt.Errorf("missing publication block %d", n)
			}
			block := types.NewBlockWithHeader(h).WithBody(types.Body{Transactions: data.Transactions})
			opened := executionBlock{block, data.Receipts}
			if err := verifyExecutionBlock(h, opened); err != nil {
				return err
			}
			return verifyPublicationBlock(r, h, opened, data.Proxy, logs, carriers)
		})
	if err != nil {
		return nil, err
	}
	settlements, err := verifyPublicationRanges(image, rangeAcceptedEvent, r, e.proof.Index.Ranges, carriers, target, e.proof.Index.AcceptedID)
	if err != nil {
		return nil, err
	}
	e.image = image
	e.ranges = make(map[common.Hash]*verifiedRange, len(settlements))
	e.programs = make(map[historyProgram]*verifiedRange)
	for i, s := range settlements {
		first := s.Batches[0].Manifest
		program := historyProgram{s.Accepted.ProofConfigHash, image.Schedule.VersionAt(first.StartExecutionTime), first.DACodecVersion}
		settlements[i].retain(e, program.policy(approve))
		e.ranges[s.AcceptedID] = settlements[i].finalized
		if e.programs[program] == nil {
			e.programs[program] = settlements[i].finalized
		}
	}
	return settlements, nil
}

// PenaltyRange is issued only by the publication verifier. A Safe view
// carries no persistent Evidence and can never replace an UPDATE witness.
type PenaltyRange struct {
	image    *genesis.Image
	verified *verifiedRange
}

func (s Settlement) Penalties(image *genesis.Image) PenaltyRange {
	if s.Finalized() && s.finalized.evidence != nil && s.finalized.evidence.image == image {
		return PenaltyRange{image, s.finalized}
	}
	if s.safe.image == image && s.matches(s.safe.verified) {
		return s.safe
	}
	return PenaltyRange{}
}

// Covers authorizes only the private predicate. The caller authenticates
// the complete carrier against this exact Manifest before replay, and checks
// the public transition and Accepted endpoint before publishing the result.
func (p PenaltyRange) Covers(image *genesis.Image, r *protocol.PublicReplay) bool {
	v := p.verified
	if v == nil || p.image != image || v.policy&proveInvalidPayload == 0 || r.Kind() != protocol.InvalidPayload || r.Header().NetworkInstanceID != image.NetworkInstanceID() {
		return false
	}
	for _, b := range v.batches {
		m := b.Manifest
		if r.Header().Height >= m.StartHeight && r.Header().Height <= m.EndHeight {
			return r.Body().BuildContext().ProtocolVersion == image.Schedule.VersionAt(m.StartExecutionTime)
		}
	}
	return false
}
