package node

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

// TestReplayReopen reads a closed penalty-programs deployment. Use a separate
// writable copy for each binary, including the Validator's private journal.
func TestReplayReopen(t *testing.T) {
	root := os.Getenv("METIS_REOPEN_FIXTURE")
	if root == "" {
		t.Skip("requires a copy of a closed penalty-programs deployment")
	}
	img := testgenesis.ApprovedFrom(t, filepath.Join(root, "source"))
	head, err := jsonfile.Read[protocol.Head](filepath.Join(root, "head.json"))
	if err != nil || head.H != 5 {
		t.Fatal("unexpected common head", err)
	}
	journal := filepath.Join(root, "mixed-signer")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Log("network", img.NetworkInstanceID(), "head", head)
	outboxes := make(map[uint64]protocol.OutboxCheckpoint)
	for pass := range 2 {
		checkResultJournal(t, root, journal)
		v := validatorSigner(t, journal, 1)
		check(v.BindNetwork(img.NetworkInstanceID()))
		if v.RetiredThrough() != 0 {
			t.Fatal("fixture lost active duties")
		}
		for _, name := range []string{"producer", "both", "rejudged"} {
			approval := "both.json"
			if name == "rejudged" {
				approval = "history-approval.json"
			}
			t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(root, approval))
			n, err := OpenNodeContext(t.Context(), filepath.Join(root, name), img)
			check(err)
			if n.Head() != head || n.Halted() {
				t.Fatal(name, "changed head or halt")
			}
			if err := n.CheckSigningHistory(v); name == "producer" {
				check(err)
			} else if err == nil || !strings.Contains(err.Error(), "missing authenticated online history") || n.Halted() {
				t.Fatal(name, "offline signer eligibility", err)
			}
			for h := uint64(1); h <= head.H; h++ {
				box := checkReopenedHeight(t, n, root, name, h)
				if pass == 0 && name == "producer" {
					outboxes[h] = box
				} else if box != outboxes[h] {
					t.Fatalf("pass %d %s H%d Outbox %v differs from producer %v", pass, name, h, box, outboxes[h])
				}
			}
			check(n.Close())
			t.Logf("pass %d %s H1-H5 verified", pass, name)
		}
		check(v.Close())
		if n, err := OpenNodeContext(t.Context(), filepath.Join(root, "both"), img); err == nil {
			t.Fatal("H3 withdrawal ignored", n.Close())
		} else if !errors.Is(err, protocol.ErrMissingCandidate) {
			t.Fatal("wrong withdrawal error", err)
		}
	}
}

func checkResultJournal(t *testing.T, root, journal string) {
	t.Helper()
	db, err := storage.OpenSignerJournal(journal)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	for h := uint64(1); h <= 5; h++ {
		duty, err := storage.HasSigningResponsibility(db, h)
		if err != nil || !duty {
			t.Fatal("no duty", h, err)
		}
		r := reopenRecord(t, root, h)
		slot := storage.NewSigningSlot(protocol.ResultSigning, h)
		intent, frozen, err := slot.ReadIntent(db)
		if err != nil || len(intent) == 0 || len(frozen) == 0 {
			t.Fatal("empty result intent", h, err)
		}
		sealed, err := signer.DecodeResultMaterials(intent, frozen)
		if err != nil || sealed.Record.Header != r.Header || !bytes.Equal(sealed.Record.OriginalInput, r.OriginalInput) {
			t.Fatal("result material", h, err)
		}
		sig, err := slot.ReadSignature(db)
		if err != nil || sig == nil || len(*sig) == 0 || !bytes.Equal(*sig, r.Signature) {
			t.Fatal("wrong response", h, err)
		}
		deliveries := 0
		for obs, e := range storage.DeliveryHistory(db, h) {
			if e != nil {
				t.Fatal(e)
			}
			if len(obs.Input) != 0 {
				original, e := protocol.DecodeCandidateDelivery(obs.Input, r.Winner.Descriptor)
				if e != nil || !bytes.Equal(original.OriginalInput, r.OriginalInput) {
					t.Fatal("wrong delivery", h, e)
				}
				deliveries++
			}
		}
		if (deliveries > 0) != (len(r.OriginalInput) > 0) {
			t.Fatal("wrong delivery count", h, deliveries)
		}
		t.Logf("H%d validator=%x intent=%d frozen=%d original=%d signature=%d receipts=%d", h, r.Open.ValidatorKeyID, len(intent), len(frozen), len(r.OriginalInput), len(*sig), deliveries)
	}
}

