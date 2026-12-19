package genesis

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"
	"testing/fstest"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/metisl2/metis/protocol"
)

func TestNetworkSchedule(t *testing.T) {
	img := approvedFixture(t)
	instance, id := img.manifest.Instance, img.Commitments.GenesisBlockID
	activation := img.Execution.Timestamp + 10
	entries := []protocol.ProtocolUpgrade{{Timestamp: activation, Version: 2}}
	raw, err := json.Marshal(NetworkRegistration{instance, id, entries})
	if err != nil {
		t.Fatal(err)
	}
	fs := fstest.MapFS{"networks/approved/upgrades.json": {Data: raw}}
	for _, tc := range []struct {
		network, genesis     common.Hash
		accepted, registered bool
	}{
		{instance, id, true, true}, {instance, common.Hash{1}, false, false}, {common.Hash{2}, id, true, false},
	} {
		s, registered, err := networkSchedule(fs, tc.network, tc.genesis, 1, img.Execution.Timestamp)
		if (err == nil) != tc.accepted || registered != tc.registered || (len(s.Upgrades()) > 0) != tc.registered {
			t.Fatalf("network %v: %v", tc, err)
		}
	}
	duplicate := fstest.MapFS{
		"networks/approved/upgrades.json": {Data: raw},
		"networks/repeated/upgrades.json": {Data: raw},
	}
	if _, _, err := networkSchedule(duplicate, instance, id, 1, img.Execution.Timestamp); err == nil {
		t.Fatal("accepted duplicate network registration")
	}
	prior := NetworkRegistration{instance, id, []protocol.ProtocolUpgrade{}}
	if img.CheckRelease(prior, activation-2) == nil {
		t.Fatal("unregistered target passed the release gate")
	}
	img.Schedule, img.registered, err = networkSchedule(fs, instance, id, 1, img.Execution.Timestamp)
	if err != nil || img.CheckRelease(prior, activation-2) != nil || img.CheckRelease(prior, activation-1) == nil || img.CheckRelease(prior, activation) == nil {
		t.Fatal("wrong schedule extension decision", err)
	}
	prior.Upgrades = entries
	if err := img.CheckRelease(prior, activation+1); err != nil {
		t.Fatal(err)
	}
	prior.GenesisBlockID[0]++
	if img.CheckRelease(prior, activation+1) == nil {
		t.Fatal("wrong prior genesis")
	}
	initial := img.RuntimeChainConfig()
	rules := protocol.V1Rules()
	rules.ExecutionFork = forks.Bogota
	img.Schedule, err = protocol.NewSchedule(1, img.Execution.Timestamp, entries, protocol.RuleTransition{From: 1, To: 2, Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	run := img.RuntimeChainConfig()
	if run.LatestFork(activation-1) != forks.Amsterdam || run.LatestFork(activation) != forks.Bogota || !reflect.DeepEqual(img.Execution.Config, initial) {
		t.Fatal("runtime upgrade changed genesis")
	}
	run.ChainID.SetUint64(1)
	run.BlobScheduleConfig.Prague.Target++
	*run.AmsterdamTime++
	if !reflect.DeepEqual(initial, img.Execution.Config) || img.RuntimeChainConfig().BlobScheduleConfig.Prague.Target != initial.BlobScheduleConfig.Prague.Target {
		t.Fatal("mutable configuration alias")
	}
}

func TestSharedRegistrations(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/network-registrations.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name  string
		Files []string
		Valid bool
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			fs := fstest.MapFS{}
			for i, file := range tc.Files {
				fs[fmt.Sprintf("networks/%d/upgrades.json", i)] = &fstest.MapFile{Data: []byte(file)}
			}
			// The selected development instance is absent. Malformed entries
			// elsewhere must still invalidate the embedded release.
			_, _, err := networkSchedule(fs, common.Hash{2}, common.Hash{3}, 1, 990)
			if (err == nil) != tc.Valid {
				t.Fatal("registration decision", err)
			}
		})
	}
}
