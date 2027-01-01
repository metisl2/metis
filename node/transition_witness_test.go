package node

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"

	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/storage"
)

func TestTransitionWitnessWithoutSignatures(t *testing.T) {
	src := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/consensus-history.tar.gz", src)
	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), src, 3, nil); err != nil {
		t.Fatal(err)
	}
	view := n.History()
	for h := uint64(1); h <= 3; h++ {
		r, err := view.Records().InstalledReplay(h)
		if err != nil {
			t.Fatal(err)
		}
		signed, err := view.ExportArchive(t.Context(), h)
		if err != nil {
			t.Fatal(err)
		}
		if err := n.cl.Delete(storage.SignatureSidecarKey(h)); err != nil {
			t.Fatal(err)
		}
		if _, err := view.ExportArchive(t.Context(), h); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
			t.Fatal("signed archive remained available", err)
		}
		m, err := view.TransitionWitness(t.Context(), &r)
		if err != nil || m.Head != signed.Head || !bytes.Equal(m.Witness, signed.Witness) || !bytes.Equal(m.Source, signed.Source) {
			t.Fatal(h, err)
		}
		if h == 1 {
			o, ok := m.Opening.(NormalOpening)
			if !ok || !bytes.Equal(o.Header, signed.Header) || len(o.BAL) == 0 {
				t.Fatal("missing H1 execution")
			}
		} else if m.Opening != nil || m.Head.E != 1 {
			t.Fatal("inherited E1 was executed again", h)
		}
		r.Header.Time++
		if _, err := view.TransitionWitness(t.Context(), &r); err == nil {
			t.Fatal("accepted substituted input")
		}
	}
	r, err := view.Records().InstalledReplay(3)
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.PruneWitnesses(n.cl, 3, 3, []byte("pruned")); err != nil {
		t.Fatal(err)
	}
	if _, err := view.TransitionWitness(t.Context(), &r); err == nil || !strings.Contains(err.Error(), "H3") {
		t.Fatal("missing witness not localized", err)
	}
}

func TestTransitionStreamMissingParentHeader(t *testing.T) {
	t.Parallel()
	n := replayedSource(t, 1)
	v := n.History()
	r, err := v.Records().InstalledReplay(1)
	if err != nil {
		t.Fatal(err)
	}
	parent := r.BuildContext().Parent
	rawdb.DeleteHeader(n.el, parent.ExecutionHash, parent.E)
	if _, err := v.InstalledPublication(0); !errors.Is(err, storage.ErrInstalledHeaderUnavailable) {
		t.Fatal("missing genesis execution header", err)
	}
	if _, err := v.TransitionStream().WriteTransition(t.Context(), nil, &r); !errors.Is(err, storage.ErrInstalledHeaderUnavailable) {
		t.Fatal("stream lost missing header classification", err)
	}
}