func reopenRecord(t *testing.T, root string, h uint64) *protocol.Record {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "history", fmt.Sprintf("%d.ssz", h)))
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func checkReopenedHeight(t *testing.T, n *Node, root, name string, h uint64) protocol.OutboxCheckpoint {
	t.Helper()
	r := reopenRecord(t, root, h)
	want, err := r.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	p, err := want.Public().MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	got, err := n.Records().InstalledReplay(h)
	missing := h == 5 && name != "producer" || h == 3 && name == "both"
	if f, ok := got.Native(); err != nil || ok == missing || !got.Public().Equal(want.Public()) || ok && !want.Equal(f) {
		t.Fatal(name, h, "opened materials", err)
	}
	digest, err := protocol.HashPublicRecord(h, p)
	if err != nil {
		t.Fatal(err)
	}
	check := func(key []byte, present bool, expected []byte) {
		t.Helper()
		has, err := n.cl.Has(key)
		if err != nil || has != present {
			t.Fatalf("%s H%d key %x present %t: %v", name, h, key, has, err)
		}
		if present && expected != nil {
			data, err := n.cl.Get(key)
			if err != nil || !bytes.Equal(data, expected) {
				t.Fatalf("%s H%d key %x: %v", name, h, key, err)
			}
		}
	}
	check(storage.ReplayKey(h), true, p)
	check(storage.AuthenticatedReplayKey(h), name != "producer", digest[:])
	check(storage.SignatureSidecarKey(h), name == "producer", nil)
	check(storage.InvalidCandidateKey(h), r.Decision.Predicate != 0 && !missing, r.OriginalInput)
	check(storage.MissingCandidateKey(h), missing, nil)
	check(storage.SignatureReplayKey(h), false, nil)
	check(storage.FinalizedReplayKey(h), false, nil)
	first, err := n.Records().FirstReplay(h)
	wantFirst := uint64(1)
	if missing {
		wantFirst = 0
	} else if h == 4 && name == "both" {
		wantFirst = 4
	}
	if err != nil || first != wantFirst {
		t.Fatal("native suffix", name, h, first, err)
	}
	signed, err := n.Records().InstalledRecord(h)
	if name == "producer" {
		raw, e := r.MarshalSSZ()
		if err != nil || e != nil || !bytes.Equal(raw, signed) {
			t.Fatal("signed bytes", h, err, e)
		}
		bundle, e := n.ExportBundle(h)
		archive, exportErr := n.ExportArchive(t.Context(), h)
		if exportErr != nil || !bytes.Equal(raw, archive.Record) || !bytes.Equal(archive.Witness, bundle.Witness) || !bytes.Equal(archive.Source, bundle.Source) {
			t.Fatal("archive export mismatch", h, exportErr)
		}
		if e != nil || !bytes.Equal(bundle.Record, raw) || len(bundle.Witness) == 0 {
			t.Fatal("archive", h, e)
		}
	} else if !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatal("offline signature status", h, err)
	}
	height, err := n.Records().InstalledHeadAt(h)
	if err != nil || height.ConsensusRoot != r.Header.ConsensusRoot || height.ExecutionHash != r.Header.ExecutionHash {
		t.Fatal(name, h, err)
	}
	box, err := n.InstalledOutbox(height)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s H%d first=%d P=%x head=%v outbox=%v", name, h, first, digest, height, box)
	return box
}
