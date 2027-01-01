//go:build metis_dev_recovery && (darwin || linux)

package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/storage"
)

// Use a real H2 checkpoint and H3..5 execution suffix. Missing H1 must
// be observable only when the requested operation actually depends on H1.
func TestRotatedHistoryDependencies(t *testing.T) {
	root := os.Getenv("METIS_RETENTION_FIXTURE")
	if root == "" {
		t.Skip("requires settlement fixture with snapshot/")
	}
	t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(root, "recovery-approval.json"))
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	history := filepath.Join(root, "history")
	img := testgenesis.ApprovedFrom(t, filepath.Join(root, "source"))
	tip, err := jsonfile.Read[struct{ AcceptedID common.Hash }](filepath.Join(root, "next.accepted.json"))
	must(t, err)
	pubs, err := publication.VerifyFinalized(t.Context(), img, filepath.Join(root, "route.json"), filepath.Join(root, "publication-evidence-next"), 5, tip.AcceptedID, publication.ExactEndpoint)
	must(t, err)
	proof, err := publication.Prefix(img, pubs)
	must(t, err)
	for _, tc := range []string{"unrelated", "sidecar iterator", "crossing proof", "anchor", "suffix", "successive", "native endpoint"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			n := installed(t, dir, img)
			release := 0
			if tc == "crossing proof" {
				src := installed(t, t.TempDir(), img)
				must(t, src.ReplayDirectory(ctx, history, 5, nil))
				v, a, load := installedTestRange(t, src, 1, 5)
				must(t, n.InstallSignatureRange(ctx, v, &a, load))
				must(t, src.Close())
			} else {
				must(t, n.ReplayDirectory(ctx, history, 5, nil))
				if tc == "unrelated" || tc == "native endpoint" {
					release = 1
				}
			}
			head := n.Head()
			checkpoint := pubs[0]
			if tc == "native endpoint" {
				checkpoint = pubs[1]
			}
			rotateStartupFixture(t, n, root, proof, checkpoint, release)
			anchor := checkpoint.Accepted.H
			if tc == "successive" {
				prior := n.History()
				_, err := prior.Records().InstalledReplay(1)
				must(t, err)
				rotateStartupFixture(t, n, root, proof, pubs[1], 0)
				if prior.authentication == n.authentication || prior.StateAnchor().H != 2 {
					t.Fatal("rotation reused or changed a pinned generation")
				}
				// Only CL and EL history is needed, even after the previous
				// path state was closed and its directory released.
				_, err = prior.Records().InstalledReplay(1)
				must(t, err)
				anchor = 5
			}
			key := storage.ReplayKey(1)
			row, err := n.cl.Get(key)
			must(t, err)
			switch tc {
			case "native endpoint":
				// Reopen without the in-memory settlement observation.
			case "successive":
				must(t, n.cl.Delete(storage.SignatureSidecarKey(3)))
			case "anchor":
				gen, err := readStateGeneration(n.cl)
				must(t, err)
				gen.Snapshot.Trust.AcceptedID[0] ^= 1
				raw, err := json.Marshal(gen)
				must(t, err)
				must(t, n.cl.Put([]byte(stateGenerationKey), raw))
			case "suffix":
				must(t, n.cl.Delete(storage.ReplayKey(3)))
			case "sidecar iterator":
				// A point lookup cannot see the malformed neighbouring key.
				must(t, n.cl.Put(append(storage.SignatureSidecarKey(1), 0), []byte{1}))
			default:
				must(t, n.cl.Delete(key))
			}
			must(t, n.cl.SyncKeyValue())
			must(t, n.Close())
			n, err = OpenNodeContext(ctx, dir, img)
			if tc == "crossing proof" || tc == "anchor" || tc == "suffix" {
				if err == nil {
					_ = n.Close()
					t.Fatal("opened with damaged required input")
				}
				if tc != "anchor" && !errors.Is(err, storage.ErrMissingRow) {
					t.Fatal(err)
				}
				return
			}
			must(t, err)
			defer func() { must(t, n.Close()) }()
			if n.Head() != head || n.Halted() || n.StateAnchor().H != anchor || n.Records().FirstRecord() != 1 {
				t.Fatal("incorrect head after rotation")
			}
			if tc == "native endpoint" {
				checkNativeEndpoint(t, n, pubs[0])
				return
			}
			if tc == "successive" {
				if _, err := n.Records().InstalledReplay(3); err == nil || n.Halted() {
					t.Fatal("missing authority in newly deferred range", err)
				}
				side := storage.SignatureSidecarKey(1)
				data, err := n.cl.Get(side)
				must(t, err)
				data[len(data)-1] ^= 1
				must(t, n.cl.Put(side, data))
				if _, err := n.Records().InstalledRecord(1); err == nil {
					t.Fatal("accepted altered original signature")
				}
				if _, err := n.Records().InstalledReplay(1); err == nil {
					t.Fatal("used altered signature for replay")
				}
				return
			}
			_, err = n.Records().InstalledReplay(5)
			must(t, err)
			if tc == "unrelated" {
				for _, h := range []uint64{1, 2} {
					if _, err = n.Records().InstalledReplay(h); !errors.Is(err, storage.ErrMissingRow) {
						t.Fatalf("H%d should depend on missing H1: %v", h, err)
					}
				}
				if n.Halted() || n.Head() != head {
					t.Fatal("a missing row changed consensus")
				}
				must(t, n.cl.Put(key, row))
				w := n.History().working(nil, new(replayCursor))
				w.cl = failingHistoryRead{w.cl, key}
				if _, err := w.storedReplay(2); !errors.Is(err, syscall.EIO) || errors.Is(err, storage.ErrMissingRow) || n.Halted() {
					t.Fatal("lost H1 I/O failure during H2 authentication", err)
				}
			}
			input, err := n.Records().InstalledReplay(1)
			must(t, err)
			if tc == "unrelated" {
				view := n.History()
				material, err := view.TransitionWitness(ctx, &input)
				must(t, err)
				if material.Head.H != 1 || len(material.Witness) == 0 {
					t.Fatal("missing H1 transition")
				}
				// Repair after a failure can succeed, and an intervening write
				// must invalidate the complete previously authenticated range.
				row[len(row)-1] ^= 1
				must(t, n.cl.Put(key, row))
				if _, err = n.Records().InstalledReplay(2); err == nil {
					t.Fatal("cached certificate hid damage at H1")
				}
				if _, err := view.TransitionWitness(ctx, &input); err == nil || n.Halted() {
					t.Fatal("export trusted a previously read input after damage", err)
				}
				_, err = n.Records().InstalledReplay(3)
				must(t, err)
			}
		})
	}
}

