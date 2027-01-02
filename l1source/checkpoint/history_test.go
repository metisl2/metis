package checkpoint

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/capella"
	"github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/pk910/dynamic-ssz/sszutils"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
)

const fixtures = "../../spec/testvectors/checkpoint-history"

var windowPresets = []struct {
	dir    string
	preset l1source.Preset
	other  l1source.Preset
}{{"window/", l1source.Mainnet, l1source.Minimal}, {"minimal/window/", l1source.Minimal, l1source.Mainnet}}

func ssz(t *testing.T, name string) []byte {
	t.Helper()
	raw, e := os.ReadFile(filepath.Join(fixtures, name+".ssz.gz"))
	if e != nil {
		t.Fatal(e)
	}
	r, e := gzip.NewReader(bytes.NewReader(raw))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	data, e := io.ReadAll(r)
	if e != nil {
		t.Fatal(e)
	}
	return data
}

func fixture[T any](t *testing.T, name string) T {
	t.Helper()
	v, e := jsonfile.Read[T](filepath.Join(fixtures, name+".json"))
	if e != nil {
		t.Fatal(e)
	}
	return v
}

func TestRegisteredBlockExecutionFact(t *testing.T) {
	reg := fixture[Registration](t, "window/recent-registration")
	id := common.HexToHash("0xc5ba85a16f1e814b89ab25326667583057fd4d102bfbde5d42a3e5f1720f4a43")
	header := fixture[types.Header](t, "window/recent.execution")
	other := fixture[types.Header](t, "window/target.execution")
	raw := ssz(t, "window/recent.block")
	for _, tc := range []struct {
		name      string
		preset    l1source.Preset
		block     []byte
		execution common.Hash
		valid     bool
	}{
		{"mainnet", l1source.Mainnet, raw, header.Hash(), true},
		{"archive without preset", "", raw, header.Hash(), true},
		{"wrong preset", l1source.Minimal, raw, header.Hash(), false},
		{"different execution", l1source.Mainnet, raw, other.Hash(), false},
		{"different Beacon block", l1source.Mainnet, ssz(t, "window/target.block"), header.Hash(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := reg.VerifyBlock(id, HistoryV1, windowRules(reg.Network, tc.preset), tc.block, tc.execution)
			if (err == nil) != tc.valid {
				t.Fatalf("VerifyBlock returned %v, want valid=%t", err, tc.valid)
			}
		})
	}
}

func TestMinimalETH1VoteLimit(t *testing.T) {
	d := l1source.Minimal.SSZ()
	var state gloas.BeaconState
	if err := d.UnmarshalSSZ(&state, ssz(t, "minimal/window/recent.state")); err != nil {
		t.Fatal(err)
	}
	// The archived votes fit under both 31 and 32, which have the same tree
	// depth. A full minimal voting period spans four eight-slot epochs.
	state.ETH1DataVotes = slices.Repeat([]*phase0.ETH1Data{state.ETH1Data}, 32)
	if _, err := d.GetTree(&state); err != nil {
		t.Fatalf("32 votes: %v", err)
	}
	state.ETH1DataVotes = append(state.ETH1DataVotes, state.ETH1Data)
	if _, err := d.GetTree(&state); !errors.Is(err, sszutils.ErrListTooBig) {
		t.Fatalf("33 votes: got %v, want ErrListTooBig", err)
	}
}

