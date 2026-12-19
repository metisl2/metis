package genesis

import (
	"slices"
	"strings"
	"testing"

	"github.com/metisl2/metis/internal/jsonfile"
)

func TestHubForkLayout(t *testing.T) {
	suffix := []hubSlot{{"firstNewSequence", "9", "t_uint256", 0}, {"inheritedQueue", "10", "t_bytes32", 0}}
	for i, name := range []string{"HubForkV2", "HubForkV3"} {
		artifact, err := jsonfile.Read[struct{ StorageLayout hubLayout }]("../contracts/out/HubFork.sol/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		layout := artifact.StorageLayout
		if err = layout.checkV1Prefix(); err != nil {
			t.Fatal(name, err)
		}
		if !slices.Equal(layout.Storage[len(hubSlots)+2:], suffix[:i+1]) {
			t.Fatal(name, "changed migration slots")
		}
		layout.Storage[len(hubSlots)].Offset++
		if layout.checkV1Prefix() == nil {
			t.Fatal(name, "accepted displaced sequencer mapping")
		}
	}
}

func TestEscrowForkLayout(t *testing.T) {
	for _, path := range []string{"L2DepositEscrow.sol/L2DepositEscrow.json", "HubFork.sol/EscrowFork.json"} {
		artifact, err := jsonfile.Read[struct{ StorageLayout hubLayout }]("../contracts/out/" + path)
		if err != nil {
			t.Fatal(err)
		}
		layout := artifact.StorageLayout
		if len(layout.Storage) != 3 || layout.Storage[2] != (hubSlot{"escrowLiability", "2", "t_uint256", 0}) {
			t.Fatal(path, "changed Escrow storage")
		}
		for i, want := range []struct {
			name, slot string
			members    []hubSlot
		}{
			{"deposits", "0", []hubSlot{{"payer", "0", "t_address", 0}, {"refund", "1", "t_address", 0}, {"amount", "1", "t_uint64", 20}, {"status", "1", "t_enum(Status)", 28}}},
			{"keyRevealFees", "1", []hubSlot{{"payer", "0", "t_address", 0}, {"refund", "1", "t_address", 0}, {"tipWei", "2", "t_uint256", 0}, {"refundableWei", "3", "t_uint256", 0}, {"status", "4", "t_enum(FeeStatus)", 0}}},
		} {
			slot := layout.Storage[i]
			mapping := layout.Types[slot.Type]
			fields := layout.Types[mapping.Value].Members
			// Solc includes compilation-local AST IDs after the enum type name.
			if len(fields) > 0 {
				status := &fields[len(fields)-1]
				status.Type = strings.TrimRight(status.Type, "0123456789")
			}
			if slot.Label != want.name || slot.Slot != want.slot || slot.Offset != 0 || mapping.Key != "t_uint64" || !slices.Equal(fields, want.members) {
				t.Fatal(path, "changed mapping", want.name)
			}
		}
	}
}
