package node

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

func qualificationParents(t testing.TB, visit func(uint64, uint64, *Node)) {
	t.Helper()
	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	dir := os.Getenv("METIS_REQUEST_HISTORY_EXPORT")
	if dir == "" {
		dir = "../spec/testvectors/requests"
	}
	file, err := os.Open(filepath.Join(dir, "TestPermanentSequencers.json.gz"))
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
	if len(vector.Steps) < 7 {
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
		next, err := protocol.DecodeRecord(vector.Steps[height-1].Record)
		if err != nil || next.Open.Height != height || next.Open.Parent != n.Head() {
			t.Fatal("invalid qualification Open", height, err)
		}
		visit(height, next.Open.OpenTime, n)
	}
}

func TestMinBondIntervals(t *testing.T) {
	t.Parallel()

	qualificationParents(t, func(height, openTime uint64, n *Node) {
		sample, err := n.native.QualificationInterval(openTime)
		if err != nil {
			t.Fatal(err)
		}
		p := sample.Public
		if len(sample.Witness.Registered) != 16 || p.PreRoot != p.PostRoot || height == 5 && len(p.Active) != 16 || height == 7 && len(p.Active) != 2 || common.Hash(p.PreRoot) != n.Head().ConsensusRoot {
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
	qualificationParents(b, func(height, openTime uint64, n *Node) {
		b.Run(strconv.FormatUint(height, 10), func(b *testing.B) {
			path := filepath.Join("../spec/testvectors/minbond-interval", strconv.FormatUint(height, 10)+".public.json")
			want, err := jsonfile.Read[state.QualificationStatement](path)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				got, err := n.native.QualificationInterval(openTime)
				if err != nil || !reflect.DeepEqual(got.Public, want) {
					b.Fatalf("qualification H%d: %v", height, err)
				}
			}
		})
	})
}
