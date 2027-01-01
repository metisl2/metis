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
	order  []common.Hash
	policy ReplayPolicy
}

// ReplayPolicy keeps the authenticated deployment and earliest use of
// each program. After restart, live checks need no L1 headers or receipts.
type ReplayPolicy struct {
	route    Route
	programs map[historyProgram]firstUse
}
type firstUse struct {
	height uint64
	policy programPolicy
}

func (e *Evidence) Policy() ReplayPolicy { return e.policy }

type publicationProof struct {
	Route   settlementview.Identity
	Index   Index
	Headers map[uint64]*types.Header
	Blocks  map[uint64]publicationBlock
}

func (e *Evidence) Route() settlementview.Identity { return e.proof.Route }
func (e *Evidence) Target() common.Hash            { return e.proof.Index.AcceptedID }

// Prefix requires the original ordered ranges from one verification. A caller
// may stop at a complete earlier endpoint, never omit a predecessor.
func Prefix(image *genesis.Image, groups []Settlement) (*Evidence, error) {
	if len(groups) == 0 {
		return nil, errors.New("finalized publication evidence required")
	}
	first := groups[0].finalized
	if first == nil || first.evidence == nil || first.evidence.image != image || len(groups) > len(first.evidence.order) {
		return nil, errors.New("unauthenticated finalized publication")
	}
	e := first.evidence
	for i, g := range groups {
		if g.AcceptedID != e.order[i] || g.finalized != e.ranges[g.AcceptedID] || !g.Finalized() {
			return nil, errors.New("inconsistent finalized publication prefix")
		}
	}
	return e, nil
}

func (e *Evidence) IDs() []common.Hash { return slices.Clone(e.order) }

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

// Freeze the authenticated inputs. The verifier assigns the resulting
// range to the authority it actually checked.
func (s Settlement) verifiedRange(evidence *Evidence, policy programPolicy) *verifiedRange {
	batches := slices.Clone(s.Batches)
	for i, b := range batches {
		batches[i].BlobVersionedHashes = slices.Clone(b.BlobVersionedHashes)
		batches[i].BeaconBlobs = slices.Clone(b.BeaconBlobs)
		for j, locations := range b.BeaconBlobs {
			batches[i].BeaconBlobs[j] = slices.Clone(locations)
		}
	}
	return &verifiedRange{id: s.AcceptedID, accepted: s.Accepted, batches: batches, evidence: evidence, policy: policy}
}

// Finalized reports whether the complete finalized publication check succeeded
// for these exact endpoints and ordered Batch inputs.
func (s Settlement) Finalized() bool { return s.matches(s.finalized) && s.finalized.evidence != nil }
func (s Settlement) matches(v *verifiedRange) bool {
	return v != nil && s.AcceptedID == v.id && s.Accepted == v.accepted && slices.EqualFunc(s.Batches, v.batches, func(a, b Batch) bool {
		return a.BatchID == b.BatchID && a.Manifest == b.Manifest && slices.Equal(a.BlobVersionedHashes, b.BlobVersionedHashes) && slices.EqualFunc(a.BeaconBlobs, b.BeaconBlobs, slices.Equal[[]BeaconBlobLocation])
	})
}

// AllowsUnsigned never substitutes for native History. Safe authority
// is valid only for provisional execution in a disposable workspace.
func (s Settlement) AllowsUnsigned() bool {
	v := s.finalized
	if v == nil {
		v = s.safe
	}
	return s.matches(v) && v.policy.allowsUnsigned()
}

// FinalizedEvidence authenticates the offline signature and Reveal obligations
// even for programs that require a native History at every UPDATE.
func (s Settlement) FinalizedEvidence() (*Evidence, error) {
	if s.finalized == nil {
		return nil, nil
	}
	if !s.Finalized() {
		return nil, errors.New("settlement differs from the finalized publication")
	}
	return s.finalized.evidence, nil
}

// Interval returns only the facts needed to verify the installed replay.
// A later target never lends its own program to an earlier AcceptedID.
type Interval struct {
	Accepted          checkpoint.VerifiedAccepted
	Manifests         da.SettledManifests
	Unsigned, Signing bool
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
	return Interval{v.accepted, m, v.policy.allowsUnsigned(), v.policy.allowsSigning()}, nil
}

