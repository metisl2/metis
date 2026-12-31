package l1source

import (
	"encoding/json"
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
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
		{"no preset", func(a *Authority, _ *Evidence) { a.Preset = "" }},
		{"other Shanghai", func(a *Authority, _ *Evidence) { *a.Chain.ShanghaiTime = 1 }},
		{"other blob target", func(a *Authority, _ *Evidence) { a.Chain.BlobScheduleConfig.BPO2.Target = 13 }},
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

// The Rust prover reads the file with the same result (`authority_file`):
// the same files are refused, and for the same field.
func TestAuthorityFile(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("../spec/genesis/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]json.RawMessage
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	var want Authority
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if want.Preset != Minimal {
		t.Fatal("the development authority names another preset")
	}

	// A copy of the file with one field replaced, or removed for a nil
	// value, and a field of one of its objects set.
	read := func(key string, value any, inner ...any) (Authority, error) {
		t.Helper()

		edited := maps.Clone(file)
		switch {
		case len(inner) == 2:
			var object map[string]any
			if err := json.Unmarshal(file[key], &object); err != nil {
				t.Fatal(err)
			}
			object[inner[0].(string)] = inner[1]
			value = object
			fallthrough
		case value != nil:
			field, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			edited[key] = field
		default:
			delete(edited, key)
		}

		data, err := json.Marshal(edited)
		if err != nil {
			t.Fatal(err)
		}
		var a Authority
		return a, json.Unmarshal(data, &a)
	}

	// One prefix, then the digits of the field and nothing else.
	version := hexutil.Encode(want.LightClient.ForkVersion)
	for _, text := range []string{
		"0x" + version,
		version[2:],
		version + "00",
		version[:len(version)-2],
		version[:len(version)-2] + "0x",
	} {
		if _, err := read("lightClient", nil, "ForkVersion", text); err == nil {
			t.Fatalf("fork version %q accepted", text)
		}
	}

	// Digits are read in either case.
	upper := "0x" + strings.ToUpper(want.Genesis.Hex()[2:])
	if got, err := read("genesis", upper); err != nil || got.Genesis != want.Genesis || upper == want.Genesis.Hex() {
		t.Fatal("uppercase digits refused", err)
	}

	// The Beacon Genesis has no field the reader drops.
	if _, err := read("beaconGenesis", nil, "genesis_fork_version", "0x10000910"); err == nil {
		t.Fatal("unknown Beacon Genesis field accepted")
	}

	// A file without a preset is mainnet. A preset that is there is named.
	if got, err := read("preset", nil); err != nil || got.Preset != "" || got.Preset.SlotsPerEpoch() != Mainnet.SlotsPerEpoch() {
		t.Fatal("file without a preset is not mainnet", err)
	}
	for _, bad := range []json.RawMessage{json.RawMessage("null"), json.RawMessage(`""`), json.RawMessage(`"Mainnet"`)} {
		if _, err := read("preset", bad); err == nil {
			t.Fatalf("preset %s accepted", bad)
		}
	}
	for _, preset := range []Preset{Mainnet, Minimal} {
		if got, err := read("preset", preset); err != nil || got.Preset != preset {
			t.Fatalf("preset %s refused: %v", preset, err)
		}
	}

	// A blob schedule the node refuses: the edits and the field each must
	// name are shared with the Rust reader.
	invalidRaw, err := os.ReadFile("../spec/testvectors/invalid-authority.json")
	if err != nil {
		t.Fatal(err)
	}
	var invalid struct {
		Edits []struct {
			Name    string          `json:"name"`
			Op      string          `json:"op"`
			Pointer string          `json:"pointer"`
			Value   json.RawMessage `json:"value"`
			Field   string          `json:"field"`
			Reason  string          `json:"reason"`
		} `json:"edits"`
	}
	if err = json.Unmarshal(invalidRaw, &invalid); err != nil {
		t.Fatal(err)
	}
	for _, edit := range invalid.Edits {
		var document map[string]any
		if err := json.Unmarshal(raw, &document); err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(strings.TrimPrefix(edit.Pointer, "/"), "/")
		node := any(document)
		for _, part := range parts[:len(parts)-1] {
			node = node.(map[string]any)[part]
		}
		object := node.(map[string]any)
		key := parts[len(parts)-1]
		if _, exists := object[key]; exists == (edit.Op == "add") {
			t.Fatalf("%s: %s does not match whether the key exists", edit.Name, edit.Op)
		}
		var value any
		if err := json.Unmarshal(edit.Value, &value); err != nil {
			t.Fatal(err)
		}
		object[key] = value
		data, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		var a Authority
		err = json.Unmarshal(data, &a)
		if err == nil {
			err = a.validate()
		}
		if err == nil {
			t.Fatalf("%s accepted", edit.Name)
		}
		// The zero fraction fails in the node's fork-order validation, which
		// names the value rather than the JSON field.
		if edit.Reason != "zero" && !strings.Contains(err.Error(), edit.Field) {
			t.Fatalf("%s: error does not name %s: %v", edit.Name, edit.Field, err)
		}
		switch edit.Reason {
		case "unknown":
			if !strings.Contains(err.Error(), "unknown") {
				t.Fatalf("%s: %v", edit.Name, err)
			}
		case "negative":
			if !strings.Contains(err.Error(), "< 0") && !strings.Contains(err.Error(), "-1") {
				t.Fatalf("%s: %v", edit.Name, err)
			}
		case "zero":
			if !strings.Contains(err.Error(), "non-zero") {
				t.Fatalf("%s: %v", edit.Name, err)
			}
		default:
			t.Fatalf("%s: unknown reason %q", edit.Name, edit.Reason)
		}
	}
}
