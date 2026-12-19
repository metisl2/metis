package prover

import (
	"errors"
	"math"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

// These are public statement commitments. The caller supplies authenticated
// outputs of the approved child programs, never worker-selected routes.
type SignatureStatement struct {
	SignatureProofVersion                            protocol.SignatureProofVersion
	AccumulatorIn, AccumulatorOut, HistoricalContext common.Hash
}

type StateStatement struct {
	PostAnchor                    common.Hash
	AccumulatorIn, AccumulatorOut common.Hash // Ordered signing obligations.
	ReplayIn, ReplayOut           common.Hash // Canonical unsigned ReplayRecords.
	Records, Requests             common.Hash
	Authentication                common.Hash // Digest of the Ethereum history facts consumed by this State proof.
	Schedule                      common.Hash
}

type HistoryStatement struct {
	HistoryVersion                                       protocol.HistoryVersion
	EthereumNetwork, RegistryInstance, Checkpoint, Facts common.Hash
}

// HistoryWitness opens the checkpoint selected for this batch. The caller
// authenticates checkpointVersions[id] at Registry under the approved L1 state root.
// The witness is not part of the public journal or the History statement.
type HistoryWitness struct {
	Registry     common.Address
	Registration checkpoint.Registration
}

type AvailabilityStatement struct {
	DACodecVersion                                                protocol.DACodecVersion
	BatchID, ReplayCommitment, AuthListCommitment, BlobHashesRoot common.Hash
}

type SettlementStatement struct {
	ProofConfigHash, PublicValuesHash common.Hash
}

func statementHash[T SignatureStatement | StateStatement | HistoryStatement | AvailabilityStatement | SettlementStatement](domain string, fields T) (common.Hash, error) {
	raw, err := protocol.MarshalSSZ(&fields)
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(crypto.Keccak256([]byte(domain)), raw), nil
}

func missing(fields ...common.Hash) bool { return slices.Contains(fields, common.Hash{}) }

func (s StateStatement) Commitment() (common.Hash, error) {
	if missing(s.PostAnchor, s.AccumulatorIn, s.AccumulatorOut, s.ReplayIn, s.ReplayOut, s.Records, s.Requests, s.Authentication, s.Schedule) {
		return common.Hash{}, errors.New("incomplete state statement")
	}
	return statementHash("METIS_STATE_STATEMENT_V1", s)
}

func (s SignatureStatement) Commitment(kind TaskKind) (common.Hash, error) {
	if s.SignatureProofVersion != protocol.SignatureProofV1 || missing(s.AccumulatorIn, s.AccumulatorOut, s.HistoricalContext) {
		return common.Hash{}, errors.New("incomplete signature statement")
	}
	switch kind {
	case SignatureLeaf:
		return statementHash("METIS_SIGNATURE_LEAF_V1", s)
	case SignatureRecursive:
		return statementHash("METIS_SIGNATURE_RECURSIVE_V1", s)
	default:
		return common.Hash{}, errors.New("invalid signature task kind")
	}
}

func (s HistoryStatement) Commitment() (common.Hash, error) {
	if s.HistoryVersion == 0 || missing(s.EthereumNetwork, s.RegistryInstance, s.Checkpoint, s.Facts) {
		return common.Hash{}, errors.New("incomplete history statement")
	}
	return statementHash("METIS_HISTORY_STATEMENT_V1", s)
}

// CheckHistory derives the exact statement from the approved deployment, the
// registered preimage and the digest of facts consumed by the State proof.
func (t *Task) CheckHistory(route SettlementRoute, registered protocol.HistoryVersion, witness HistoryWitness, facts common.Hash) error {
	r := witness.Registration
	if t.Inputs.Network != route.Network || t.Inputs.Settlement != route.Settlement || route.Registry == (common.Address{}) ||
		witness.Registry != route.Registry || r.Instance != route.HistoryInstance {
		return errors.New("checkpoint differs from approved network or Registry deployment")
	}
	id := t.Inputs.HistoryCheckpoint
	if _, err := r.Anchor(id, registered, route.Rules); err != nil {
		return err
	}
	s := HistoryStatement{registered, r.Network, r.Instance, id, facts}
	h, err := s.Commitment()
	if err != nil || t.Kind != History || t.Inputs.Statement != h {
		return errors.New("history statement differs from approved checkpoint or facts")
	}
	return nil
}

// Availability commits to all eight packed Manifest words via BatchID. A verified
// DA child recomputes KZG commitments from the complete ordered Blobs.
func Availability(m da.BatchManifest) (AvailabilityStatement, error) {
	id, err := m.ID()
	if err != nil {
		return AvailabilityStatement{}, err
	}
	return AvailabilityStatement{m.DACodecVersion, id, m.ReplayCommitment, m.AuthListCommitment, m.BlobHashesRoot}, nil
}

func (s AvailabilityStatement) Commitment() (common.Hash, error) {
	if s.DACodecVersion != da.DevelopmentCodecVersion || missing(s.BatchID, s.ReplayCommitment, s.AuthListCommitment, s.BlobHashesRoot) {
		return common.Hash{}, errors.New("incomplete DA statement")
	}
	return statementHash("METIS_DA_STATEMENT_V2", s)
}

// Use the complete approved schedule at both authenticated endpoints, even
// when verifying a frozen task whose statement excludes later activations.
func (i *Inputs) matchesManifest(m da.BatchManifest, id common.Hash, schedule protocol.Schedule) bool {
	v, err := schedule.RequireVersion(m.StartExecutionTime)
	return err == nil && m.ValidExecutionTimes() && v == i.ProtocolVersion &&
		schedule.VersionAt(m.EndExecutionTime) == v && i.Network == m.NetworkInstanceID && i.BatchRef == id && i.StartHeight == m.StartHeight && i.EndHeight == m.EndHeight &&
		i.ParentBlockID == m.ParentBlockID && i.LastBlockID == m.LastBlockID
}

func (t *Task) CheckAvailability(m da.BatchManifest, schedule protocol.Schedule) error {
	s, err := Availability(m)
	if err != nil {
		return err
	}
	h, err := s.Commitment()
	i := t.Inputs
	if err != nil || t.Kind != DataAvailability || i.Statement != h || !i.matchesManifest(m, s.BatchID, schedule) {
		return errors.New("DA statement differs from manifest")
	}
	return nil
}

type StateShard struct {
	Task   Task
	Output StateStatement
	Facts  []HistoryFact
}

type SignatureShard struct {
	Task   Task
	Output SignatureStatement
}

// checkChild matches the independently approved, ordered dependency as well
// as the endpoint and version of this specific child.
func (i *Inputs) checkChild(schedule protocol.Schedule, index int, t *Task, parentHeight uint64, parentBlock common.Hash) error {
	c := t.Inputs
	if parentHeight == math.MaxUint64 || c.StartHeight != parentHeight+1 || c.EndHeight > i.EndHeight || c.ParentBlockID != parentBlock ||
		c.Network != i.Network || c.ProtocolVersion != i.ProtocolVersion || c.BatchRef != i.BatchRef || c.Settlement != i.Settlement {
		return errors.New("noncontiguous child or different proof context")
	}
	id, err := t.ID(schedule)
	if err != nil || index >= len(i.Dependencies) || i.Dependencies[index] != (Dependency{id, t.Route}) {
		return errors.New("unapproved child task or route")
	}
	return nil
}

// CheckStateShards connects verified State outputs to the trusted Batch.
// Both folds start at the full Batch's parent and end at the Manifest commitments.
func (i *Inputs) CheckStateShards(shards []StateShard, post, ethereumGenesis, authentication common.Hash, schedule protocol.Schedule, m da.BatchManifest) error {
	if i.StartHeight == 0 || len(shards) == 0 || len(shards) != len(i.Dependencies) {
		return errors.New("missing state subrange")
	}
	id, err := m.ID()
	if err != nil || !i.matchesManifest(m, id, schedule) {
		return errors.New("state batch differs from manifest")
	}
	prefix, err := ScheduleCommitment(schedule, i.ProtocolVersion)
	if err != nil {
		return err
	}
	height, block, anchor := i.StartHeight-1, i.ParentBlockID, i.ParentAnchor
	auth := protocol.InitialAuthListCommitment(i.Network, i.ProtocolVersion, i.StartHeight, i.EndHeight, block)
	replay := m.InitialReplayCommitment()
	var facts []HistoryFact
	for k, shard := range shards {
		t, s := shard.Task, shard.Output
		if err := i.checkChild(schedule, k, &t, height, block); err != nil {
			return err
		}
		h, err := s.Commitment()
		if err != nil || t.Kind != State || t.Inputs.Statement != h || s.Schedule != prefix || t.Inputs.ParentAnchor != anchor ||
			s.AccumulatorIn != auth || s.ReplayIn != replay {
			return errors.New("disconnected state proof")
		}
		digest, err := HistoryFactsDigest(i.Network, ethereumGenesis, shard.Facts)
		if err != nil || digest != s.Authentication {
			return errors.New("history facts differ from State shard")
		}
		facts = append(facts, shard.Facts...)
		height, block, anchor = t.Inputs.EndHeight, t.Inputs.LastBlockID, s.PostAnchor
		auth, replay = s.AccumulatorOut, s.ReplayOut
	}
	union, err := HistoryFactsDigest(i.Network, ethereumGenesis, facts)
	if err != nil || union != authentication {
		return errors.New("state shard facts differ from history union")
	}
	if height != i.EndHeight || block != i.LastBlockID || anchor != post || auth != m.AuthListCommitment || replay != m.ReplayCommitment {
		return errors.New("state proof does not cover full batch")
	}
	return nil
}

// CheckSignatures binds every shard to the authenticated CL root immediately
// before the whole signature range. Each shard still proves the individual
// historical role bindings from that history, including any key rotations.
func (t *Task) CheckSignatures(schedule protocol.Schedule, parentConsensusRoot common.Hash, s SignatureStatement, children []SignatureShard) error {
	i := t.Inputs
	h, err := s.Commitment(t.Kind)
	if err != nil || h != i.Statement || s.HistoricalContext != parentConsensusRoot || len(children) != len(i.Dependencies) || (t.Kind == SignatureLeaf) != (len(children) == 0) || i.StartHeight == 0 {
		return errors.New("signature statement or child count mismatch")
	}
	if t.Kind == SignatureLeaf {
		return nil
	}
	height, block, fold := i.StartHeight-1, i.ParentBlockID, s.AccumulatorIn
	for k, child := range children {
		c, out := child.Task, child.Output
		if err := i.checkChild(schedule, k, &c, height, block); err != nil {
			return err
		}
		h, err := out.Commitment(c.Kind)
		if err != nil || h != c.Inputs.Statement || out.HistoricalContext != parentConsensusRoot || s.SignatureProofVersion != out.SignatureProofVersion || fold != out.AccumulatorIn {
			return errors.New("disconnected signature proof")
		}
		height, block, fold = c.Inputs.EndHeight, c.Inputs.LastBlockID, out.AccumulatorOut
	}
	if height != i.EndHeight || block != i.LastBlockID || fold != s.AccumulatorOut {
		return errors.New("incomplete signature proof")
	}
	return nil
}

// Settlement binds all 28 static ABI words. The selected ProofConfigHash
// occupies [64,96) and the independent schedule prefix occupies [96,128).
// The caller reconstructs the complete expected journal locally.
func Settlement(config, prefix common.Hash, expected []byte) (common.Hash, error) {
	if len(expected) != protocol.SettlementPublicValuesBytes || missing(config, prefix) || common.Hash(expected[64:96]) != config || common.Hash(expected[96:128]) != prefix {
		return common.Hash{}, errors.New("wrong proof configuration, schedule prefix or journal size")
	}
	// Each anchor has BE64 consensus height, execution height and Outbox
	// count in words 0, 3 and 9. Word 6 is an ABI boolean. Reject dirty
	// padding even if a worker has recomputed the hashes of both anchors.
	for _, start := range [...]int{8, 18} {
		anchor := expected[start*common.HashLength:]
		for _, index := range [...]int{0, 3, 9} {
			if [24]byte(anchor[index*common.HashLength:]) != ([24]byte{}) {
				return common.Hash{}, errors.New("noncanonical settlement anchor integer")
			}
		}
		present := common.Hash(anchor[6*common.HashLength:])
		if present != (common.Hash{}) && present != uintWord(1) {
			return common.Hash{}, errors.New("noncanonical settlement Outbox presence")
		}
	}
	return statementHash("METIS_SETTLEMENT_STATEMENT_V2", SettlementStatement{config, crypto.Keccak256Hash(expected)})
}

// SettlementBatch opens the State output and the history facts it actually
// consumed. These are matched to separate verified State and DA children.
type SettlementBatch struct {
	Manifest da.BatchManifest
	State    StateStatement
	Facts    []HistoryFact
}

// CheckSettlement connects verified children in the order
// (State, DA, PublicSignatureRange) per Batch followed by one History child.
// registered is the authenticated checkpointVersions[id] in the pinned Registry.
// Neither the worker nor the task can replace an approved proof route.
func (t *Task) CheckSettlement(route SettlementRoute, registered protocol.HistoryVersion, schedule protocol.Schedule, batches []SettlementBatch, expected []byte, children []Task, history HistoryWitness) error {
	i := t.Inputs
	if len(expected) != protocol.SettlementPublicValuesBytes || t.Kind != SettlementAggregation || len(batches) == 0 || len(batches) > da.MaxSettlementBatches ||
		len(children) != 3*len(batches)+1 || len(i.Dependencies) != len(children) || route.Network != i.Network || route.Settlement != i.Settlement {
		return errors.New("incomplete settlement aggregation")
	}
	word := func(n int) common.Hash { return common.Hash(expected[n*32 : (n+1)*32]) }
	p := word(2)
	approved, ok := route.Programs[p]
	if !ok || !approved.Enabled || approved.HistoryVersion != registered || t.Route != approved.Aggregation || t.Route.ProgramID != approved.SettlementProgram.AggregationProgramID {
		return errors.New("unapproved settlement configuration, program or history version")
	}
	config, err := approved.Hash(i.ProtocolVersion, da.DevelopmentCodecVersion)
	if err != nil || config != p {
		return errors.New("proof configuration differs from approved program")
	}
	prefix, err := ScheduleCommitment(schedule, i.ProtocolVersion)
	if err != nil {
		return err
	}
	h, err := Settlement(p, prefix, expected)
	if err != nil || i.Statement != h {
		return errors.New("settlement statement differs from journal")
	}
	manifests := make(da.SettledManifests, len(batches))
	for k, b := range batches {
		manifests[k] = b.Manifest
	}
	claims, err := manifests.Claims(schedule)
	if err != nil {
		return err
	}
	// The parent and post anchors are ten words each, starting at 256 and 576.
	if word(0) != i.Network || word(1) != i.Settlement || word(4) != claims.BatchCommitment || word(5) != claims.ReplayCommitment ||
		word(6) != claims.RangePublicationCommitment || word(7) != i.HistoryCheckpoint || word(8) != uintWord(i.StartHeight-1) ||
		word(9) != i.ParentBlockID || word(18) != uintWord(i.EndHeight) || word(19) != i.LastBlockID ||
		!i.matchesManifest(manifests.Span(), claims.BatchCommitment, schedule) || crypto.Keccak256Hash(expected[256:576]) != i.ParentAnchor {
		return errors.New("settlement journal differs from task")
	}
	for k, child := range children {
		id, err := child.ID(schedule)
		if err != nil || child.Route != approved.Children[child.Kind] || i.Dependencies[k] != (Dependency{id, child.Route}) {
			return errors.New("unapproved child task or route")
		}
	}
	var facts []HistoryFact
	anchor := i.ParentAnchor
	for k, b := range batches {
		group := children[3*k : 3*k+3]
		if err := b.check(i, schedule, anchor, group, route.Rules.Genesis, prefix); err != nil {
			return err
		}
		anchor = b.State.PostAnchor
		facts = append(facts, b.Facts...)
	}
	if anchor != crypto.Keccak256Hash(expected[576:]) {
		return errors.New("settlement post-anchor differs from final State proof")
	}
	last := children[len(children)-1]
	if last.Inputs.HistoryCheckpoint != i.HistoryCheckpoint || last.Inputs.Settlement != i.Settlement ||
		last.Inputs.ProtocolVersion != i.ProtocolVersion || !last.Inputs.matchesManifest(manifests.Span(), claims.BatchCommitment, schedule) ||
		last.Inputs.ParentAnchor != (common.Hash{}) && last.Inputs.ParentAnchor != i.ParentAnchor {
		return errors.New("history child differs from settlement scope")
	}
	// History proves the finalized block and its ancestors. The State facts
	// must all lie in that history, including at the checkpoint slot itself.
	for _, fact := range facts {
		r := history.Registration
		if fact.Slot > r.Slot || fact.Slot == r.Slot && fact.BeaconRoot != r.BlockRoot {
			return errors.New("state fact outside registered checkpoint history")
		}
	}
	union, err := HistoryFactsDigest(i.Network, route.Rules.Genesis, facts)
	if err != nil {
		return err
	}
	return last.CheckHistory(route, registered, history, union)
}

func (b *SettlementBatch) check(i Inputs, schedule protocol.Schedule, anchor common.Hash, children []Task, genesis, prefix common.Hash) error {
	m := b.Manifest
	id, err := m.ID()
	if err != nil {
		return err
	}
	for k, kind := range [...]TaskKind{State, DataAvailability, PublicSignatureRange} {
		c := children[k].Inputs
		if children[k].Kind != kind || c.ProtocolVersion != i.ProtocolVersion || c.Settlement != i.Settlement ||
			!c.matchesManifest(m, id, schedule) || c.ParentAnchor != (common.Hash{}) && c.ParentAnchor != anchor ||
			c.HistoryCheckpoint != (common.Hash{}) && c.HistoryCheckpoint != i.HistoryCheckpoint {
			return errors.New("settlement child scope mismatch")
		}
	}
	s := b.State
	h, err := s.Commitment()
	if err != nil || children[0].Inputs.Statement != h || children[0].Inputs.ParentAnchor != anchor || s.Schedule != prefix ||
		s.AccumulatorIn != protocol.InitialAuthListCommitment(i.Network, i.ProtocolVersion, m.StartHeight, m.EndHeight, m.ParentBlockID) ||
		s.AccumulatorOut != m.AuthListCommitment || s.ReplayIn != m.InitialReplayCommitment() || s.ReplayOut != m.ReplayCommitment {
		return errors.New("state aggregate differs from Manifest, parent or protocol schedule")
	}
	digest, err := HistoryFactsDigest(i.Network, genesis, b.Facts)
	if err != nil || digest != s.Authentication {
		return errors.New("history facts differ from State aggregate")
	}
	if err := children[1].CheckAvailability(m, schedule); err != nil {
		return err
	}
	signature := protocol.SignaturePublicValues{NetworkInstanceID: i.Network, ProtocolVersion: i.ProtocolVersion, SignatureProofVersion: protocol.SignatureProofV1,
		StartHeight: m.StartHeight, EndHeight: m.EndHeight, ParentBlockID: m.ParentBlockID, LastBlockID: m.LastBlockID, AuthListCommitment: m.AuthListCommitment}
	if children[2].Inputs.Statement != signature.ContextID() {
		return errors.New("signature statement differs from manifest")
	}
	return nil
}
