package l1source

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/internal/jsonfile"
)

// The test committee signs both sides of the activation boundary. The local
// test checkpoint must never be used as an external trust input.
func TestHoodiCheckpoint(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/hoodi-boundary.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Authority Authority
		Evidence
		Before Candidate
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	v.ExecutionGenesis, err = jsonfile.Read[*types.Header]("../spec/testvectors/hoodi-genesis.json")
	if err != nil {
		t.Fatal(err)
	}
	if v.ExecutionGenesis.Hash() != core.DefaultHoodiGenesisBlock().ToBlock().Hash() {
		t.Fatal("wrong Hoodi genesis")
	}
	a, e := v.Authority, v.Evidence
	got, err := Authenticate(a, e)
	if err != nil || got.Time != 1797361944 || got.ForkVersion != [4]byte{0x80, 0, 9, 0x10} || got.Execution != e.Header.Hash() {
		t.Fatalf("Hoodi activation: %+v %v", got, err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Authority, *Evidence)
	}{
		{"other genesis", func(a *Authority, _ *Evidence) { a.Genesis = common.Hash{1} }},
		{"other chain", func(a *Authority, _ *Evidence) { a.Chain.ChainID.SetUint64(1) }},
		{"other CL", func(a *Authority, _ *Evidence) { a.BeaconGenesis.Validators[0] ^= 1 }},
		{"other preset", func(a *Authority, _ *Evidence) { a.Preset = Minimal }},
		{"timing", func(a *Authority, _ *Evidence) { a.SlotSeconds = 3 }},
		{"wrong fork", func(a *Authority, _ *Evidence) { a.LightClient.ForkVersion[0] ^= 1 }},
		{"activation", func(a *Authority, _ *Evidence) { *a.Chain.AmsterdamTime++ }},
		{"bad checkpoint", func(a *Authority, _ *Evidence) { a.LightClient.Checkpoint[0] ^= 1 }},
		{"early checkpoint", func(a *Authority, e *Evidence) {
			h := &e.Bootstrap.Data.Header.Beacon
			h.Slot--
			a.LightClient.Checkpoint = h.Hash()
		}},
		{"wrong identity header", func(_ *Authority, e *Evidence) { e.ExecutionGenesis.Time++ }},
		{"pre-fork parent", func(_ *Authority, e *Evidence) { e.Candidate = v.Before }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var clone struct {
				Authority Authority
				Evidence
			}
			if err := json.Unmarshal(raw, &clone); err != nil {
				t.Fatal(err)
			}
			clone.ExecutionGenesis = types.CopyHeader(e.ExecutionGenesis)
			tc.mutate(&clone.Authority, &clone.Evidence)
			_, err := Authenticate(clone.Authority, clone.Evidence)
			if err == nil {
				t.Fatal("accepted mismatched Hoodi history")
			}
			if tc.name == "pre-fork parent" && err.Error() != "execution parent precedes Hoodi Amsterdam" {
				t.Fatal(err)
			}
		})
	}
}
