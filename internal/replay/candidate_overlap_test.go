package replay

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	sample "github.com/metisl2/metis/internal/testcandidate"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func overlapCase(t testing.TB, mode string) {
	root := os.Getenv("METIS_REOPEN_FIXTURE")
	if root == "" {
		t.Skip("requires closed penalty deployment")
	}
	img := testgenesis.ApprovedFrom(t, filepath.Join(root, "source"))
	path := filepath.Join(t.TempDir(), "both")
	sample.Check(t, os.CopyFS(path, os.DirFS(filepath.Join(root, "both"))))
	n, err := node.OpenNodeContext(t.Context(), path, img)
	sample.Check(t, err)
	defer func() { sample.Check(t, n.Close()) }()
	head := n.Head()
	initial, err := n.Records().InstalledReplay(3)
	sample.Check(t, err)
	if _, ok := initial.Native(); ok || initial.Public().Kind() != protocol.InvalidPayload {
		t.Fatal("expected public-only H3")
	}
	checkOffline := func() {
		t.Helper()
		first, err := n.Records().FirstReplay(3)
		if err != nil || first != 0 {
			t.Fatal("unexpected native coverage", first, err)
		}
		if _, err := n.Records().InstalledRecord(3); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
			t.Fatal("unexpected online representation", err)
		}
	}
	if mode == "bad-witness" {
		checkOffline()
	}
	history := t.TempDir()
	read := func(name string) []byte {
		data, e := os.ReadFile(filepath.Join(root, "history", "3."+name))
		sample.Check(t, e)
		return data
	}
	src := read("history.json")
	if mode == "source" {
		src = []byte("{}")
	}
	sample.Check(t, os.WriteFile(filepath.Join(history, "3.history.json"), src, 0600))
	if mode != "local" {
		raw := read("witness.rlp")
		if mode == "bad-witness" {
			var w consensus.Witness
			sample.Check(t, rlp.DecodeBytes(raw, &w))
			w.Parent.H++
			raw, err = rlp.EncodeToBytes(&w)
			sample.Check(t, err)
		}
		sample.Check(t, os.WriteFile(filepath.Join(history, "3.witness.rlp"), raw, 0600))
	}
	disk, err := os.OpenRoot(history)
	sample.Check(t, err)
	defer func() { sample.Check(t, disk.Close()) }()
	raw := read("ssz")
	expected := initial.Public()
	h := uint64(3)
	switch mode {
	case "height":
		h = 2
	case "expected":
		expected = protocol.PublicReplay{}
	case "opening":
		r, e := protocol.DecodeRecord(raw)
		sample.Check(t, e)
		r.OriginalInput[0] ^= 1
		raw, e = r.MarshalSSZ()
		sample.Check(t, e)
	}
	id := "overlap-" + mode
	b, benchmark := t.(*testing.B)
	if benchmark {
		b.StartTimer()
	}
	sample.Begin(id)
	err = importSignedReplay(t.Context(), n, history, disk, h, raw, &expected)
	sample.End()
	if benchmark {
		b.StopTimer()
	}
	if mode == "witness" || mode == "local" {
		sample.Check(t, err)
	} else {
		want := map[string]string{
			"height":      "signed record differs from published replay inputs: archive returned height 3 for 2",
			"source":      "execution genesis differs from selected Ethereum network",
			"expected":    "signed record differs from published replay inputs",
			"opening":     "unattributable candidate",
			"bad-witness": "invalid witness parent",
		}
		sample.RejectionText(t, id, err, want[mode])
	}
	after, e := n.Records().InstalledReplay(3)
	sample.Check(t, e)
	if _, ok := after.Native(); ok || !after.Public().Equal(initial.Public()) || n.Head() != head || n.Halted() {
		t.Fatal("overlap changed installed history")
	}
	if mode == "bad-witness" {
		checkOffline()
		// With the witness absent the same request must succeed locally.
		sample.Check(t, disk.Remove("3.witness.rlp"))
		sample.Check(t, importSignedReplay(t.Context(), n, history, disk, h, raw, &expected))
		after, e = n.Records().InstalledReplay(3)
		sample.Check(t, e)
		if _, ok := after.Native(); ok || !after.Public().Equal(initial.Public()) || n.Head() != head || n.Halted() {
			t.Fatal("local retry changed installed history")
		}
		checkOffline()
	}
	sample.Save(t, id, []any{head, err != nil, after.Public().RecordHash(), n.Halted()})
}

func TestSignedPenaltyOverlapWitnessFailure(t *testing.T) { overlapCase(t, "bad-witness") }

func TestSignedPenaltyOverlap(t *testing.T) {
	for _, mode := range []string{"witness", "local", "height", "source", "expected", "opening"} {
		t.Run(mode, func(t *testing.T) { overlapCase(t, mode) })
	}
}

func BenchmarkCandidateOverlap(b *testing.B) {
	for _, mode := range []string{"witness", "local"} {
		b.Run(mode, func(b *testing.B) {
			b.StopTimer()
			for range b.N {
				overlapCase(b, mode)
			}
		})
	}
}
