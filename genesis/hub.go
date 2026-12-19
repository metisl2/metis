package genesis

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/execution"
)

type hubSlot struct {
	Label, Slot, Type string
	Offset            int
}

type hubLayout struct {
	Storage []hubSlot
	Types   map[string]struct {
		Key, Value string
		Members    []hubSlot
	}
}

var hubSlots = []hubSlot{
	{"_owner", strconv.Itoa(execution.HubOwnerSlot), "t_address", 0},
	{"_pendingOwner", strconv.Itoa(execution.HubPendingOwnerSlot), "t_address", 0},
	{"instance", strconv.Itoa(execution.HubInstanceSlot), "t_bytes32", 0},
	{"exported", strconv.Itoa(execution.HubCursorSlot), "t_uint64", 0},
	{"allocated", strconv.Itoa(execution.HubCursorSlot), "t_uint64", 8},
	{"queue", strconv.Itoa(execution.HubQueueSlot), "t_mapping(t_uint64,t_bytes_storage)", 0},
	{"creationAuthorized", strconv.Itoa(execution.HubCreationAuthorizedSlot), "t_mapping(t_address,t_bool)", 0},
	{"keyRevealDAFee", strconv.Itoa(execution.HubKeyRevealDAFeeSlot), "t_uint256", 0},
}

func verifyHubArtifact(artifacts string) error {
	const name = "L2RequestHub"
	data, err := os.ReadFile(filepath.Join(artifacts, name+".sol", name+".json")) // #nosec G304 -- fixed contract name.
	if err != nil {
		return err
	}
	var artifact struct {
		DeployedBytecode struct{ Object hexutil.Bytes }
		StorageLayout    hubLayout
	}
	if err = json.Unmarshal(data, &artifact); err != nil {
		return err
	}
	hash := crypto.Keccak256Hash(artifact.DeployedBytecode.Object)
	layout := artifact.StorageLayout
	if len(layout.Storage) != len(hubSlots)+2 || hash != v1.HubCodeHash {
		return fmt.Errorf("unapproved %s code or layout", name)
	}
	return layout.checkV1Prefix()
}

func (layout hubLayout) checkV1Prefix() error {
	if len(layout.Storage) < len(hubSlots)+2 || !slices.Equal(layout.Storage[:len(hubSlots)], hubSlots) {
		return errors.New("incompatible Hub storage prefix")
	}
	for j, expected := range []struct {
		label, slot string
		fields      []hubSlot
	}{
		{"sequencers", strconv.Itoa(execution.HubSequencerSlot), []hubSlot{{"owner", "0", "t_address", 0}, {"exiting", "0", "t_bool", 20}, {"lastRequest", "0", "t_uint64", 21}}},
		{"pendingOwners", strconv.Itoa(execution.HubNominationSlot), []hubSlot{{"nominee", "0", "t_address", 0}, {"nomination", "0", "t_uint64", 20}}},
	} {
		slot := layout.Storage[len(hubSlots)+j]
		mapping := layout.Types[slot.Type]
		if slot.Label != expected.label || slot.Slot != expected.slot || slot.Offset != 0 || mapping.Key != "t_uint64" || !slices.Equal(layout.Types[mapping.Value].Members, expected.fields) {
			return fmt.Errorf("incompatible Hub mapping %s", expected.label)
		}
	}
	return nil
}
