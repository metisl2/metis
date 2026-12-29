package l1source

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/internal/jsonfile"
)

type authorityCase struct {
	Name, Reject string
	Replace      [2]string
	Omit         []jsontext.Pointer
	Set          map[jsontext.Pointer]json.RawMessage
	Fee          int64
}

func authorityInput[T any](t *testing.T, path string) T {
	t.Helper()
	v, err := jsonfile.Read[T]("../spec/" + path + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Each case edits only the trusted network. All signatures, branches and
// execution headers are unchanged within a group.
func TestAuthorityFiles(t *testing.T) {
	cases := authorityInput[map[string][]authorityCase](t, "testvectors/l1-authority/cases")
	dev := authorityInput[json.RawMessage](t, "genesis/authority")
	evidence := authorityInput[Evidence](t, "genesis/evidence")
	hoodi := authorityInput[struct {
		Authority json.RawMessage
		Evidence
	}](t, "testvectors/hoodi-boundary")
	hoodi.ExecutionGenesis = authorityInput[*types.Header](t, "testvectors/hoodi-genesis")
	legacy := authorityInput[struct {
		Authority json.RawMessage
		Evidence  Evidence
	}](t, "testvectors/checkpoint-history/prysm-committee")
	priced := authorityInput[struct {
		Authority, ExecutionConflict json.RawMessage
		ConflictingHeader            *types.Header
		Evidence
	}](t, "testvectors/gloas-inherit")
	priced.Header = priced.ConflictingHeader
	if err := json.Unmarshal(priced.ExecutionConflict, &priced.Light); err != nil {
		t.Fatal(err)
	}

	for _, group := range []struct {
		name  string
		input json.RawMessage
		e     Evidence
	}{
		{"development", dev, evidence},
		{"hoodi", hoodi.Authority, hoodi.Evidence},
		{"mainnetPreset", legacy.Authority, legacy.Evidence},
		{"nonzero", priced.Authority, priced.Evidence},
	} {
		if len(cases[group.name]) == 0 {
			t.Fatal("no authority cases for", group.name)
		}
		for _, tc := range cases[group.name] {
			t.Run(group.name+"/"+tc.Name, func(t *testing.T) {
				var a Authority
				var anchor Anchor
				err := json.Unmarshal(tc.input(t, group.input), &a)
				if err == nil {
					anchor, err = Authenticate(a, group.e)
				}
				if tc.Reject != "" {
					if err == nil || !strings.Contains(err.Error(), tc.Reject) {
						t.Fatalf("want %q, got %v", tc.Reject, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if anchor.Execution != group.e.Header.Hash() || anchor.Finality != group.e.Light.Data.Finalized.Beacon.Hash() || anchor.BlobFee.Cmp(big.NewInt(tc.Fee)) != 0 {
					t.Fatalf("unexpected anchor %+v, want Blob fee %d", anchor, tc.Fee)
				}
			})
		}
	}
}

func (tc authorityCase) input(t *testing.T, original json.RawMessage) []byte {
	t.Helper()
	var object map[string]any
	decoder := json.NewDecoder(bytes.NewReader(original))
	decoder.UseNumber()
	if err := decoder.Decode(&object); err != nil {
		t.Fatal(err)
	}
	// RawMessage keeps the difference between omitted and explicit null
	// and preserves the full integer in overflow cases.
	parent := func(path jsontext.Pointer) map[string]any {
		dst := object
		for field := range path.Parent().Tokens() {
			dst = dst[field].(map[string]any)
		}
		return dst
	}
	for _, path := range tc.Omit {
		dst, key := parent(path), path.LastToken()
		if _, ok := dst[key]; !ok {
			t.Fatal("no field to omit", path)
		}
		delete(dst, key)
	}
	for path, value := range tc.Set {
		parent(path)[path.LastToken()] = value
	}
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	// Preserve the exact number token or duplicate member on the wire.
	if before := []byte(tc.Replace[0]); len(before) != 0 {
		if !bytes.Contains(raw, before) {
			t.Fatalf("missing %s", before)
		}
		raw = bytes.Replace(raw, before, []byte(tc.Replace[1]), 1)
	}
	return raw
}
