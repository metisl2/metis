package prover

import (
	"maps"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

type expectedProofInputs struct {
	ProtocolVersion                     protocol.ProtocolVersion
	ScheduleCommitment, ProofConfigHash common.Hash
}

type configFixture struct {
	ProofConfig
	Network, GenesisHash, HistoryInstance common.Hash
	History                               common.Address
	SlotsPerEpoch                         uint64
	HistoryUpgrade                        struct {
		HistoryVersion protocol.HistoryVersion
		Prefixes       []expectedProofInputs
	}
	InitialProtocolVersion      protocol.ProtocolVersion
	UpgradeTimestamps           []uint64
	UpgradeVersions             []protocol.ProtocolVersion
	SettlementProgramCommitment common.Hash
	Prefixes                    []expectedProofInputs
	Candidate                   struct {
		Timestamp uint64
		expectedProofInputs
	}
}

func proofFixture(t *testing.T) configFixture {
	t.Helper()
	f, err := jsonfile.Read[configFixture]("../spec/testvectors/da/settlement-config.json")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestProofInputs(t *testing.T) {
	f := proofFixture(t)
	if got, err := f.SettlementProgram.Commitment(); err != nil || got != f.SettlementProgramCommitment {
		t.Fatal("program commitment", got, err)
	}
	var upgrades []protocol.ProtocolUpgrade
	for i, v := range f.UpgradeVersions {
		upgrades = append(upgrades, protocol.ProtocolUpgrade{Version: v, Timestamp: f.UpgradeTimestamps[i]})
	}
	check := func(plan []protocol.ProtocolUpgrade, want expectedProofInputs, announced bool) {
		t.Helper()
		schedule, err := protocol.NewSchedule(f.InitialProtocolVersion, 0, plan)
		if err != nil {
			t.Fatal(err)
		}
		prefix, err := ScheduleCommitment(schedule, want.ProtocolVersion)
		if !announced {
			if err == nil {
				t.Fatal("unannounced proof version", want.ProtocolVersion)
			}
			return
		}
		if err != nil || prefix != want.ScheduleCommitment {
			t.Fatal("schedule prefix", want.ProtocolVersion, prefix, err)
		}
		if got, err := f.Hash(want.ProtocolVersion, da.DevelopmentCodecVersion); err != nil || got != want.ProofConfigHash {
			t.Fatal("proof config", want.ProtocolVersion, got, err)
		}
	}
	for n := 0; n <= len(upgrades); n++ {
		for i, expected := range f.Prefixes {
			check(upgrades[:n], expected, i <= n)
		}
	}
	alternate := f.Candidate
	check([]protocol.ProtocolUpgrade{{Version: alternate.ProtocolVersion, Timestamp: alternate.Timestamp}}, alternate.expectedProofInputs, true)
	// Change the approved deployment while keeping protocol and program fixed.
	other := f
	other.Network[0] ^= 1
	other.GenesisHash[0] ^= 1
	other.History[0] ^= 1
	other.HistoryInstance[0] ^= 1
	other.SlotsPerEpoch = 32
	if got, err := other.Hash(1, da.DevelopmentCodecVersion); err != nil || got != f.Prefixes[0].ProofConfigHash {
		t.Fatal("deployment changed reusable proof hash", got, err)
	}
	if alternate.ProofConfigHash != f.Prefixes[1].ProofConfigHash || alternate.ScheduleCommitment == f.Prefixes[1].ScheduleCommitment {
		t.Fatal("candidate activation must affect only the schedule commitment")
	}
	if _, err := f.Hash(0, da.DevelopmentCodecVersion); err == nil {
		t.Fatal("missing protocol version")
	}
	for _, bad := range []uint32{0, 2} {
		if _, err := f.Hash(1, protocol.DACodecVersion(bad)); err == nil {
			t.Fatal("unsupported DA codec")
		}

	}
	zero := f.ProofConfig
	zero.HistoryVersion = 0
	if _, err := zero.Hash(1, da.DevelopmentCodecVersion); err == nil {
		t.Fatal("zero history version")
	}
	second := f.ProofConfig
	second.HistoryVersion = f.HistoryUpgrade.HistoryVersion
	if second.HistoryVersion != 2 || len(f.HistoryUpgrade.Prefixes) != len(f.Prefixes) {
		t.Fatal("missing independent history upgrade")
	}
	for i, want := range f.HistoryUpgrade.Prefixes {
		got, err := second.Hash(want.ProtocolVersion, da.DevelopmentCodecVersion)
		if err != nil || got != want.ProofConfigHash || got == f.Prefixes[i].ProofConfigHash || want.ScheduleCommitment != f.Prefixes[i].ScheduleCommitment {
			t.Fatal("history upgrade changed the schedule or failed to bind the proof pair", want.ProtocolVersion, got, err)
		}
	}
	f.SettlementProgram.VerificationKeyCommitment[0] ^= 1
	if got, err := f.Hash(1, da.DevelopmentCodecVersion); err != nil || got == f.Prefixes[0].ProofConfigHash {
		t.Fatal("missing VK binding", err)
	}
	f.SettlementProgram.VerificationKeyCommitment = common.Hash{}
	if _, err := f.Hash(1, da.DevelopmentCodecVersion); err == nil {
		t.Fatal("missing approved program")
	}
}

func TestRecoveryUsesApprovedHistoricalProgram(t *testing.T) {
	f := proofFixture(t)
	keys := map[TaskKind]ProgramRoute{}
	for _, kind := range []TaskKind{DataAvailability, State, PublicSignatureRange, History} {
		keys[kind] = ProgramRoute{ProgramID: common.Hash{byte(kind)}, VerifyingKeyID: common.Hash{byte(kind) + 10}, FormatID: common.Hash{byte(kind) + 20}}
	}
	p := ApprovedProgram{
		ProofConfig: f.ProofConfig, Children: keys,
		Aggregation: ProgramRoute{f.SettlementProgram.AggregationProgramID, f.SettlementProgram.VerificationKeyCommitment, f.SettlementProgram.BackendJournalSchema},
	}
	settlement := checkpoint.AcceptedRoute{Network: f.Network, Instance: common.Hash{3}}
	registry := checkpoint.RegistryRoute{Registry: f.History, HistoryInstance: f.HistoryInstance}
	rules := checkpoint.ApprovedRules(l1source.Authority{Genesis: f.GenesisHash, Preset: l1source.Minimal})
	upgraded := p
	upgraded.HistoryVersion = f.HistoryUpgrade.HistoryVersion
	rules.Versions[upgraded.HistoryVersion] = l1source.Mainnet
	current, old := f.HistoryUpgrade.Prefixes[0].ProofConfigHash, f.Prefixes[0].ProofConfigHash
	route := SettlementRoute{Network: f.Network, Settlement: settlement.Instance, HistoryInstance: f.HistoryInstance, Registry: f.History, Rules: rules, Programs: map[common.Hash]ApprovedProgram{old: p, current: upgraded}}
	permits := func(r SettlementRoute, hash common.Hash) bool {
		return r.ApprovesHistoricalProgram(settlement, registry, rules, hash, f.InitialProtocolVersion, da.DevelopmentCodecVersion)
	}
	if p.Enabled || !permits(route, old) || !permits(route, current) {
		t.Fatal("disabled historical releases must retain approved semantics")
	}
	for _, tc := range []struct {
		name    string
		hash    common.Hash
		version protocol.ProtocolVersion
		codec   protocol.DACodecVersion
	}{
		{"unknown program", common.Hash{1}, f.InitialProtocolVersion, da.DevelopmentCodecVersion},
		{"wrong protocol", old, 2, da.DevelopmentCodecVersion},
		{"wrong codec", old, f.InitialProtocolVersion, 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if route.ApprovesHistoricalProgram(settlement, registry, rules, tc.hash, tc.version, tc.codec) {
				t.Fatal("unapproved profile authorized History substitution")
			}
		})
	}
	for name, change := range map[string]func(*ApprovedProgram){
		"wrong History":     func(x *ApprovedProgram) { x.HistoryVersion = upgraded.HistoryVersion },
		"aggregate":         func(x *ApprovedProgram) { x.Aggregation.ProgramID[0]++ },
		"key":               func(x *ApprovedProgram) { x.SettlementProgram.VerificationKeyCommitment[0]++ },
		"child set":         func(x *ApprovedProgram) { x.SettlementProgram.ChildProgramsCommitment[0]++ },
		"missing State":     func(x *ApprovedProgram) { delete(x.Children, State) },
		"missing History":   func(x *ApprovedProgram) { delete(x.Children, History) },
		"missing DA":        func(x *ApprovedProgram) { delete(x.Children, DataAvailability) },
		"missing Signature": func(x *ApprovedProgram) { delete(x.Children, PublicSignatureRange) },
		"incomplete DA key": func(x *ApprovedProgram) {
			d := x.Children[DataAvailability]
			d.VerifyingKeyID = common.Hash{}
			x.Children[DataAvailability] = d
		},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := p
			candidate.Children = maps.Clone(p.Children)
			change(&candidate)
			modified := route
			modified.Programs = maps.Clone(route.Programs)
			modified.Programs[old] = candidate
			if permits(modified, old) || !permits(modified, current) {
				t.Fatal("historical approval escaped route pin")
			}
		})
	}
	for name, change := range map[string]func(*SettlementRoute){
		"registry instance":   func(r *SettlementRoute) { r.HistoryInstance[0]++ },
		"settlement instance": func(r *SettlementRoute) { r.Settlement[0]++ },
		"network":             func(r *SettlementRoute) { r.Network[0]++ },
	} {
		t.Run(name, func(t *testing.T) {
			modified := route
			change(&modified)
			if permits(modified, old) {
				t.Fatal("approval crossed deployment boundary")
			}
		})
	}
	t.Run("removed release", func(t *testing.T) {
		modified := route
		modified.Programs = maps.Clone(route.Programs)
		delete(modified.Programs, old)
		if permits(modified, old) || !permits(modified, current) {
			t.Fatal("removed release still authorizes recovery")
		}
	})
}
