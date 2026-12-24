package l1source

import (
	"encoding/json"
	"math/bits"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/beacon/params"

	"github.com/metisl2/metis/internal/jsonfile"
)

// Require both pairs to authenticate every transition through a pause or
// partition. Prysm may discard the latest update when it rewinds to the
// finalized state, so also wait until the signature slot is finalized.
func TestLiveCommittee(t *testing.T) {
	work := os.Getenv("METIS_COMMITTEE_L1")
	if work == "" {
		t.Skip("requires two live local Beacon nodes")
	}
	a, err := jsonfile.Read[Authority](filepath.Join(work, "source", "authority.json"))
	if err != nil {
		t.Fatal(err)
	}
	var after uint64
	previous := os.Getenv("METIS_COMMITTEE_AFTER")
	if previous != "" {
		after, err = strconv.ParseUint(previous, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
	}
	left, right, err := ReadReferences(filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]Reference{{left, right}, {right, left}} {
		h, tip, err := pair[0].FinalizedEvidence(t.Context(), a)
		if err != nil {
			t.Fatal(err)
		}
		if previous != "" && tip.Number <= after {
			t.Fatalf("%s waiting for a finalized execution after %d, have %d", pair[0].BeaconURL, after, tip.Number)
		}
		if err := pair[1].Confirm(t.Context(), tip); err != nil {
			t.Fatal(err)
		}
		e := h.Evidence
		period := a.Preset.period(e.Bootstrap.Data.Header.Beacon.Slot)
		cfg := &params.ChainConfig{GenesisTime: a.BeaconGenesis.Time, GenesisValidatorsRoot: a.BeaconGenesis.Validators}
		cfg.AddFork("GLOAS", 0, a.LightClient.ForkVersion)
		var current []json.RawMessage
		if err := pair[0].beacon(t.Context(), "/eth/v1/beacon/light_client/updates?start_period="+strconv.FormatUint(a.Preset.period(e.Light.Data.SignatureSlot), 10)+"&count=1", &current); err != nil || len(current) != 1 {
			t.Fatalf("missing current committee update: %v", err)
		}
		keys := e.Bootstrap.Data.Committee
		for _, raw := range append(e.Updates, current[0]) {
			var u struct {
				Data struct {
					SignatureSlot uint64        `json:"signature_slot,string"`
					Aggregate     syncAggregate `json:"sync_aggregate"`
				}
			}
			if err := json.Unmarshal(raw, &u); err != nil {
				t.Fatal(err)
			}
			votes := 0
			for _, b := range u.Data.Aggregate.Signers {
				votes += bits.OnesCount8(b)
			}
			t.Logf("%s finalized slot %d root %s EL %d, committee %d signature slot %d participation %d/%d", pair[0].BeaconURL, tip.BeaconSlot, tip.Finality, tip.Number, period, u.Data.SignatureSlot, votes, a.Preset.committeeSize())
			if u.Data.SignatureSlot > tip.BeaconSlot {
				t.Fatal("waiting for the committee signature to finalize")
			}
			keys, err = a.nextCommittee(cfg, keys, raw, period, tip.BeaconSlot)
			if err != nil {
				t.Fatalf("%s period %d: %v", pair[0].BeaconURL, period, err)
			}
			period++
		}
	}
}