// Extend each captured BeaconState with a typed historical summary. Compute
// the block vector independently of the generalized-index builder.
func TestHistoricalSummary(t *testing.T) {
	for _, tc := range windowPresets {
		t.Run(string(tc.preset), func(t *testing.T) {
			auth := fixture[l1source.Authority](t, tc.dir+"source/authority")
			data := fixture[l1source.Evidence](t, tc.dir+"source/evidence")
			target := data.Light.Data.Finalized.Beacon.Slot
			slotsPerRoot := tc.preset.HistoricalSlots()
			vectorDepth := bits.TrailingZeros64(slotsPerRoot)
			a := Anchor{Preset: tc.preset, Slot: slotsPerRoot + target + 1}
			// A period ends at an epoch boundary. Its ring includes the preceding window.
			roots := make([]phase0.Root, slotsPerRoot)
			roots[target] = phase0.Root(auth.LightClient.Checkpoint)
			nodes := append([]phase0.Root(nil), roots...)
			for len(nodes) > 1 {
				for i := 0; i < len(nodes)/2; i++ {
					var pair [64]byte
					copy(pair[:32], nodes[i*2][:])
					copy(pair[32:], nodes[i*2+1][:])
					nodes[i] = sha256.Sum256(pair[:])
				}
				nodes = nodes[:len(nodes)/2]
			}
			summaries := []*capella.HistoricalSummary{{BlockSummaryRoot: nodes[0]}}
			d := tc.preset.SSZ()
			var s gloas.BeaconState
			if e := d.UnmarshalSSZ(&s, ssz(t, tc.dir+"recent.state")); e != nil {
				t.Fatal(e)
			}
			s.Slot, s.BlockRoots = phase0.Slot(slotsPerRoot), roots
			period, e := d.MarshalSSZ(&s)
			if e != nil {
				t.Fatal(e)
			}
			s.Slot, s.BlockRoots, s.HistoricalSummaries = phase0.Slot(a.Slot), make([]phase0.Root, slotsPerRoot), summaries
			state, e := d.MarshalSSZ(&s)
			if e != nil {
				t.Fatal(e)
			}
			a.StateRoot, e = d.HashTreeRoot(&s)
			if e != nil {
				t.Fatal(e)
			}
			block := ssz(t, tc.dir+"target.block")
			h := fixture[types.Header](t, tc.dir+"target.execution")
			p, e := a.Build(target, state, block, period, &h)
			if e != nil {
				t.Fatal(e)
			}
			got, e := a.Verify(p)
			if e != nil || got.Hash() != data.Header.Hash() {
				t.Fatalf("historical execution: %v", e)
			}
			if _, e = a.Build(target, state, block, nil, &h); e == nil {
				t.Fatal("accepted missing boundary state")
			}
			for _, sibling := range []int{0, vectorDepth, vectorDepth + 1 + l1source.HistoricalRootsDepth, len(p.StateBranch) - 1} {
				p.StateBranch[sibling][0] ^= 1
				if _, e = a.Verify(p); e == nil {
					t.Fatalf("accepted altered historical path at %d", sibling)
				}
				p.StateBranch[sibling][0] ^= 1
			}
			// At exactly one window the old block still occupies its ring index.
			a.Slot--
			s.Slot = phase0.Slot(a.Slot)
			s.BlockRoots = roots
			state, e = d.MarshalSSZ(&s)
			if e != nil {
				t.Fatal(e)
			}
			a.StateRoot, e = d.HashTreeRoot(&s)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = a.Build(target, state, block, nil, &h); e != nil {
				t.Fatalf("last retained slot: %v", e)
			}

		})
	}
}

func TestRegisteredWindow(t *testing.T) {
	for _, tc := range windowPresets {
		// Mainnet supplies a real recent registration and a typed boundary
		// case above. Only minimal runs a complete live historical window.
		result := fixture[struct {
			RecentID common.Hash
			Target   uint64
			Anchor   string
		}](t, tc.dir+"baseline")
		registrations := map[string]common.Hash{"recent": result.RecentID}
		if tc.preset == l1source.Minimal {
			registrations["historical"] = fixture[struct{ HistoricalID common.Hash }](t, tc.dir+"result").HistoricalID
		}
		h := fixture[types.Header](t, tc.dir+"target.execution")
		block := ssz(t, tc.dir+"target.block")
		for name, id := range registrations {
			t.Run(string(tc.preset)+"/"+name, func(t *testing.T) {
				reg := fixture[Registration](t, tc.dir+name+"-registration")
				a, err := reg.Anchor(id, HistoryV1, windowRules(reg.Network, tc.preset))
				if err != nil {
					t.Fatal(err)
				}
				if a.Slot <= result.Target || (a.Slot-result.Target > tc.preset.HistoricalSlots()) != (name == "historical") {
					t.Fatal("wrong historical interval")
				}
				var period []byte
				if name == "historical" {
					period = ssz(t, tc.dir+"period.state")
				}
				p, err := a.Build(result.Target, ssz(t, tc.dir+name+".state"), block, period, &h)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(p, fixture[Opening](t, tc.dir+name+"-opening")) {
					t.Fatal("archived opening differs from published proof")
				}
				if tc.preset == l1source.Minimal {
					length := 14
					if name == "historical" {
						length = 43
					}
					if len(p.StateBranch) != length {
						t.Fatal("unexpected minimal branch length", len(p.StateBranch))
					}
				}
				got, err := a.Verify(p)
				if err != nil || fmt.Sprintf("%d %s", got.Number, got.Hash()) != result.Anchor {
					t.Fatal("wrong restored execution anchor", err)
				}
				wrong, err := reg.Anchor(id, HistoryV1, windowRules(reg.Network, tc.other))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := wrong.Verify(p); err == nil {
					t.Fatal("verified proof with wrong preset")
				}
				reg.StateRoot[0] ^= 1
				if _, err := reg.Anchor(id, HistoryV1, windowRules(reg.Network, tc.preset)); err == nil {
					t.Fatal("accepted substituted registered state")
				}
				for name, mutate := range map[string]func(*Opening){
					"missing history":   func(p *Opening) { p.StateBranch = nil },
					"missing execution": func(p *Opening) { p.ExecutionBranch = nil },
					"trailing witness":  func(p *Opening) { p.StateBranch = append(p.StateBranch, common.Hash{}) },
					"other slot":        func(p *Opening) { p.Block.Slot++ },
					"other execution":   func(p *Opening) { p.ExecutionRLP = append([]byte{0xff}, p.ExecutionRLP...) },
				} {
					bad := p
					mutate(&bad)
					if _, e := a.Verify(bad); e == nil {
						t.Errorf("accepted %s", name)
					}
				}
			})
		}
	}
}

func windowRules(network common.Hash, preset l1source.Preset) Rules {
	return ApprovedRules(l1source.Authority{Genesis: network, Preset: preset})
}
