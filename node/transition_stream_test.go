//go:build metis_dev_recovery && (darwin || linux)

package node

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestTransitionStream(t *testing.T) {
	root := os.Getenv("METIS_RETENTION_FIXTURE")
	if root == "" {
		t.Skip("requires the H5 settlement and snapshot fixture")
	}
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(root, "recovery-approval.json"))
	img := testgenesis.ApprovedFrom(t, filepath.Join(root, "source"))
	tip, err := jsonfile.Read[struct{ AcceptedID common.Hash }](filepath.Join(root, "next.accepted.json"))
	check(t, err)
	pubs, err := publication.VerifyFinalized(t.Context(), img, filepath.Join(root, "route.json"), filepath.Join(root, "publication-evidence-next"), 5, tip.AcceptedID, publication.ExactEndpoint)
	check(t, err)
	proof, err := publication.Prefix(img, pubs)
	check(t, err)
	history := filepath.Join(root, "history")
	n := installed(t, t.TempDir(), img)
	defer func() { check(t, n.Close()) }()
	check(t, n.ReplayDirectory(t.Context(), history, 5, nil))
	inputs := transitionInputs(t, history, 5)
	if len(pubs) != 2 || pubs[0].Accepted.H != 2 || inputs[0].Header.ExecutionHash != inputs[1].Header.ExecutionHash ||
		inputs[1].Header.ExecutionHash != inputs[2].Header.ExecutionHash || inputs[2].Header.ExecutionHash == inputs[3].Header.ExecutionHash {
		t.Fatal("expected H2 and H3 to inherit H1 until H4 executes")
	}

	// Compare with the one-record API on fully signed history, independently
	// of the released certificates, state generation and stream cursor.
	var rows [5]bytes.Buffer
	var parents [5]*protocol.SourcePublication
	for i := range inputs {
		check(t, n.History().WriteTransition(t.Context(), &rows[i], &inputs[i]))
		parents[i], err = n.History().InstalledPublication(uint64(i))
		check(t, err)
		if parents[i] == nil || parents[i].Head != inputs[i].BuildContext().Parent {
			t.Fatalf("unexpected parent at H%d", i+1)
		}
	}
	write := func(t *testing.T, stream *TransitionStream, height int, factsOnly bool) {
		t.Helper()
		i := height - 1
		var got bytes.Buffer
		var out io.Writer
		if !factsOnly {
			out = &got
		}
		input := inputs[i]
		parent, err := stream.WriteTransition(t.Context(), out, &input)
		check(t, err)
		if !reflect.DeepEqual(parent, parents[i]) || !factsOnly && !bytes.Equal(got.Bytes(), rows[i].Bytes()) {
			t.Fatalf("H%d: parent or exported bytes differ from signed history", height)
		}
		// Neither input nor returned values, including mutable fee integers,
		// can change the facts inherited by the next CL-only height.
		input.Header.ExecutionHash[0] ^= 1
		parent.AnchorRoot[0] ^= 1
		parent.Head.H++
		parent.BaseFee.SetInt64(-1)
		parent.BlobBaseFee.SetInt64(-1)
	}

	// H3 is signed. Its parent can use an independently trusted H2 state
	// checkpoint even after H1-H2 unsigned Replay permission disappears.
	rotateStartupFixture(t, n, root, proof, pubs[0], 1)
	t.Run("checkpoint parent", func(t *testing.T) {
		stream := n.History().TransitionStream()
		write(t, stream, 2, false)
		t.Setenv("METIS_RECOVERY_APPROVAL", "")
		write(t, stream, 3, false)
	})
	rotateStartupFixture(t, n, root, proof, pubs[1], 0)
	view := n.History()
	t.Run("sequential and random access", func(t *testing.T) {
		stream := view.TransitionStream()
		for _, h := range []int{1, 2, 3, 4, 5, 2, 4, 4, 1, 5} {
			write(t, stream, h, false)
		}
	})
	t.Run("failures and retry", func(t *testing.T) {
		stream := view.TransitionStream()
		write(t, stream, 1, true)
		bad := inputs[1]
		bad.Header.Time++
		if _, err := stream.WriteTransition(t.Context(), nil, &bad); err == nil {
			t.Fatal("facts-only export accepted a substituted replay")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var out bytes.Buffer
		if _, err := stream.WriteTransition(ctx, &out, &inputs[1]); !errors.Is(err, context.Canceled) || out.Len() != 0 {
			t.Fatal("canceled export emitted data or lost cancellation", err)
		}
		r, w := io.Pipe()
		check(t, r.Close())
		defer func() { check(t, w.Close()) }()
		if _, err := stream.WriteTransition(t.Context(), w, &inputs[1]); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatal("lost write failure", err)
		}
		write(t, stream, 2, false)
		key := storage.WitnessKey(3)
		witness, err := n.cl.Get(key)
		check(t, err)
		check(t, n.cl.Delete(key))
		write(t, stream, 3, true)
		if _, err := stream.WriteTransition(t.Context(), &out, &inputs[2]); err == nil || out.Len() != 0 {
			t.Fatal("facts-only read authorized export without Witness", err)
		}
		check(t, n.cl.Put(key, witness))
		write(t, stream, 3, false)
	})
	// With the checkpoint now at H5, H2 is still a trusted endpoint, but
	// the inherited EL publication depends on H1 Replay authority.
	for _, failure := range []string{"withdraw approval", "remove producer"} {
		t.Run(failure, func(t *testing.T) {
			full, facts := view.TransitionStream(), view.TransitionStream()
			write(t, full, 2, false)
			write(t, facts, 2, true)
			// At H4 even the immediate parent is signed. Its inherited
			// publication still requires authorization for H1.
			inherited := view.TransitionStream()
			write(t, inherited, 2, true)
			write(t, inherited, 3, true)
			key := storage.ReplayKey(1)
			row, err := n.cl.Get(key)
			check(t, err)
			want := publication.ErrSignatureAuthPending
			if failure == "withdraw approval" {
				t.Setenv("METIS_RECOVERY_APPROVAL", "")
			} else {
				check(t, n.cl.Delete(key))
				want = storage.ErrMissingRow
			}
			_, err = view.Records().InstalledHeadAt(2)
			check(t, err)
			_, err = view.Records().InstalledReplay(3)
			check(t, err)
			var out bytes.Buffer
			if _, err := full.WriteTransition(t.Context(), &out, &inputs[2]); !errors.Is(err, want) || out.Len() != 0 {
				t.Fatal("cached H1 authorized export", err)
			}
			if _, err := facts.WriteTransition(t.Context(), nil, &inputs[2]); !errors.Is(err, want) || n.Halted() {
				t.Fatal("cached H1 authorized facts or caused a false halt", err)
			}
			if _, err := inherited.WriteTransition(t.Context(), nil, &inputs[3]); !errors.Is(err, want) || n.Halted() {
				t.Fatal("signed H3 masked unavailable H1 publication", err)
			}
			if failure == "withdraw approval" {
				t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(root, "recovery-approval.json"))
			} else {
				check(t, n.cl.Put(key, row))
			}
			write(t, full, 3, false)
		})
	}
}
