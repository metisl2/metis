package prover

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

func dependency(t *testing.T, schedule protocol.Schedule, child Task) Dependency {
	t.Helper()
	id, err := child.ID(schedule)
	if err != nil {
		t.Fatal(err)
	}
	return Dependency{id, child.Route}
}

type proofHistory struct {
	Upgrades []protocol.ProtocolUpgrade
	Steps    []struct{ Record hexutil.Bytes }
}

func readProofHistory(t *testing.T, path string) proofHistory {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var history proofHistory
	if err := json.NewDecoder(f).Decode(&history); err != nil {
		t.Fatal(err)
	}
	return history
}

// Build the trusted Manifest independently of both child outputs.
func recoveryManifest(t *testing.T) da.BatchManifest {
	t.Helper()
	history := readProofHistory(t, "../spec/testvectors/requests/TestMaximumRecoveryRecords.json")
	var records [][]byte
	for _, step := range history.Steps {
		records = append(records, step.Record)
	}
	m, _, err := da.BuildBatch(records, v1Schedule, testda.GenesisPublished(t, "../spec/genesis"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestStateShardConnection(t *testing.T) {
	v, err := jsonfile.Read[struct {
		Network, Settlement, ParentBlockID, LastBlockID, BatchID                 common.Hash
		ParentAnchor, PostAnchor, Schedule, AuthListCommitment, ReplayCommitment common.Hash
		EthereumGenesis, Authentication                                          common.Hash
		ProtocolVersion                                                          protocol.ProtocolVersion
		StartHeight, EndHeight                                                   uint64
		Manifest                                                                 hexutil.Bytes
		Children                                                                 []struct {
			Program, VK, Format, TaskID common.Hash
			Inputs, Statement           hexutil.Bytes
			Facts                       []HistoryFact
		}
		Disconnected []struct {
			Name      string
			Index     int
			Statement hexutil.Bytes
			TaskID    common.Hash
		}
	}]("../spec/testvectors/da/state-shards.json")
	if err != nil {
		t.Fatal(err)
	}
	m := recoveryManifest(t)
	decoded, err := da.DecodeManifest(v.Manifest)
	if err != nil || decoded != m {
		t.Fatalf("Manifest differs from signed history: %+v %v", m, err)
	}
	if m.ReplayCommitment != v.ReplayCommitment || m.AuthListCommitment != v.AuthListCommitment {
		t.Fatalf("independent commitments differ from signed history: %+v", m)
	}
	parent := Inputs{Network: v.Network, Settlement: v.Settlement, ProtocolVersion: v.ProtocolVersion, StartHeight: v.StartHeight, EndHeight: v.EndHeight, ParentBlockID: v.ParentBlockID, LastBlockID: v.LastBlockID, ParentAnchor: v.ParentAnchor, BatchRef: v.BatchID}
	var children []StateShard
	for _, raw := range v.Children {
		var s StateShard
		s.Task.Kind = State
		s.Facts = raw.Facts
		s.Task.Route = ProgramRoute{raw.Program, raw.VK, raw.Format}
		if err := protocol.UnmarshalSSZ(&s.Task.Inputs, raw.Inputs); err != nil {
			t.Fatal(err)
		}
		if err := protocol.UnmarshalSSZ(&s.Output, raw.Statement); err != nil {
			t.Fatal(err)
		}
		dep := dependency(t, v1Schedule, s.Task)
		if dep.Task != raw.TaskID {
			t.Fatal("unexpected state task identity")
		}
		parent.Dependencies = append(parent.Dependencies, dep)
		children = append(children, s)
	}
	for _, plan := range []protocol.Schedule{v1Schedule, proofPlan(t, m.EndExecutionTime+1), proofPlan(t, m.EndExecutionTime+1, m.EndExecutionTime+2)} {
		if got, err := ScheduleCommitment(plan, v.ProtocolVersion); err != nil || got != v.Schedule {
			t.Fatal("frozen State prefix", got, err)
		}
		if err := parent.CheckStateShards(children, v.PostAnchor, v.EthereumGenesis, v.Authentication, plan, m); err != nil {
			t.Fatal(err)
		}
	}
	if parent.CheckStateShards(children, v.PostAnchor, v.EthereumGenesis, v.Authentication, proofPlan(t, m.EndExecutionTime), m) == nil {
		t.Fatal("accepted State batch ending on a version boundary")
	}
	if parent.CheckStateShards(children, v.PostAnchor, v.EthereumGenesis, children[0].Output.Authentication, v1Schedule, m) == nil {
		t.Fatal("accepted first shard facts as the Batch union")
	}
	t.Run("zero execution time", func(t *testing.T) {
		invalid := m
		invalid.StartExecutionTime = 0
		id, err := invalid.ID()
		if err != nil {
			t.Fatal(err)
		}
		p := parent
		p.BatchRef, p.Dependencies = id, nil
		changed := slices.Clone(children)
		for i := range changed {
			changed[i].Task.Inputs.BatchRef = id
			p.Dependencies = append(p.Dependencies, dependency(t, v1Schedule, changed[i].Task))
		}
		if p.CheckStateShards(changed, v.PostAnchor, v.EthereumGenesis, v.Authentication, v1Schedule, invalid) == nil {
			t.Fatal("accepted a fully rebound Batch with an impossible first Open")
		}
	})
	// Recompute the dependency before checking continuity. An unchanged
	// approval would fail on the TaskID and leave the actual join untested.
	reject := func(t *testing.T, index int, child StateShard) TaskID {
		t.Helper()
		h, err := child.Output.Commitment()
		if err != nil {
			t.Fatal(err)
		}
		child.Task.Inputs.Statement = h
		changed := slices.Clone(children)
		changed[index] = child
		p := parent
		p.Dependencies = slices.Clone(parent.Dependencies)
		p.Dependencies[index] = dependency(t, v1Schedule, child.Task)
		if p.CheckStateShards(changed, v.PostAnchor, v.EthereumGenesis, v.Authentication, v1Schedule, m) == nil {
			t.Fatal("accepted disconnected State proof")
		}
		return p.Dependencies[index].Task
	}
	for _, bad := range v.Disconnected {
		t.Run(bad.Name, func(t *testing.T) {
			child := children[bad.Index]
			if err := protocol.UnmarshalSSZ(&child.Output, bad.Statement); err != nil {
				t.Fatal(err)
			}
			if reject(t, bad.Index, child) != bad.TaskID {
				t.Fatal("unexpected recomputed State task identity")
			}
		})
	}
	for name, change := range map[string]func(*StateShard){
		"parent":         func(b *StateShard) { b.Task.Inputs.ParentAnchor[0]++ },
		"scope":          func(b *StateShard) { b.Task.Inputs.StartHeight++ },
		"overlap":        func(b *StateShard) { b.Task.Inputs.StartHeight-- },
		"schedule":       func(b *StateShard) { b.Output.Schedule[0]++ },
		"batch":          func(b *StateShard) { b.Task.Inputs.BatchRef[0]++ },
		"omitted update": func(b *StateShard) { b.Facts = b.Facts[1:] },
		"previous block": func(b *StateShard) { b.Task.Inputs.ParentBlockID[0]++ },
	} {
		t.Run(name, func(t *testing.T) {
			child := children[1]
			change(&child)
			reject(t, 1, child)
		})
	}
}

func TestSignatureRecursion(t *testing.T) {
	route := ProgramRoute{common.Hash{1}, common.Hash{2}, common.Hash{3}}
	leaf := SignatureStatement{1, common.Hash{4}, common.Hash{5}, common.Hash{6}}
	i := Inputs{Network: common.Hash{7}, StartHeight: 1, EndHeight: 1, ParentBlockID: common.Hash{8}, LastBlockID: common.Hash{9}, ProtocolVersion: 1}
	i.Statement, _ = leaf.Commitment(SignatureLeaf)
	child := Task{Kind: SignatureLeaf, Inputs: i, Route: route}
	if err := child.CheckSignatures(v1Schedule, common.Hash{6}, leaf, nil); err != nil {
		t.Fatal(err)
	}
	parent := child
	parent.Kind = SignatureRecursive
	parent.Inputs.Statement, _ = leaf.Commitment(parent.Kind)
	parent.Inputs.Dependencies = []Dependency{dependency(t, v1Schedule, child)}
	check := func(want bool) {
		t.Helper()
		if err := parent.CheckSignatures(v1Schedule, common.Hash{6}, leaf, []SignatureShard{{child, leaf}}); (err == nil) != want {
			t.Fatal("wrong signature connection", err)
		}
	}
	check(true)
	changed := leaf
	changed.HistoricalContext[0]++
	wrongParent := parent
	wrongParent.Inputs.Statement, _ = changed.Commitment(SignatureRecursive)
	if wrongParent.CheckSignatures(v1Schedule, common.Hash{6}, changed, []SignatureShard{{child, leaf}}) == nil {
		t.Fatal("substituted parent history")
	}
	wrongChild := child
	wrongChild.Inputs.Statement, _ = changed.Commitment(SignatureLeaf)
	if wrongChild.CheckSignatures(v1Schedule, common.Hash{6}, changed, nil) == nil {
		t.Fatal("substituted leaf history")
	}
	rebuilt := parent
	rebuilt.Inputs.Dependencies = []Dependency{dependency(t, v1Schedule, wrongChild)}
	if rebuilt.CheckSignatures(v1Schedule, common.Hash{6}, leaf, []SignatureShard{{wrongChild, changed}}) == nil {
		t.Fatal("approved dependency from a different history")
	}
	child.Route.FormatID[0]++
	check(false)
	child.Route.FormatID = route.FormatID
	child.Inputs.ProtocolVersion++
	check(false)
	child.Inputs.ProtocolVersion--
	other := leaf
	other.SignatureProofVersion++
	if parent.CheckSignatures(v1Schedule, common.Hash{6}, leaf, []SignatureShard{{child, other}}) == nil {
		t.Fatal("different signature proof versions")
	}
}

// Supply test-only rules for V2 and V3. These statement checks do not
// enable production execution or claim an approved Guest for either version.
func proofPlan(t *testing.T, times ...uint64) protocol.Schedule {
	t.Helper()
	var upgrades []protocol.ProtocolUpgrade
	var rules []protocol.RuleTransition
	for i, timestamp := range times {
		v := protocol.ProtocolVersion(i + 2)
		upgrades = append(upgrades, protocol.ProtocolUpgrade{Timestamp: timestamp, Version: v})
		rules = append(rules, protocol.RuleTransition{From: v - 1, To: v, Rules: protocol.V1Rules()})
	}
	plan, err := protocol.NewSchedule(1, 0, upgrades, rules...)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestSettlementStatements(t *testing.T) {
	vector, err := jsonfile.Read[struct {
		Manifest da.BatchManifest
		Batch    common.Hash
	}]("../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	m := vector.Manifest
	activation := m.StartExecutionTime
	t.Run("V1 before V2 and V3", func(t *testing.T) {
		checkSettlement(t, m, vector.Batch, v1Schedule, proofPlan(t, activation+1, activation+2), 1)
	})
}

func TestSettlementScheduleHistory(t *testing.T) {
	h := readProofHistory(t, "../spec/testvectors/schedule-history.json")
	v2, v3 := h.Upgrades[0].Timestamp, h.Upgrades[1].Timestamp
	full := proofPlan(t, v2, v3)
	// These are successive installed records. The second Open is signed
	// under V2 exactly at activation. The combined range is inadmissible.
	if _, _, err := da.BuildBatch([][]byte{h.Steps[0].Record, h.Steps[1].Record}, full, testda.GenesisPublished(t, "../spec/genesis"), nil); err == nil {
		t.Fatal("built a cross-version batch")
	}
	for i, before := range []protocol.Schedule{v1Schedule, proofPlan(t, v2)} {
		raw := [][]byte{h.Steps[i].Record}
		m, _, err := da.BuildBatch(raw, before, testda.GenesisPublished(t, "../spec/genesis"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 && m.StartExecutionTime != v2 {
			t.Fatal("missing activation-boundary fixture")
		}
		id, err := m.ID()
		if err != nil {
			t.Fatal(err)
		}
		again, _, err := da.BuildBatch(raw, full, testda.GenesisPublished(t, "../spec/genesis"), nil)
		if err != nil || again != m {
			t.Fatalf("V3 changed H%d Manifest and BatchID inputs: %v", m.StartHeight, err)
		}
		checkSettlement(t, m, id, before, full, 1)
		checkSettlement(t, m, id, before, full, 2)
	}
}

func checkSettlement(t *testing.T, m da.BatchManifest, batch common.Hash, schedule, extended protocol.Schedule, registered protocol.HistoryVersion) {
	t.Helper()
	version := schedule.VersionAt(m.StartExecutionTime)
	config := proofFixture(t)
	config.HistoryVersion = registered
	approved := SettlementRoute{
		Network: m.NetworkInstanceID, Settlement: common.Hash{2}, Registry: config.History, HistoryInstance: config.HistoryInstance,
		Rules:    checkpoint.ApprovedRules(l1source.Authority{Genesis: config.GenesisHash, Preset: l1source.Minimal}),
		Programs: make(map[common.Hash]ApprovedProgram),
	}
	// H2 is injected only for these tests. Its approval does not move a
	// Metis activation or replace the H1 deployment or checkpoint.
	approved.Rules.Versions[2] = l1source.Minimal
	p, err := config.Hash(version, m.DACodecVersion)
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := ScheduleCommitment(schedule, version)
	if err != nil {
		t.Fatal(err)
	}
	witness := HistoryWitness{config.History, checkpoint.Registration{
		Network: config.GenesisHash, Instance: config.HistoryInstance, HistoryVersion: config.HistoryVersion,
		Epoch: 2, Slot: 16, BlockRoot: common.Hash{4}, StateRoot: common.Hash{5},
	}}
	id, err := witness.Registration.ID()
	if err != nil {
		t.Fatal(err)
	}
	facts := []HistoryFact{{Slot: 1, BeaconRoot: common.Hash{5}, ExecutionHash: common.Hash{6}}}
	digest, err := HistoryFactsDigest(m.NetworkInstanceID, config.GenesisHash, facts)
	if err != nil {
		t.Fatal(err)
	}
	history := HistoryStatement{config.HistoryVersion, config.GenesisHash, config.HistoryInstance, id, digest}
	claims, err := (da.SettledManifests{m}).Claims(schedule)
	if err != nil {
		t.Fatal(err)
	}
	var words [28]common.Hash
	words[0], words[1], words[2], words[3] = m.NetworkInstanceID, common.Hash{2}, p, prefix
	words[4], words[5], words[6], words[7] = claims.BatchCommitment, claims.ReplayCommitment, claims.RangePublicationCommitment, history.Checkpoint
	words[8], words[9] = uintWord(m.StartHeight-1), m.ParentBlockID
	words[18], words[19] = uintWord(m.EndHeight), m.LastBlockID
	raw := make([]byte, 0, protocol.SettlementPublicValuesBytes)
	for _, w := range words {
		raw = append(raw, w[:]...)
	}
	route := ProgramRoute{config.SettlementProgram.AggregationProgramID, common.Hash{2}, common.Hash{3}}
	i := Inputs{Network: m.NetworkInstanceID, Settlement: words[1], StartHeight: m.StartHeight, EndHeight: m.EndHeight, ParentBlockID: m.ParentBlockID,
		LastBlockID: m.LastBlockID, ProtocolVersion: version, ParentAnchor: crypto.Keccak256Hash(raw[256:576]), BatchRef: claims.BatchCommitment, HistoryCheckpoint: history.Checkpoint}
	i.Statement, err = Settlement(p, prefix, raw)
	if err != nil {
		t.Fatal(err)
	}
	parent := Task{Kind: SettlementAggregation, Inputs: i, Route: route}
	state := StateStatement{
		PostAnchor:    crypto.Keccak256Hash(raw[576:]),
		AccumulatorIn: protocol.InitialAuthListCommitment(i.Network, version, i.StartHeight, i.EndHeight, i.ParentBlockID), AccumulatorOut: m.AuthListCommitment,
		ReplayIn: m.InitialReplayCommitment(), ReplayOut: m.ReplayCommitment,
		Records: m.ReplayCommitment, Requests: common.Hash{8}, Authentication: history.Facts, Schedule: prefix,
	}
	batches := []SettlementBatch{{m, state, facts}}
	program := ApprovedProgram{ProofConfig: config.ProofConfig, Aggregation: route, Children: make(map[TaskKind]ProgramRoute), Enabled: true}
	var children []Task
	for _, k := range []TaskKind{State, DataAvailability, PublicSignatureRange, History} {
		c := Task{Kind: k, Route: route, Inputs: i}
		c.Route.ProgramID = common.Hash{byte(k)}
		program.Children[k] = c.Route
		if k != History {
			c.Inputs.BatchRef = batch
		}
		switch k {
		case DataAvailability:
			s, err := Availability(m)
			if err != nil {
				t.Fatal(err)
			}
			c.Inputs.Statement, err = s.Commitment()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.CheckAvailability(m, schedule); err != nil {
				t.Fatal(err)
			}
			bad := m
			bad.StartExecutionTime++
			if c.CheckAvailability(bad, schedule) == nil {
				t.Fatal("unbound manifest")
			}
		case History:
			c.Inputs.Statement, err = history.Commitment()
			if err != nil || c.CheckHistory(approved, registered, witness, state.Authentication) != nil {
				t.Fatal("history statement", err)
			}
		case PublicSignatureRange:
			j := protocol.SignaturePublicValues{NetworkInstanceID: i.Network, ProtocolVersion: version, SignatureProofVersion: 1, StartHeight: i.StartHeight, EndHeight: i.EndHeight, ParentBlockID: i.ParentBlockID, LastBlockID: i.LastBlockID, AuthListCommitment: m.AuthListCommitment}
			c.Inputs.Statement = j.ContextID()
		case State:
			c.Inputs.Statement, err = state.Commitment()
			if err != nil {
				t.Fatal(err)
			}
		}
		children = append(children, c)
		parent.Inputs.Dependencies = append(parent.Inputs.Dependencies, dependency(t, schedule, c))
	}
	h1program := program
	h1program.HistoryVersion = 1
	h1hash, err := h1program.Hash(version, m.DACodecVersion)
	if err != nil {
		t.Fatal(err)
	}
	approved.Programs[h1hash] = h1program
	frozen := dependency(t, schedule, parent)
	err = parent.CheckSettlement(approved, registered, schedule, batches, raw, children, witness)
	if (registered == 1) != (err == nil) {
		t.Fatal("new checkpoint must wait for its exact proof pair", registered, err)
	}
	approved.Programs[p] = program
	if registered == 2 {
		h1 := approved
		h1.Rules = checkpoint.ApprovedRules(l1source.Authority{Genesis: config.GenesisHash, Preset: l1source.Minimal})
		if parent.CheckSettlement(h1, registered, schedule, batches, raw, children, witness) == nil {
			t.Fatal("program approval cannot add H2 support to an H1 verifier")
		}
	}
	for _, wrong := range []protocol.HistoryVersion{0, 3 - registered} {
		if parent.CheckSettlement(approved, wrong, schedule, batches, raw, children, witness) == nil {
			t.Fatal("unregistered or substituted checkpoint version", wrong)
		}
	}
	for _, plan := range []protocol.Schedule{schedule, extended} {
		if err := parent.CheckSettlement(approved, registered, plan, batches, raw, children, witness); err != nil {
			t.Fatal(err)
		}
		if dependency(t, plan, parent) != frozen {
			t.Fatal("future activation changed frozen task")
		}
	}
	// Deployment approvals are checked independently of the program hash.
	for name, edit := range map[string]func(*SettlementRoute){
		"L2 network":          func(c *SettlementRoute) { c.Network[0] ^= 1 },
		"Settlement instance": func(c *SettlementRoute) { c.Settlement[0] ^= 1 },
		"Ethereum genesis":    func(c *SettlementRoute) { c.Rules.Genesis[0] ^= 1 },
		"Registry":            func(c *SettlementRoute) { c.Registry[0] ^= 1 },
		"Registry instance":   func(c *SettlementRoute) { c.HistoryInstance[0] ^= 1 },
	} {
		other := approved
		edit(&other)
		if children[3].CheckHistory(other, registered, witness, state.Authentication) == nil ||
			parent.CheckSettlement(other, registered, extended, batches, raw, children, witness) == nil {
			t.Errorf("accepted wrong %s approval", name)
		}
	}
	badWitness := witness
	badWitness.Registration.StateRoot[0] ^= 1
	if parent.CheckSettlement(approved, registered, extended, batches, raw, children, badWitness) == nil {
		t.Fatal("accepted another checkpoint preimage")
	}
	// Rebind the History child and its dependency so only the relationship
	// to the approved Ethereum route and the State output can reject it.
	for name, edit := range map[string]func(*checkpoint.Registration, *common.Hash){
		"Ethereum genesis":  func(r *checkpoint.Registration, _ *common.Hash) { r.Network[0] ^= 1 },
		"Registry instance": func(r *checkpoint.Registration, _ *common.Hash) { r.Instance[0] ^= 1 },
		"checkpoint":        func(r *checkpoint.Registration, _ *common.Hash) { r.BlockRoot[0] ^= 1 },
		"history facts":     func(_ *checkpoint.Registration, facts *common.Hash) { facts[0] ^= 1 },
	} {
		otherWitness, facts := witness, history.Facts
		edit(&otherWitness.Registration, &facts)
		reg := otherWitness.Registration
		otherID, err := reg.ID()
		if err != nil {
			t.Fatal(err)
		}
		other := HistoryStatement{reg.HistoryVersion, reg.Network, reg.Instance, otherID, facts}
		otherConfig := approved
		otherConfig.Rules.Genesis, otherConfig.HistoryInstance = reg.Network, reg.Instance
		altered := slices.Clone(children)
		altered[3].Inputs.HistoryCheckpoint = other.Checkpoint
		altered[3].Inputs.Statement, err = other.Commitment()
		if err != nil || altered[3].CheckHistory(otherConfig, registered, otherWitness, facts) != nil {
			t.Fatal("individually valid History child required", name, err)
		}
		changed := parent
		changed.Inputs.Dependencies = slices.Clone(parent.Inputs.Dependencies)
		changed.Inputs.Dependencies[3] = dependency(t, schedule, altered[3])
		if changed.CheckSettlement(approved, registered, extended, batches, raw, altered, otherWitness) == nil {
			t.Errorf("accepted disconnected History child with different %s", name)
		}
	}
	// Independently approve a second program at the same V/H. The original
	// remains eligible until disabled. Neither approval changes historical IDs.
	alternate := program
	alternate.Aggregation.ProgramID[0] ^= 1
	alternate.Aggregation.VerifyingKeyID[0] ^= 1
	alternate.SettlementProgram.AggregationProgramID = alternate.Aggregation.ProgramID
	alternate.SettlementProgram.VerificationKeyCommitment[0] ^= 1
	p2, err := alternate.Hash(version, m.DACodecVersion)
	if err != nil || p2 == p {
		t.Fatal("missing independent program binding", err)
	}
	approved.Programs[p2] = alternate
	raw2 := slices.Clone(raw)
	copy(raw2[64:96], p2[:])
	parent2 := parent
	parent2.Route = alternate.Aggregation
	parent2.Inputs.Statement, err = Settlement(p2, prefix, raw2)
	if err != nil || parent2.CheckSettlement(approved, registered, extended, batches, raw2, children, witness) != nil || dependency(t, schedule, parent2) == frozen {
		t.Fatal("independent program was not selectable", err)
	}
	if err := parent.CheckSettlement(approved, registered, extended, batches, raw, children, witness); err != nil {
		t.Fatal("new program displaced the pending route", err)
	}
	disabled := program
	disabled.Enabled = false
	approved.Programs[p] = disabled
	if parent.CheckSettlement(approved, registered, extended, batches, raw, children, witness) == nil || parent2.CheckSettlement(approved, registered, extended, batches, raw2, children, witness) != nil || dependency(t, extended, parent) != frozen {
		t.Fatal("disable did not isolate future admission")
	}
	approved.Programs[p] = program
	for _, field := range []string{"program", "vk", "format"} {
		replaced := slices.Clone(children)
		switch field {
		case "program":
			replaced[1].Route.ProgramID[0] ^= 1
		case "vk":
			replaced[1].Route.VerifyingKeyID[0] ^= 1
		case "format":
			replaced[1].Route.FormatID[0] ^= 1
		}
		changed := parent
		changed.Inputs.Dependencies = slices.Clone(parent.Inputs.Dependencies)
		changed.Inputs.Dependencies[1] = dependency(t, schedule, replaced[1])
		if changed.CheckSettlement(approved, registered, extended, batches, raw, replaced, witness) == nil {
			t.Fatal("accepted worker-selected child", field)
		}
	}
	swapped := parent
	swapped.Route.ProgramID[0] ^= 1
	if dependency(t, extended, swapped).Task == frozen.Task || swapped.CheckSettlement(approved, registered, extended, batches, raw, children, witness) == nil {
		t.Fatal("unapproved aggregation program retained the task or passed admission")
	}
	if version == 2 {
		// V2 remains the active version in this candidate plan. Only the
		// prefix is different. A witness for that plan must be rejected.
		candidate := proofPlan(t, m.StartExecutionTime-1)
		if parent.CheckSettlement(approved, registered, candidate, batches, raw, children, witness) == nil {
			t.Fatal("candidate prefix accepted for a frozen proof")
		}
		if _, err := parent.ID(v1Schedule); err == nil {
			t.Fatal("task for unsupported rules")
		}
	} else if parent.CheckSettlement(approved, registered, proofPlan(t, m.StartExecutionTime), batches, raw, children, witness) == nil {
		t.Fatal("old proof at new activation")
	}
	children[0], children[1] = children[1], children[0]
	if parent.CheckSettlement(approved, registered, schedule, batches, raw, children, witness) == nil {
		t.Fatal("substituted child order")
	}
	children[0], children[1] = children[1], children[0]
	for _, start := range []int{256, 576} {
		for _, offset := range []int{0, 3*32 + 23, 6 * 32, 6*32 + 31, 9*32 + 23} {
			wrong := slices.Clone(raw)
			wrong[start+offset] = 2
			if _, err := Settlement(p, prefix, wrong); err == nil {
				t.Fatal("accepted noncanonical StateAnchor at byte", start+offset)
			}
		}
	}
	for _, pos := range []int{0, 32, 64, 96, 128, 160, 192, 224, 256 + 31, 576 + 31, len(raw) - 1} {
		wrong := slices.Clone(raw)
		wrong[pos]++
		changed := parent
		changed.Inputs.Statement, err = Settlement(common.Hash(wrong[64:96]), common.Hash(wrong[96:128]), wrong)
		if err != nil {
			t.Fatal(err)
		}
		if changed.CheckSettlement(approved, registered, schedule, batches, wrong, children, witness) == nil {
			t.Fatal("accepted re-committed incorrect journal at", pos)
		}
	}
	badState := state
	badState.Schedule[0] ^= 1
	children[0].Inputs.Statement, err = badState.Commitment()
	if err != nil {
		t.Fatal(err)
	}
	parent.Inputs.Dependencies[0] = dependency(t, schedule, children[0])
	if parent.CheckSettlement(approved, registered, schedule, []SettlementBatch{{m, badState, facts}}, raw, children, witness) == nil {
		t.Fatal("re-approved State aggregate differs from journal prefix")
	}
	old := append(slices.Clone(raw[:96]), raw[128:]...)
	if _, err := Settlement(p, prefix, old); err == nil {
		t.Fatal("accepted old 864-byte journal")
	}
}

func TestStatementVectors(t *testing.T) {
	v, err := jsonfile.Read[struct {
		SignatureContextID common.Hash
		SettlementArtifact struct {
			SSZ        hexutil.Bytes
			ArtifactID common.Hash
		}
		Vectors []struct {
			Kind       TaskKind
			SSZ        hexutil.Bytes
			Commitment common.Hash
			Invalid    []struct {
				Reason string
				SSZ    hexutil.Bytes
			}
		}
	}]("../spec/testvectors/da/statements.json")
	if err != nil {
		t.Fatal(err)
	}
	j, err := jsonfile.Read[struct {
		Values protocol.SignaturePublicValues
	}]("../spec/testvectors/da/signature-public-values.json")
	if err != nil || j.Values.ContextID() != v.SignatureContextID {
		t.Fatal("incorrect signature context", err)
	}
	r, err := jsonfile.Read[struct{ PublicValues hexutil.Bytes }]("../spec/testvectors/da/current-range.json")
	if err != nil {
		t.Fatal(err)
	}
	var artifact protocol.ProofArtifact
	if err := protocol.UnmarshalSSZ(&artifact, v.SettlementArtifact.SSZ); err != nil {
		t.Fatal(err)
	}
	if id, err := artifact.ID(); err != nil || id != v.SettlementArtifact.ArtifactID ||
		!bytes.Equal(artifact.PublicValues, r.PublicValues) || !bytes.Equal(artifact.Proof, crypto.Keccak256(r.PublicValues)) {
		t.Fatal("incorrect settlement artifact", id, err)
	}
	artifact.PublicValues = slices.Delete(artifact.PublicValues, 96, 128)
	if _, err := artifact.ID(); err == nil {
		t.Fatal("accepted old settlement artifact")
	}
	prefix, err := ScheduleCommitment(v1Schedule, protocol.ProtocolV1)
	if err != nil {
		t.Fatal(err)
	}
	commit := func(k TaskKind, raw []byte) (common.Hash, error) {
		switch k {
		case SignatureLeaf, SignatureRecursive:
			var s SignatureStatement
			if err := protocol.UnmarshalSSZ(&s, raw); err != nil {
				return common.Hash{}, err
			}
			return s.Commitment(k)
		case DataAvailability:
			var s AvailabilityStatement
			if err := protocol.UnmarshalSSZ(&s, raw); err != nil {
				return common.Hash{}, err
			}
			return s.Commitment()
		case History:
			var s HistoryStatement
			if err := protocol.UnmarshalSSZ(&s, raw); err != nil {
				return common.Hash{}, err
			}
			return s.Commitment()
		case SettlementAggregation:
			var s SettlementStatement
			if err := protocol.UnmarshalSSZ(&s, raw); err != nil {
				return common.Hash{}, err
			}
			if s.PublicValuesHash != crypto.Keccak256Hash(r.PublicValues) {
				return common.Hash{}, errors.New("public values differ")
			}
			return Settlement(s.ProofConfigHash, prefix, r.PublicValues)
		default:
			return common.Hash{}, errors.New("unknown statement")
		}
	}
	for _, item := range v.Vectors {
		if got, err := commit(item.Kind, item.SSZ); err != nil || got != item.Commitment {
			t.Fatalf("kind %d got %s %v", item.Kind, got, err)
		}
		for _, bad := range item.Invalid {
			if _, err := commit(item.Kind, bad.SSZ); err == nil {
				t.Fatalf("kind %d accepted %s", item.Kind, bad.Reason)
			}
		}
	}
}

// Separate per-Batch folds and independent child routes meet at one endpoint.
// Recompute changed dependencies before testing a join, so a stale TaskID cannot
// mask a missing check of the actual statements.
func TestMultiBatchSettlement(t *testing.T) {
	h := readProofHistory(t, "../spec/testvectors/requests/TestMaximumRecoveryRecords.json")
	var manifests da.SettledManifests
	for _, step := range h.Steps[:2] {
		m, blobs, err := da.BuildBatch([][]byte{step.Record}, v1Schedule, testda.GenesisPublished(t, "../spec/genesis"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := da.RecoverBatch(m, blobs, v1Schedule, testda.GenesisPublished(t, "../spec/genesis")); err != nil {
			t.Fatal(err)
		}
		manifests = append(manifests, m)
	}
	first, last := manifests.First(), manifests.Last()
	claims, err := manifests.Claims(v1Schedule)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manifests.Claims(proofPlan(t, last.StartExecutionTime)); err == nil {
		t.Fatal("accepted cross-version settlement")
	}
	f := proofFixture(t)
	approved := ApprovedProgram{ProofConfig: f.ProofConfig, Enabled: true, Aggregation: ProgramRoute{f.SettlementProgram.AggregationProgramID, common.Hash{1}, common.Hash{2}}, Children: map[TaskKind]ProgramRoute{}}
	for _, kind := range []TaskKind{State, DataAvailability, PublicSignatureRange, History} {
		approved.Children[kind] = ProgramRoute{common.Hash{byte(kind)}, common.Hash{3}, common.Hash{4}}
	}
	p, err := approved.Hash(1, da.DevelopmentCodecVersion)
	if err != nil {
		t.Fatal(err)
	}
	route := SettlementRoute{Network: first.NetworkInstanceID, Settlement: common.Hash{2}, Registry: f.History, HistoryInstance: f.HistoryInstance,
		Rules: checkpoint.ApprovedRules(l1source.Authority{Genesis: f.GenesisHash, Preset: l1source.Minimal}), Programs: map[common.Hash]ApprovedProgram{p: approved}}
	witness := HistoryWitness{f.History, checkpoint.Registration{Network: f.GenesisHash, Instance: f.HistoryInstance, HistoryVersion: 1, Epoch: 2, Slot: 16, BlockRoot: common.Hash{4}, StateRoot: common.Hash{5}}}
	id, err := witness.Registration.ID()
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := ScheduleCommitment(v1Schedule, 1)
	if err != nil {
		t.Fatal(err)
	}
	var raw []byte
	for _, word := range [28]common.Hash{route.Network, route.Settlement, p, prefix, claims.BatchCommitment, claims.ReplayCommitment, claims.RangePublicationCommitment, id,
		uintWord(first.StartHeight - 1), first.ParentBlockID, 18: uintWord(last.EndHeight), 19: last.LastBlockID} {
		raw = append(raw, word[:]...)
	}
	i := Inputs{Network: route.Network, Settlement: route.Settlement, ProtocolVersion: 1, StartHeight: first.StartHeight, EndHeight: last.EndHeight, ParentBlockID: first.ParentBlockID, LastBlockID: last.LastBlockID,
		ParentAnchor: crypto.Keccak256Hash(raw[256:576]), BatchRef: claims.BatchCommitment, HistoryCheckpoint: id}
	i.Statement, err = Settlement(p, prefix, raw)
	if err != nil {
		t.Fatal(err)
	}
	parent := Task{Kind: SettlementAggregation, Route: approved.Aggregation, Inputs: i}
	anchors := []common.Hash{i.ParentAnchor, {9}, crypto.Keccak256Hash(raw[576:])}
	facts := []HistoryFact{{3, common.Hash{1}, common.Hash{2}}, {5, common.Hash{3}, common.Hash{4}}}
	var children []Task
	var batches []SettlementBatch
	for k, m := range manifests {
		scope := i
		scope.StartHeight, scope.EndHeight, scope.ParentBlockID, scope.LastBlockID = m.StartHeight, m.EndHeight, m.ParentBlockID, m.LastBlockID
		scope.BatchRef, err = m.ID()
		if err != nil {
			t.Fatal(err)
		}
		scope.ParentAnchor = anchors[k]
		used := facts[:k+1]
		digest, err := HistoryFactsDigest(route.Network, f.GenesisHash, used)
		if err != nil {
			t.Fatal(err)
		}
		state := StateStatement{PostAnchor: anchors[k+1], AccumulatorIn: protocol.InitialAuthListCommitment(route.Network, 1, m.StartHeight, m.EndHeight, m.ParentBlockID), AccumulatorOut: m.AuthListCommitment,
			ReplayIn: m.InitialReplayCommitment(), ReplayOut: m.ReplayCommitment, Records: m.ReplayCommitment, Requests: common.Hash{6}, Authentication: digest, Schedule: prefix}
		batches = append(batches, SettlementBatch{m, state, used})
		stateID, err := state.Commitment()
		if err != nil {
			t.Fatal(err)
		}
		availability, err := Availability(m)
		if err != nil {
			t.Fatal(err)
		}
		daID, err := availability.Commitment()
		if err != nil {
			t.Fatal(err)
		}
		signature := protocol.SignaturePublicValues{NetworkInstanceID: route.Network, ProtocolVersion: 1, SignatureProofVersion: 1, StartHeight: m.StartHeight, EndHeight: m.EndHeight, ParentBlockID: m.ParentBlockID, LastBlockID: m.LastBlockID, AuthListCommitment: m.AuthListCommitment}
		for j, kind := range []TaskKind{State, DataAvailability, PublicSignatureRange} {
			scope.Statement = []common.Hash{stateID, daID, signature.ContextID()}[j]
			children = append(children, Task{Kind: kind, Route: approved.Children[kind], Inputs: scope})
		}
	}
	union, err := HistoryFactsDigest(route.Network, f.GenesisHash, facts)
	if err != nil {
		t.Fatal(err)
	}
	history := HistoryStatement{1, f.GenesisHash, f.HistoryInstance, id, union}
	i.Statement, err = history.Commitment()
	if err != nil {
		t.Fatal(err)
	}
	children = append(children, Task{Kind: History, Route: approved.Children[History], Inputs: i})
	check := func(bs []SettlementBatch, cs []Task) error {
		task := parent
		for _, child := range cs {
			task.Inputs.Dependencies = append(task.Inputs.Dependencies, dependency(t, v1Schedule, child))
		}
		return task.CheckSettlement(route, 1, v1Schedule, bs, raw, cs, witness)
	}
	if err := check(batches, children); err != nil {
		t.Fatal("two verified Batches", err)
	}
	// Rebind both children and the parent dependencies so that only the
	// authenticated checkpoint limits which final anchor can be consumed.
	r := witness.Registration
	for _, tc := range []struct {
		slot uint64
		root common.Hash
		ok   bool
	}{{r.Slot, r.BlockRoot, true}, {r.Slot, common.Hash{7}, false}, {r.Slot + 1, r.BlockRoot, false}} {
		bs, cs := slices.Clone(batches), slices.Clone(children)
		bs[1].Facts = slices.Clone(bs[1].Facts)
		bs[1].Facts[1].Slot, bs[1].Facts[1].BeaconRoot = tc.slot, tc.root
		digest, err := HistoryFactsDigest(route.Network, f.GenesisHash, bs[1].Facts)
		if err != nil {
			t.Fatal(err)
		}
		bs[1].State.Authentication = digest
		if cs[3].Inputs.Statement, err = bs[1].State.Commitment(); err != nil {
			t.Fatal(err)
		}
		hs := history
		hs.Facts = digest
		if cs[6].Inputs.Statement, err = hs.Commitment(); err != nil {
			t.Fatal(err)
		}
		if err := check(bs, cs); (err == nil) != tc.ok {
			t.Fatal("history checkpoint boundary", tc, err)
		}
	}
	for name, edit := range map[string]func([]SettlementBatch, []Task){
		"state join":       func(_ []SettlementBatch, cs []Task) { cs[3].Inputs.ParentAnchor[0] ^= 1 },
		"DA order":         func(_ []SettlementBatch, cs []Task) { cs[1], cs[4] = cs[4], cs[1] },
		"signature scope":  func(_ []SettlementBatch, cs []Task) { cs[5].Inputs.Statement = cs[2].Inputs.Statement },
		"omitted UPDATE":   func(bs []SettlementBatch, _ []Task) { bs[1].Facts = bs[0].Facts },
		"wrong checkpoint": func(_ []SettlementBatch, cs []Task) { cs[3].Inputs.HistoryCheckpoint[0] ^= 1 },
		"history prefix only": func(_ []SettlementBatch, cs []Task) {
			hs := history
			hs.Facts = batches[0].State.Authentication
			cs[6].Inputs.Statement, _ = hs.Commitment()
		},
		"substituted BatchID": func(_ []SettlementBatch, cs []Task) { cs[1].Inputs.BatchRef = claims.BatchCommitment },
		"duplicate":           func(bs []SettlementBatch, _ []Task) { bs[1] = bs[0] },
	} {
		bs, cs := slices.Clone(batches), slices.Clone(children)
		edit(bs, cs)
		if check(bs, cs) == nil {
			t.Error("accepted", name)
		}
	}
}
