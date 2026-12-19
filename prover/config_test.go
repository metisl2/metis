package prover

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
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
	GloasEpoch, SlotsPerEpoch             uint64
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
	other.GloasEpoch++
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
