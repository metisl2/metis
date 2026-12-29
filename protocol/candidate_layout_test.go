package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"testing"
)

// Use the original schema codec as a differential oracle. Enforce the
// independent delivery size limit before invoking either parser.
func compareLayout(t testing.TB, raw []byte) bool {
	t.Helper()
	if len(raw) > MaxCandidateBytes {
		t.Fatal("test exceeded delivery limit")
	}
	var want CandidateInput
	ok := UnmarshalSSZ(&want, raw) == nil
	if ok {
		enc, err := MarshalSSZ(&want)
		ok = err == nil && bytes.Equal(enc, raw)
	}
	layout, err := scanCandidate(raw)
	if (err == nil) != ok || err != nil && !errors.Is(err, errCandidateEncoding) {
		t.Fatalf("%d bytes %x: canonical %t, scan %v", len(raw), raw[:min(len(raw), 64)], ok, err)
	}
	if !ok {
		return false
	}
	if layout.count != len(want.Transactions) || layout.end != len(raw)-len(want.KeyReveals)*74 || !slices.Equal(layout.reveals, want.KeyReveals) {
		t.Fatalf("different shape or commitments: %+v", layout)
	}
	for i, tx := range want.Transactions {
		got := layout.transaction(raw, i)
		if len(got) != cap(got) || !bytes.Equal(got, tx) {
			t.Fatalf("transaction %d", i)
		}
	}
	return true
}

// Construct V1 independently of the codec, including out-of-schema counts.
func layoutFixture(count, size, reveals int) []byte {
	k := 8 + 4*count + size
	raw := make([]byte, k+74*reveals)
	binary.LittleEndian.PutUint32(raw, 8)
	binary.LittleEndian.PutUint32(raw[4:], uint32(k))
	for i := range count {
		binary.LittleEndian.PutUint32(raw[8+4*i:], uint32(4*count))
	}
	for i := k; i < len(raw); i++ {
		raw[i] = byte(i)
	}
	return raw
}

func TestCandidateLayoutDifferential(t *testing.T) {
	check := func(raw []byte, want bool) {
		t.Helper()
		if compareLayout(t, raw) != want {
			t.Fatalf("expected acceptance %t for %d bytes %x", want, len(raw), raw[:min(32, len(raw))])
		}
	}
	data, err := os.ReadFile("../spec/testvectors/invalid-candidate-inputs.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors map[string]string
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors {
		raw, err := hex.DecodeString(v)
		if err != nil {
			t.Fatal(err)
		}
		check(raw, false)
	}
	empty := []byte{8, 0, 0, 0, 8, 0, 0, 0}
	for i := range len(empty) {
		check(empty[:i], false)
	}
	check(empty, true)
	check([]byte{8, 0, 0, 0, 21, 0, 0, 0, 12, 0, 0, 0, 13, 0, 0, 0, 13, 0, 0, 0, 0xff}, true)
	for n := range 4 {
		if n != 0 {
			check(layoutFixture(0, n, 0), false)
		}
		check(layoutFixture(n, 0, 0), true)
	}
	for _, n := range []int{65535, 65536, 65537} {
		check(layoutFixture(n, 0, 0), n <= 65536)
	}
	for _, n := range []int{1048575, 1048576, 1048577} {
		check(layoutFixture(1, n, 0), n <= 1048576)
	}
	for _, n := range []int{1, 16, 17} {
		check(layoutFixture(3, 5, n), n <= 16)
	}
	for n := 1; n < 74; n++ {
		check(append(layoutFixture(0, 0, 1), make([]byte, n)...), false)
	}
	for _, n := range []int{MaxCandidateBytes - 1, MaxCandidateBytes} {
		check(sizedCandidate(t, 8, n, 16), true)
	}
	for _, bad := range []struct {
		pos   int
		value uint32
	}{{0, 9}, {0, math.MaxUint32}, {4, 7}, {4, 25}, {4, math.MaxUint32}, {8, 0}, {8, 11}, {8, 20}, {8, math.MaxUint32}, {12, 11}, {12, 17}, {16, math.MaxUint32}} {
		raw := layoutFixture(3, 4, 0)
		binary.LittleEndian.PutUint32(raw[bad.pos:], bad.value)
		check(raw, false)
	}
	raw := layoutFixture(3, 4, 0)
	binary.LittleEndian.PutUint32(raw[12:], 14)
	check(raw, false)
	// An invalid first envelope and a count above the historical policy
	// cannot hide a broken last offset.
	raw = layoutFixture(4097, 1, 0)
	raw[len(raw)-1] = 0xff
	for i := 1; i < 4097; i++ {
		binary.LittleEndian.PutUint32(raw[8+4*i:], 4097*4+1)
	}
	check(raw, true)
	binary.LittleEndian.PutUint32(raw[8+4096*4:], 4097*4)
	check(raw, false)
}

func FuzzCandidateLayout(f *testing.F) {
	for _, seed := range [][]byte{nil, layoutFixture(0, 0, 0), layoutFixture(2, 1, 1), layoutFixture(8, 4, 16), layoutFixture(0, 0, 17), layoutFixture(1, 3, 0)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) <= MaxCandidateBytes {
			compareLayout(t, raw)
		}
	})
}

func BenchmarkCandidateScan(b *testing.B) {
	for _, tc := range []struct{ size, count int }{{256, 8}, {1 << 20, 8}, {MaxCandidateBytes, 8}, {MaxCandidateBytes, 4096}, {MaxCandidateBytes, 65536}} {
		for _, name := range []string{"normal", "malformed-offset", "no-reveals", "empty-first"} {
			// With eight items a full-size input cannot fit in seven envelopes.
			if name == "empty-first" && tc.count == 8 {
				continue
			}
			commitments := 1
			if name == "no-reveals" {
				commitments = 0
			}
			raw := sizedCandidate(b, tc.count, tc.size, commitments)
			switch name {
			case "malformed-offset":
				raw[0] = 7
			case "empty-first":
				copy(raw[12:16], raw[8:12])
			}
			b.Run(fmt.Sprintf("%s/%d/%d", name, tc.count, tc.size), func(b *testing.B) {
				for b.Loop() {
					shape, err := scanCandidate(raw)
					if name == "malformed-offset" {
						if !errors.Is(err, errCandidateEncoding) {
							b.Fatal(err)
						}
					} else if err != nil || shape.count != tc.count || len(shape.reveals) != commitments {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
