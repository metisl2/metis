package node

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/state"
)

func qualificationParents(t testing.TB, visit func(uint64, *Node)) {
	t.Helper()
	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	file, err := os.Open("../spec/testvectors/requests/TestPermanentSequencers.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	}()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := gzipReader.Close(); err != nil {
			t.Error(err)
		}
	}()
	var vector struct{ Steps []requestStep }
	if err := json.NewDecoder(gzipReader).Decode(&vector); err != nil {
		t.Fatal(err)
	}
	if len(vector.Steps) < 6 {
		t.Fatal("signed history ends before MinBond increase")
	}
	for _, step := range vector.Steps[:6] {
		if err := n.Import(t.Context(), step.Record); err != nil {
			t.Fatal(err)
		}
		height := n.Head().H + 1
		if height != 5 && height != 7 {
			continue
		}
		visit(height, n)
	}
}

func TestMinBondIntervals(t *testing.T) {
	t.Parallel()

	qualificationParents(t, func(height uint64, n *Node) {
		sample, err := n.native.QualificationInterval()
		if err != nil {
			t.Fatal(err)
		}
		p := sample.Public
		if p.MemberCount != 16 || p.BondWrites+p.DisciplineWrites != 14 || p.BondWrites != 0 && height != 5 || p.DisciplineWrites != 0 && height != 7 || common.Hash(p.PreRoot) != n.Head().ConsensusRoot {
			t.Fatal("wrong signed MinBond transition", p)
		}
		raw, err := json.Marshal(sample)
		if err != nil {
			t.Fatal(err)
		}
		filename := strconv.FormatUint(height, 10) + ".json"
		if dir := os.Getenv("METIS_MINBOND_EXPORT"); dir != "" {
			if err := os.WriteFile(filepath.Join(dir, filename), raw, 0600); err != nil {
				t.Fatal(err)
			}
			public, err := json.MarshalIndent(p, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, strconv.FormatUint(height, 10)+".public.json"), append(public, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
		} else {
			want, err := os.ReadFile(filepath.Join("../spec/testvectors/minbond-interval", filename))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(want, raw) {
				t.Fatal("qualification witness differs at height", height)
			}
		}
	})
}

func BenchmarkQualificationWitness(b *testing.B) {
	qualificationParents(b, func(height uint64, n *Node) {
		b.Run(strconv.FormatUint(height, 10), func(b *testing.B) {
			path := filepath.Join("../spec/testvectors/minbond-interval", strconv.FormatUint(height, 10)+".public.json")
			want, err := jsonfile.Read[state.QualificationStatement](path)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				got, err := n.native.QualificationInterval()
				if err != nil || got.Public != want {
					b.Fatalf("qualification H%d: %v", height, err)
				}
			}
		})
	})
}
