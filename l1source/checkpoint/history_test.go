package checkpoint

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/capella"
	"github.com/attestantio/go-eth2-client/spec/fulu"
	"github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
)

const fixtures = "../../spec/testvectors/checkpoint-history"

const slotsPerRoot = 8192
const vectorDepth = 13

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

func TestRegisteredHistory(t *testing.T) {
	for _, test := range []struct {
		fork, id string
		target   uint64
	}{
		{"fulu", "0xd6190ee1415d645652a87c931cc4aabf22d0c017abff4273314a96a2b0c0c6f0", 32},
		{"gloas", "0xfe986fdf6ab640d8c5e014847f6abe8322c70e8a943d050a6346ecedf3953133", 160},
	} {
		t.Run(test.fork, func(t *testing.T) {
			reg := fixture[Registration](t, test.fork+"-registration")
			id := common.HexToHash(test.id)
			a, e := reg.Anchor(id, HistoryV1, windowRules(reg.Network, "mainnet"))
			if e != nil {
				t.Fatal(e)
			}
			reg.StateRoot[0] ^= 1
			if _, e := reg.Anchor(id, HistoryV1, windowRules(reg.Network, "mainnet")); e == nil {
				t.Fatal("accepted substituted registered state")
			}
			h := fixture[types.Header](t, fmt.Sprintf("%d.execution", test.target))
			p, e := a.Build(test.target, ssz(t, fmt.Sprintf("%d.state", a.Slot)), ssz(t, fmt.Sprintf("%d.block", test.target)), nil, &h)
			if e != nil {
				t.Fatal(e)
			}
			want := fixture[Opening](t, test.fork+"-recent")
			if !reflect.DeepEqual(p, want) {
				t.Fatal("archived opening differs from published proof")
			}
			recovered, e := a.Verify(want)
			if e != nil || recovered.Hash() != h.Hash() {
				t.Fatalf("recovered header: %v", e)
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

func TestRegisteredBlockExecutionFact(t *testing.T) {
	reg := fixture[Registration](t, "gloas-registration")
	id := common.HexToHash("0xfe986fdf6ab640d8c5e014847f6abe8322c70e8a943d050a6346ecedf3953133")
	header := fixture[types.Header](t, "192.execution")
	raw := ssz(t, "192.block")
	if err := reg.VerifyBlock(id, HistoryV1, windowRules(reg.Network, "mainnet"), raw, header.Hash()); err != nil {
		t.Fatal(err)
	}
	other := fixture[types.Header](t, "160.execution")
	if err := reg.VerifyBlock(id, HistoryV1, windowRules(reg.Network, "mainnet"), raw, other.Hash()); err == nil {
		t.Fatal("accepted execution from a different block")
	}
	if err := reg.VerifyBlock(id, HistoryV1, windowRules(reg.Network, "mainnet"), ssz(t, "160.block"), header.Hash()); err == nil {
		t.Fatal("accepted a different Beacon block")
	}
}

// For the old route extend the captured BeaconState with a typed historical summary.
// Compute the 8192-leaf vector independently of the generalized-index builder.
func TestHistoricalSummary(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		target, gloasEpoch       uint64
		blockRoot, executionHash string
	}{
		{"fulu", 32, math.MaxUint64, "0x06838599ae84badb2c205cca2ad5f8294dee7529e93237b2707d96d6117830fd", "0xc96d5d5c3446dc60ade9ae16663eb2816291ee1bb3fc4aaee7362e519e46b88c"},
		{"gloas", 192, 6, "0x5fe5255318d62de7696ea485bb04bb23171f5a6f1ac7323cc449da53f44e68a8", "0x0e72f2d999acf9a266b2de633e8de0ff931378592171fc32701033a45619d879"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := Anchor{Slot: slotsPerRoot + tc.target + 1, GloasEpoch: tc.gloasEpoch}
			// A period ends at an epoch boundary. Its ring includes the preceding 8192 slots.
			roots := make([]phase0.Root, slotsPerRoot)
			roots[tc.target] = phase0.Root(common.HexToHash(tc.blockRoot))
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
			var s interface {
				UnmarshalSSZ([]byte) error
				MarshalSSZ() ([]byte, error)
				HashTreeRoot() ([32]byte, error)
			}
			var slot *phase0.Slot
			var ring *[]phase0.Root
			var history *[]*capella.HistoricalSummary
			var base string
			if tc.name == "fulu" {
				f := new(fulu.BeaconState)
				s, slot, ring, history, base = f, &f.Slot, &f.BlockRoots, &f.HistoricalSummaries, "64.state"
			} else {
				g := new(gloas.BeaconState)
				s, slot, ring, history, base = g, &g.Slot, &g.BlockRoots, &g.HistoricalSummaries, "192.state"
			}
			if e := s.UnmarshalSSZ(ssz(t, base)); e != nil {
				t.Fatal(e)
			}
			*slot, *ring = slotsPerRoot, roots
			period, e := s.MarshalSSZ()
			if e != nil {
				t.Fatal(e)
			}
			*slot, *ring, *history = phase0.Slot(a.Slot), make([]phase0.Root, slotsPerRoot), summaries
			state, e := s.MarshalSSZ()
			if e != nil {
				t.Fatal(e)
			}
			a.StateRoot, e = s.HashTreeRoot()
			if e != nil {
				t.Fatal(e)
			}
			block := ssz(t, fmt.Sprintf("%d.block", tc.target))
			h := fixture[types.Header](t, fmt.Sprintf("%d.execution", tc.target))
			p, e := a.Build(tc.target, state, block, period, &h)
			if e != nil {
				t.Fatal(e)
			}
			got, e := a.Verify(p)
			if e != nil || got.Hash() != common.HexToHash(tc.executionHash) {
				t.Fatalf("historical execution: %v", e)
			}
			if _, e = a.Build(tc.target, state, block, nil, &h); e == nil {
				t.Fatal("accepted missing boundary state")
			}
			for _, sibling := range []int{0, vectorDepth, vectorDepth + 1 + summaryListDepth, len(p.StateBranch) - 1} {
				p.StateBranch[sibling][0] ^= 1
				if _, e = a.Verify(p); e == nil {
					t.Fatalf("accepted altered historical path at %d", sibling)
				}
				p.StateBranch[sibling][0] ^= 1
			}
			// At exactly 8192 slots the old block still occupies its ring index.
			a.Slot--
			*slot = phase0.Slot(a.Slot)
			*ring = roots
			state, e = s.MarshalSSZ()
			if e != nil {
				t.Fatal(e)
			}
			a.StateRoot, e = s.HashTreeRoot()
			if e != nil {
				t.Fatal(e)
			}
			if _, e = a.Build(tc.target, state, block, nil, &h); e != nil {
				t.Fatalf("last retained slot: %v", e)
			}

		})
	}
}

func TestRegisteredWindow(t *testing.T) {
	result := fixture[struct {
		RecentID, HistoricalID common.Hash
		Target                 uint64
		Anchor                 string
	}](t, "window/result")
	h := fixture[types.Header](t, "window/target.execution")
	block := ssz(t, "window/target.block")
	for _, tc := range []struct {
		name       string
		id         common.Hash
		historical bool
	}{{"recent", result.RecentID, false}, {"historical", result.HistoricalID, true}} {
		t.Run(tc.name, func(t *testing.T) {
			reg := fixture[Registration](t, "window/"+tc.name+"-registration")
			a, err := reg.Anchor(tc.id, HistoryV1, windowRules(reg.Network, "mainnet"))
			if err != nil {
				t.Fatal(err)
			}
			if a.Slot <= result.Target || (a.Slot-result.Target > slotsPerRoot) != tc.historical {
				t.Fatal("wrong historical interval")
			}
			var period []byte
			if tc.historical {
				period = ssz(t, "window/period.state")
			}
			proof, err := a.Build(result.Target, ssz(t, "window/"+tc.name+".state"), block, period, &h)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(proof, fixture[Opening](t, "window/"+tc.name+"-opening")) {
				t.Fatal("opening differs from registered archive")
			}
			got, err := a.Verify(proof)
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprintf("%d %s", got.Number, got.Hash()) != result.Anchor {
				t.Fatal("restored a different execution anchor")
			}
		})
	}
}

func TestMinimalHistoricalWindow(t *testing.T) {
	block := ssz(t, "minimal/32.block")
	h := fixture[types.Header](t, "minimal/32.execution")
	for _, tc := range []struct {
		slot         uint64
		root         string
		branchLength int
	}{
		{96, "0x0b49ddc032c22144f0e013132ae8c375b99dad250943552e861040654dd06dae", 14},
		{97, "0x1d520af3bb01cb4a50ec04545fd6125b28671a8c1dc96a6ea863659b2ca2a5d3", 43},
	} {
		a := Anchor{Preset: "minimal", Slot: tc.slot, StateRoot: common.HexToHash(tc.root), GloasEpoch: 6}
		var period []byte
		if tc.slot == 97 {
			period = ssz(t, "minimal/64.state")
		}
		p, err := a.Build(32, ssz(t, fmt.Sprintf("minimal/%d.state", tc.slot)), block, period, &h)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.StateBranch) != tc.branchLength {
			t.Fatalf("slot %d: branch length %d", tc.slot, len(p.StateBranch))
		}
		a.Preset = "mainnet"
		if _, err := a.Verify(p); err == nil {
			t.Fatal("verified minimal SSZ branch with mainnet preset")
		}
	}
}

func TestMinimalRegisteredWindow(t *testing.T) {
	const dir = "minimal/window/"
	result := fixture[struct {
		RecentID, HistoricalID common.Hash
		Target                 uint64
		Anchor                 string
	}](t, dir+"result")
	for name, id := range map[string]common.Hash{"recent": result.RecentID, "historical": result.HistoricalID} {
		reg := fixture[Registration](t, dir+name+"-registration")
		a, err := reg.Anchor(id, HistoryV1, windowRules(reg.Network, "minimal"))
		if err != nil {
			t.Fatal(name, err)
		}
		p := fixture[Opening](t, dir+name+"-opening")
		wrong, err := reg.Anchor(id, HistoryV1, windowRules(reg.Network, "mainnet"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := wrong.Verify(p); err == nil {
			t.Fatal("verified a minimal proof under mainnet rules")
		}
		h, err := a.Verify(p)
		if err != nil || p.Block.Slot != result.Target || fmt.Sprintf("%d %s", h.Number, h.Hash()) != result.Anchor {
			t.Fatal("wrong minimal execution anchor", name, err)
		}
	}
}

func windowRules(network common.Hash, preset l1source.Preset) Rules {
	return ApprovedRules(l1source.Authority{Genesis: network, GloasEpoch: 6, Preset: preset})
}
