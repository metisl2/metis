package checkpoint

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

// Captured Gloas header, independently encoded by the deployment tools and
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
	rules := ApprovedRules(l1source.Authority{Genesis: v.Network, Preset: l1source.Mainnet})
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
	reg := fixture[Registration](t, "window/recent-registration")
	v1 := common.HexToHash("0xc5ba85a16f1e814b89ab25326667583057fd4d102bfbde5d42a3e5f1720f4a43")
	oldProof := fixture[Opening](t, "window/recent-opening")
	route := RegistryRoute{HistoryInstance: reg.Instance}
	rules := ApprovedRules(l1source.Authority{Genesis: reg.Network, Preset: l1source.Mainnet})
	checkOld := func() {
		t.Helper()
		a, err := route.Anchor(reg, v1, 1, rules)
		if err != nil || a.Preset != l1source.Mainnet {
			t.Fatal("lost old registration", err)
		}
		if _, err := a.Verify(oldProof); err != nil {
			t.Fatal(err)
		}
	}
	checkOld()
	// H2 can register the same header independently of H1.
	next := reg
	next.HistoryVersion = 2
	v2, err := next.ID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := route.Anchor(next, v2, 2, rules); err == nil {
		t.Fatal("production rules accepted H2")
	}
	rules.Versions[2] = l1source.Mainnet
	a, err := route.Anchor(next, v2, 2, rules)
	if err != nil {
		t.Fatal(err)
	}
	p := oldProof
	header := fixture[struct{ Hash common.Hash }](t, "window/target.execution")
	got, err := a.Verify(p)
	if err != nil || got.Hash() != header.Hash {
		t.Fatal("H2 proof", err)
	}
	if _, err := route.Anchor(next, v2, 1, rules); err == nil {
		t.Fatal("trusted H1 overridden by H2 preimage")
	}
	checkOld()
	rules.Versions[2] = l1source.Minimal
	a, err = route.Anchor(next, v2, 2, rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Verify(p); err == nil {
		t.Fatal("wrong history rules verified the same proof")
	}
}
