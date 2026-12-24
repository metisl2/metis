package checkpoint

import (
	"os"
	"path/filepath"
	"testing"

	beaconparams "github.com/ethereum/go-ethereum/beacon/params"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
)

func TestHoodiRegistrationBoundary(t *testing.T) {
	r := Registration{Network: params.HoodiGenesisHash, HistoryVersion: HistoryV1, Epoch: l1source.HoodiGloasEpoch + 1, Slot: l1source.HoodiGloasSlot + 32}
	rules := ApprovedRules(l1source.Authority{Genesis: r.Network, Preset: l1source.Mainnet})
	id, err := r.ID()
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := r.Anchor(id, HistoryV1, rules)
	if err != nil || anchor.firstExecutionSlot != l1source.HoodiGloasSlot {
		t.Fatalf("Hoodi registration: %v", err)
	}
	for _, slot := range []uint64{l1source.HoodiGloasSlot - 1, l1source.HoodiGloasSlot} {
		r.Slot = slot
		id, err = r.ID()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = r.Anchor(id, HistoryV1, rules); err == nil {
			t.Fatal("accepted pre-Amsterdam execution parent")
		}
	}
}

func TestHoodiHistoryParent(t *testing.T) {
	type sample struct {
		l1source.Candidate
		Opening Opening
	}
	v, err := jsonfile.Read[struct {
		sample
		Before    sample
		Authority l1source.Authority
	}]("../../spec/testvectors/hoodi-boundary.json")
	if err != nil {
		t.Fatal(err)
	}
	verify := func(s sample) error {
		b := s.Light.Data.Finalized.Beacon
		r := Registration{Network: v.Authority.Genesis, Instance: common.Hash{1}, Epoch: l1source.HoodiGloasEpoch + 1,
			Slot: b.Slot, BlockRoot: b.Hash(), StateRoot: b.StateRoot, HistoryVersion: HistoryV1}
		id, err := r.ID()
		if err != nil {
			t.Fatal(err)
		}
		anchor, err := r.Anchor(id, HistoryV1, ApprovedRules(v.Authority))
		if err != nil {
			t.Fatal(err)
		}
		h, err := anchor.Verify(s.Opening)
		if err == nil && h.Hash() != s.Header.Hash() {
			t.Fatal("recovered different execution header")
		}
		return err
	}
	if err := verify(v.sample); err != nil {
		t.Fatal(err)
	}
	if err := verify(v.Before); err == nil || err.Error() != "invalid Amsterdam execution parent" {
		t.Fatalf("opening with pre-Amsterdam parent: %v", err)
	}
}

// Field verification is opt-in. Both Registry proofs must open under the
// authenticated finalized state, independent of either RPC's reported value.
func TestHoodiRegistry(t *testing.T) {
	dir := os.Getenv("METIS_HOODI_EVIDENCE")
	if dir == "" {
		t.Skip("requires explicitly collected Hoodi evidence")
	}
	path := func(name string) string { return filepath.Join(dir, name+".json") }
	a, err := jsonfile.Read[l1source.Authority](path("authority"))
	if err != nil || a.Genesis != params.HoodiGenesisHash {
		t.Fatalf("Hoodi authority: %v", err)
	}
	e, err := jsonfile.Read[l1source.Evidence](path("evidence"))
	if err != nil {
		t.Fatal(err)
	}
	tip, err := l1source.Authenticate(a, e)
	if err != nil {
		t.Fatal(err)
	}
	request, err := jsonfile.Read[struct {
		RegistryRoute
		Checkpoint, Recent, Historical common.Hash
		TargetSlot                     uint64
	}](path("request"))
	if err != nil {
		t.Fatal(err)
	}
	if a.LightClient.Checkpoint != request.Checkpoint {
		t.Fatal("wrong Hoodi trust checkpoint")
	}
	if e.Light.Data.SignatureSlot/beaconparams.SyncPeriodLength <= e.Bootstrap.Data.Header.Beacon.Slot/beaconparams.SyncPeriodLength {
		t.Fatal("expected a signed committee transition")
	}
	reference, err := jsonfile.Read[struct {
		BeaconRoot, ExecutionHash   common.Hash
		BeaconSlot, ExecutionNumber uint64
	}](path("reference"))
	if err != nil {
		t.Fatal(err)
	}
	if reference.BeaconRoot != tip.Finality || reference.BeaconSlot != tip.BeaconSlot ||
		reference.ExecutionHash != tip.Execution || reference.ExecutionNumber != tip.Number {
		t.Fatal("reference differs from authenticated Hoodi tip")
	}
	regs, err := jsonfile.Read[map[string]struct {
		ID, Transaction common.Hash
		Registration    Registration
	}](path("registrations"))
	if err != nil {
		t.Fatal(err)
	}
	if request.Recent == request.Historical || regs["recent"].Transaction != request.Recent ||
		regs["historical"].Transaction != request.Historical || regs["recent"].ID == regs["historical"].ID {
		t.Fatal("expected two distinct requested registrations")
	}
	var target common.Hash
	for _, name := range []string{"recent", "historical"} {
		reg := regs[name]
		for _, pair := range []string{"0", "1"} {
			proof, err := jsonfile.Read[AccountOpening](path(name + "-proof-" + pair))
			if err != nil {
				t.Fatal(err)
			}
			version, err := request.CheckpointVersion(tip.State, reg.ID, RegistryOpening{Proxy: proof})
			if err != nil || version != HistoryV1 {
				t.Fatalf("%s registry version %d: %v", name, version, err)
			}
		}
		anchor, err := request.Anchor(reg.Registration, reg.ID, HistoryV1, ApprovedRules(a))
		if err != nil {
			t.Fatal(err)
		}
		opening, err := jsonfile.Read[Opening](path(name + "-opening"))
		if err != nil {
			t.Fatal(err)
		}
		header, err := anchor.Verify(opening)
		if err != nil {
			t.Fatal(err)
		}
		historical := anchor.Slot-opening.Block.Slot > a.Preset.HistoricalSlots()
		if anchor.Slot > tip.BeaconSlot || opening.Block.Slot != request.TargetSlot || historical != (name == "historical") {
			t.Fatalf("wrong Hoodi %s window", name)
		}
		if target != (common.Hash{}) && target != header.Hash() {
			t.Fatal("historical targets differ")
		}
		target = header.Hash()
	}
}
