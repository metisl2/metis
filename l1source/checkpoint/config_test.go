package checkpoint

import (
	"math"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

// Captured Fulu header, independently encoded by the deployment tools and
// registered through EIP-4788 in HistoryRegistry.t.sol.
func TestHistoryVersionBinding(t *testing.T) {
	v, err := jsonfile.Read[struct {
		Registration
		CheckpointID common.Hash
	}]("../../spec/testvectors/da/history-checkpoint.json")
	if err != nil {
		t.Fatal(err)
	}
	route := RegistryRoute{HistoryInstance: v.Instance}
	rules := ApprovedRules(l1source.Authority{Genesis: v.Network, GloasEpoch: math.MaxUint64, Preset: l1source.Mainnet})
	anchor, err := route.Anchor(v.Registration, v.CheckpointID, HistoryV1, rules)
	if err != nil || anchor.Slot != 64 || anchor.StateRoot != v.StateRoot {
		t.Fatal("shared checkpoint", anchor, err)
	}
	for name, edit := range map[string]func(*Registration){
		"Ethereum network":  func(r *Registration) { r.Network[0] ^= 1 },
		"Registry instance": func(r *Registration) { r.Instance[0] ^= 1 },
		"history version":   func(r *Registration) { r.HistoryVersion++ },
	} {
		other := v.Registration
		edit(&other)
		id, err := other.ID()
		if err != nil || id == v.CheckpointID {
			t.Errorf("checkpoint ID does not bind %s: %v", name, err)
		}
		if _, err := route.Anchor(other, id, other.HistoryVersion, rules); err == nil {
			t.Errorf("accepted unapproved %s", name)
		}
	}
	for _, version := range []protocol.HistoryVersion{0, 2} {
		if _, err := route.Anchor(v.Registration, v.CheckpointID, version, rules); err == nil {
			t.Fatal("wrong authenticated checkpoint version", version)
		}
	}
}

func TestIndependentHistoryUpgrade(t *testing.T) {
	reg := fixture[Registration](t, "fulu-registration")
	v1 := common.HexToHash("0xd6190ee1415d645652a87c931cc4aabf22d0c017abff4273314a96a2b0c0c6f0")
	oldProof := fixture[Opening](t, "fulu-recent")
	route := RegistryRoute{HistoryInstance: reg.Instance}
	rules := ApprovedRules(l1source.Authority{Genesis: reg.Network, GloasEpoch: math.MaxUint64, Preset: l1source.Mainnet})
	checkOld := func() {
		t.Helper()
		a, err := route.Anchor(reg, v1, 1, rules)
		if err != nil || a.GloasEpoch != math.MaxUint64 {
			t.Fatal("lost old registration", err)
		}
		if _, err := a.Verify(oldProof); err != nil {
			t.Fatal(err)
		}
	}
	checkOld()
	// Test-only H2 recognizes Gloas starting at epoch 6. Exercise the actual
	// Gloas state branch, including a target block still using Fulu rules.
	next := fixture[Registration](t, "gloas-registration")
	next.HistoryVersion = 2
	v2, err := next.ID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := route.Anchor(next, v2, 2, rules); err == nil {
		t.Fatal("production rules accepted H2")
	}
	rules.Versions[2] = BeaconRules{Preset: l1source.Mainnet, GloasEpoch: 6}
	a, err := route.Anchor(next, v2, 2, rules)
	if err != nil {
		t.Fatal(err)
	}
	p := fixture[Opening](t, "gloas-recent")
	header := fixture[struct{ Hash common.Hash }](t, "160.execution")
	got, err := a.Verify(p)
	if err != nil || got.Hash() != header.Hash {
		t.Fatal("H2 proof", err)
	}
	if _, err := route.Anchor(next, v2, 1, rules); err == nil {
		t.Fatal("trusted H1 overridden by H2 preimage")
	}
	checkOld()
	for _, wrong := range []BeaconRules{rules.Versions[1], {Preset: l1source.Minimal, GloasEpoch: 6}} {
		rules.Versions[2] = wrong
		a, err := route.Anchor(next, v2, 2, rules)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.Verify(p); err == nil {
			t.Fatal("wrong history rules verified the same proof")
		}
	}
}