// CheckPolicy rechecks local approval through id at commit without replaying L1.
func (e *Evidence) CheckPolicy(id common.Hash) error {
	v := e.ranges[id]
	if v == nil || len(v.batches) == 0 {
		return errors.New("unverified history evidence")
	}
	return e.policy.Check(v.accepted.H)
}

// RequireSigner records the signer policy required by an already verified
// retirement interval. It confers no authority. Check reopens live approvals.
func (p *ReplayPolicy) RequireSigner(image *genesis.Image, opening *NativeOpening, f protocol.FinalizedRange, first da.BatchManifest) error {
	if opening == nil {
		return errors.New("missing retirement opening")
	}
	if p.programs == nil {
		route, err := approveRoute(opening.Route, image)
		if err != nil {
			return err
		}
		p.route, p.programs = route, make(map[historyProgram]firstUse)
	}
	if p.route.Identity != opening.Route {
		return errors.New("retirement prefix changes settlement deployment")
	}
	program := programAt(image, f.ProofConfigHash, first)
	if prior, ok := p.programs[program]; !ok || prior.height > f.Head.H {
		p.programs[program] = firstUse{f.Head.H, signer}
	}
	return nil
}

// Check re-reads release decisions through an authenticated interval end.
func (p ReplayPolicy) Check(through uint64) error {
	if len(p.programs) == 0 {
		return errors.New("missing authenticated recovery policy")
	}
	approve, err := recoveryApproval(p.route)
	if err != nil {
		return err
	}
	for program, first := range p.programs {
		if first.height <= through && program.policy(approve) != first.policy {
			return fmt.Errorf("historical recovery approval changed at H%d: %w", first.height, ErrSignatureAuthPending)
		}
	}
	return nil
}

type historyProgram struct {
	config  common.Hash
	version protocol.ProtocolVersion
	codec   protocol.DACodecVersion
}

func programAt(image *genesis.Image, config common.Hash, first da.BatchManifest) historyProgram {
	return historyProgram{config, image.Schedule.VersionAt(first.StartExecutionTime), first.DACodecVersion}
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
	history, err := VerifyFinalizedHistory(ctx, image, routeFile, dir)
	if err != nil {
		return nil, err
	}
	return SelectFinalized(history, through, id, scope)
}

// VerifyFinalizedHistory authenticates the entire supplied publication chain.
// A mount must compare all of it with local finality before selecting a target.
func VerifyFinalizedHistory(ctx context.Context, image *genesis.Image, routeFile, dir string) ([]Settlement, error) {
	if dir == "" {
		return nil, errors.New("missing publication evidence directory")
	}
	r, err := ReadRoute(routeFile, image)
	if err != nil {
		return nil, err
	}
	index, err := jsonfile.Read[Index](filepath.Join(dir, "publications.json"))
	if err != nil {
		return nil, err
	}
	e := &Evidence{proof: publicationProof{Route: r.Identity, Index: index}}
	return e.verify(ctx, image, r, dir)
}

// SelectFinalized selects a replay prefix from a verified publication chain.
// The requested ID is a selector and carries no finality of its own.
func SelectFinalized(settlements []Settlement, through uint64, id common.Hash, scope TargetScope) ([]Settlement, error) {
	if through == 0 || len(settlements) == 0 || scope != FinalizedPrefix && id != settlements[len(settlements)-1].AcceptedID {
		return nil, errors.New("publication evidence authenticates a different target")
	}
	for i, s := range settlements {
		if s.Accepted.H == through && s.AcceptedID == id {
			return settlements[:i+1], nil
		}
	}
	return nil, errors.New("requested AcceptedID absent from finalized publication history")
}

// Read the archival body only at heights referenced by authenticated logs.
// Retain one shared prefix for all ranges for every approved purpose.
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
	e.policy = ReplayPolicy{r, make(map[historyProgram]firstUse)}
	for i, s := range settlements {
		first := s.Batches[0].Manifest
		program := programAt(image, s.Accepted.ProofConfigHash, first)
		settlements[i].finalized = s.verifiedRange(e, program.policy(approve))
		e.ranges[s.AcceptedID] = settlements[i].finalized
		e.order = append(e.order, s.AcceptedID)
		if _, ok := e.policy.programs[program]; !ok {
			e.policy.programs[program] = firstUse{s.Accepted.H, settlements[i].finalized.policy}
		}
	}
	return settlements, nil
}