type failingHistoryRead struct {
	storage.SourceReader
	key []byte
}

func (db failingHistoryRead) Get(key []byte) ([]byte, error) {
	if bytes.Equal(key, db.key) {
		return nil, &os.PathError{Op: "read", Path: "history", Err: syscall.EIO}
	}
	return db.SourceReader.Get(key)
}

func checkNativeEndpoint(t *testing.T, n *Node, first publication.Settlement) {
	t.Helper()
	id := first.AcceptedID
	view := n.History()
	instance := view.base.Trust.Route.Instance
	checkEndpoint := func() {
		t.Helper()
		ep, err := view.certificateIdentity(instance, 2, id)
		if err != nil || ep.ID != id || ep.Record.Head != first.Accepted.BlockAnchor || *ep.Record.Outbox != first.Accepted.Outbox {
			t.Fatal("lost H2 identity", err)
		}
		// An endpoint result must not give its caller a writable cache entry.
		ep.Record.Outbox.Count++
	}
	checkEndpoint()
	if _, err := view.certificateIdentity(common.Hash{123}, 2, id); err == nil {
		t.Fatal("changed deployment accepted")
	}
	if _, err := view.certificateIdentity(instance, 3, id); err == nil {
		t.Fatal("wrong height accepted")
	}
	if _, err := view.Records().InstalledReplay(1); err != nil {
		t.Fatal(err)
	}
	t.Run("withdrawal", func(t *testing.T) {
		t.Setenv("METIS_RECOVERY_APPROVAL", "")
		checkEndpoint()
		if _, err := view.Records().InstalledReplay(1); !errors.Is(err, publication.ErrSignatureAuthPending) {
			t.Fatal("endpoint granted replay", err)
		}
	})
	if _, err := view.Records().InstalledReplay(2); err != nil {
		t.Fatal(err)
	}
	key := finalityEvidenceKey(id)
	raw, err := n.cl.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	var changed finalizedRangeEvidence
	if err = json.Unmarshal(raw, &changed); err != nil {
		t.Fatal(err)
	}
	changed.Record.Outbox.Count++
	bad, err := json.Marshal(changed)
	if err != nil {
		t.Fatal(err)
	}
	if err = n.cl.Put(key, bad); err != nil {
		t.Fatal(err)
	}
	if _, err = view.certificateIdentity(instance, 2, id); err == nil {
		t.Fatal("stale Accepted opening hid changed Outbox")
	}
	if _, err = view.Records().InstalledReplay(1); err == nil || n.Halted() {
		t.Fatal("range reuse hid changed certificate or caused a halt", err)
	}
	if err = n.cl.Put(key, raw); err != nil {
		t.Fatal(err)
	}
	checkEndpoint()
	if _, err = view.Records().InstalledReplay(1); err != nil {
		t.Fatal(err)
	}
}
