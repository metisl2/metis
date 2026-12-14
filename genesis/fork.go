package genesis

import (
	"encoding/json"

	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/execution"
)

// The compiler layout is checked independently of the on-chain release cursor.
// All three runtimes preserve the owner, instance and original queue slots.
type HubSchedule [2]uint64

func (h *HubSchedule) UnmarshalJSON(data []byte) error {
	var heights []uint64
	if err := json.Unmarshal(data, &heights); err != nil {
		return err
	}
	if len(heights) != len(h) {
		return fmt.Errorf("expected two Hub activation heights, got %d", len(heights))
	}
	copy(h[:], heights)
	return nil
}

type hubSlot struct {
	Label, Slot, Type string
	Offset            int
}

var hubSlots = []hubSlot{
	{"_owner", "0", "t_address", 0}, {"_pendingOwner", "1", "t_address", 0}, {"instance", "2", "t_bytes32", 0},
	{"exported", "3", "t_uint64", 0}, {"allocated", "3", "t_uint64", 8}, {"queue", "4", "t_mapping(t_uint64,t_bytes_storage)", 0},
	{"appliedRelease", "5", "t_uint256", 0}, {"layoutID", "6", "t_bytes32", 0},
	{"creationAuthorized", "7", "t_mapping(t_address,t_bool)", 0},
	{"keyRevealDAFee", "8", "t_uint256", 0},
}
var releaseNames = [3]string{"HubInitial", "HubIntermediate", "L2RequestHub"}

func loadForks(artifacts string, heights [2]uint64) (execution.HubForks, error) {
	f := execution.HubForks{Heights: heights}
	for stage, name := range releaseNames {
		if heights == [2]uint64{} && stage < execution.FinalHubRelease {
			continue
		}
		data, err := os.ReadFile(filepath.Join(artifacts, name+".sol", name+".json")) // #nosec G304 -- fixed release table.
		if err != nil {
			return f, err
		}
		var artifact struct {
			DeployedBytecode struct{ Object hexutil.Bytes }
			StorageLayout    struct {
				Storage []hubSlot
				Types   map[string]struct {
					Key, Value string
					Members    []hubSlot
				}
			}
		}
		if err = json.Unmarshal(data, &artifact); err != nil {
			return f, err
		}
		hash := crypto.Keccak256Hash(artifact.DeployedBytecode.Object)
		layout := artifact.StorageLayout
		if len(layout.Storage) != len(hubSlots)+2 || !slices.Equal(layout.Storage[:len(hubSlots)], hubSlots) || hash != development.HubCodeHashes[stage] {
			return f, fmt.Errorf("unapproved %s code or layout", name)
		}
		for j, expected := range []struct {
			label, slot string
			fields      []hubSlot
		}{
			{"sequencers", "9", []hubSlot{{"owner", "0", "t_address", 0}, {"exiting", "0", "t_bool", 20}, {"lastRequest", "0", "t_uint64", 21}}},
			{"pendingOwners", "10", []hubSlot{{"nominee", "0", "t_address", 0}, {"nomination", "0", "t_uint64", 20}}},
		} {
			slot := layout.Storage[len(hubSlots)+j]
			mapping := layout.Types[slot.Type]
			if slot.Label != expected.label || slot.Slot != expected.slot || slot.Offset != 0 || mapping.Key != "t_uint64" || !slices.Equal(layout.Types[mapping.Value].Members, expected.fields) {
				return f, fmt.Errorf("unapproved %s code or layout", name)
			}
		}
		f.Releases[stage] = execution.HubRelease{Code: artifact.DeployedBytecode.Object, Hash: hash}
	}
	return f, f.Validate()
}

func (i *Image) ProfilesAt(h uint64) (common.Hash, common.Hash) {
	return profileIDs(i.manifest.ExecutionProfileID, i.manifest.HubUpgrades, h)
}
func profileIDs(executionProfile common.Hash, upgrades [2]uint64, h uint64) (common.Hash, common.Hash) {
	f := execution.HubForks{Heights: upgrades}
	stage := f.Stage(h)
	if stage == execution.FinalHubRelease {
		return development.ProtocolProfileID, executionProfile
	}
	code := development.HubCodeHashes[stage]
	return crypto.Keccak256Hash(development.ProtocolProfileID[:], code[:]), crypto.Keccak256Hash(executionProfile[:], code[:])
}

// SourceProfileRange is the first publishable height of one approved native profile.
type SourceProfileRange struct {
	Start   uint64      `json:"start,string"`
	Profile common.Hash `json:"profile"`
}

func (i *Image) SourceProfiles() []SourceProfileRange {
	first, _ := i.ProfilesAt(1)
	ranges := []SourceProfileRange{{1, first}}
	for _, h := range i.manifest.HubUpgrades {
		if h > 1 {
			profile, _ := i.ProfilesAt(h)
			ranges = append(ranges, SourceProfileRange{h, profile})
		}
	}
	return ranges
}
