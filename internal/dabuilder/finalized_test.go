package dabuilder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/internal/replay"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

// Rebuild the two actual settlements from an independent signed import,
// then offer the same tasks from a node that never had sidecars.
func TestFinalizedNativeFallback(t *testing.T) {
	testFinalizedPreparedReuse(t, false)
}

// Only immutable inputs from a single deployment are shared. Every failing
// recovery gets its own destination and checkpoint.
type finalizedDeployment struct {
	image *genesis.Image
	root  string
	route checkpoint.AcceptedRoute
	pubs  []publication.Settlement
	head  protocol.Head
}

func testFinalizedPreparedReuse(t *testing.T, approved bool) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires the two settlements from tools/da/settlement-ranges.sh")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	fixture, err := filepath.Abs(fixture)
	check(err)
	t.Chdir("../..")
	pin := filepath.Join(fixture, "recovery-approval.json")
	t.Setenv("METIS_RECOVERY_APPROVAL", "")
	if approved {
		t.Setenv("METIS_RECOVERY_APPROVAL", pin)
	}
	ctx := t.Context()
	source, history := filepath.Join(fixture, "source"), filepath.Join(fixture, "history")
	route, evidence := filepath.Join(fixture, "route.json"), filepath.Join(fixture, "publication-evidence-next")
	image, err := genesis.BuildApproved(source, "contracts/out")
	check(err)
	target, err := jsonfile.Read[struct{ AcceptedID common.Hash }](filepath.Join(fixture, "next.accepted.json"))
	check(err)
	want, err := jsonfile.Read[protocol.Head](filepath.Join(history, "head.json"))
	check(err)
	original, store, dst := t.TempDir(), t.TempDir(), t.TempDir()
	_, err = replay.Signed(ctx, image, original, history, history, want.H, false, &want)
	check(err)
	signed, err := node.OpenNode(original, image)
	check(err)
	box, err := signed.InstalledOutbox(want)
	check(err)
	deployment, err := jsonfile.Read[checkpoint.AcceptedRoute](route)
	check(err)
	authority := image.SourceAuthority()
	owner := da.SettlementTarget{ChainID: authority.Chain.ChainID.String(), GenesisHash: authority.Genesis, Address: deployment.Address, Instance: deployment.Instance}
	frozen := freezeSignedRanges(t, signed, image, store, owner)
	check(signed.Close())

	pubs, err := publication.VerifyFinalized(ctx, image, route, evidence, want.H, target.AcceptedID, publication.ExactEndpoint)
	check(err)
	if len(pubs) != len(frozen) {
		t.Fatal("expected two authenticated intervals")
	}
	blobs := publicationBlobs(t, image, fixture, pubs, frozen)
	run := finalizedDeployment{image, fixture, deployment, pubs, want}
	// Never give the unsigned workspace the signed record directory.
	native := t.TempDir()
	for h := uint64(1); h <= want.H; h++ {
		name := strconv.FormatUint(h, 10) + ".history.json"
		raw, err := os.ReadFile(filepath.Join(history, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		check(err)
		check(os.WriteFile(filepath.Join(native, name), raw, 0600))
	}
	var report bytes.Buffer
	if pubs[0].AllowsUnsigned() != approved || pubs[1].AllowsUnsigned() != approved {
		t.Fatal("wrong program approval")
	}
	if _, err := publication.Prefix(image, pubs[1:]); err == nil {
		t.Fatal("skipped first authenticated interval")
	}
	ids := []common.Hash{frozen[0].ID, frozen[1].ID}
	if !approved {
		t.Run("unverified progress", func(t *testing.T) {
			for _, test := range []struct {
				name   string
				target []publication.Settlement
			}{{"lower target", pubs[:1]}, {"stale checkpoint", pubs}} {
				t.Run(test.name, func(t *testing.T) {
					dir := t.TempDir()
					if _, err := replay.Signed(ctx, image, dir, history, "", want.H, false, &want); err != nil {
						t.Fatal(err)
					}
					cursor := filepath.Join(dir, "genesis", "da-replay-checkpoint.json")
					var before []byte
					if len(test.target) == len(pubs) {
						data, err := json.Marshal(struct {
							AcceptedID common.Hash
							Head       protocol.Head
						}{common.Hash{1}, want})
						if err != nil {
							t.Fatal(err)
						}
						before = data
						if err := os.WriteFile(cursor, data, 0600); err != nil {
							t.Fatal(err)
						}
					}
					var out bytes.Buffer
					result := replay.Finalized(ctx, &out, image, dir, history, "", true, test.target, replay.BlobSources{})
					if result == nil || errors.Is(result, consensus.ErrSafetyHalt) || out.Len() != 0 {
						t.Fatal("invalid resume reported progress or halted", out.String(), result)
					}
					got, err := os.ReadFile(cursor)
					if (before == nil && !errors.Is(err, os.ErrNotExist)) || (before != nil && (err != nil || !bytes.Equal(got, before))) {
						t.Fatal("changed saved cursor", err)
					}
					n, err := node.OpenNode(dir, image)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = n.Close() }()
					if n.Head() != want || n.Halted() {
						t.Fatal("invalid resume changed the installed node")
					}
				})
			}
		})
		t.Run("same state different AcceptedID", func(t *testing.T) {
			run.checkStoredIdentity(t, original, func() error {
				var out bytes.Buffer
				err := replay.Finalized(t.Context(), &out, image, original, history, "", true, pubs, replay.BlobSources{})
				if out.Len() != 0 {
					t.Fatal("reported progress on conflict", out.String())
				}
				return err
			})
		})
		for _, tc := range []struct {
			name    string
			batches []common.Hash
		}{{"full", ids}, {"suffix", ids[1:]}} {
			t.Run("export conflict/"+tc.name, func(t *testing.T) {
				dir, outputs := t.TempDir(), t.TempDir()
				if _, err := replay.Signed(t.Context(), image, dir, history, "", want.H, false, &want); err != nil {
					t.Fatal(err)
				}
				opts := ExportOptions{L1Evidence: evidence, AcceptedID: target.AcceptedID,
					Blobs: filepath.Join(outputs, "export.blobs"), Transitions: filepath.Join(outputs, "export.jsonl")}
				export := func() error {
					var out bytes.Buffer
					err := ExportInputs(t.Context(), &out, store, dir, source, route, opts, tc.batches)
					files, readErr := os.ReadDir(outputs)
					if readErr != nil || len(files) != 0 || out.Len() != 0 {
						t.Fatal("export published output despite conflict", files, out.Len(), readErr, err)
					}
					return err
				}
				run.checkStoredIdentity(t, dir, export)
				// A halted node must reject even a live export before consulting the route.
				opts.L1Evidence, opts.AcceptedID = "", common.Hash{}
				if err := export(); !errors.Is(err, consensus.ErrSafetyHalt) {
					t.Fatal("ignored persisted halt", err)
				}
			})
		}
		if err := replay.Finalized(ctx, &report, image, dst, native, "", false, pubs, blobs); err == nil || !bytes.Contains(report.Bytes(), []byte("SIGNATURE_AUTH_PENDING")) {
			t.Fatal("expected native signature requirement", report.String(), err)
		}
		report.Reset()
		check(replay.Finalized(ctx, &report, image, dst, history, "", false, pubs, blobs))
		restored, err := node.OpenNode(dst, image)
		check(err)
		defer func() {
			if restored != nil {
				_ = restored.Close()
			}
		}()
		if restored.Head() != want {
			t.Fatal("signed fallback head")
		}
		if _, err := restored.Records().InstalledRecord(1); err != nil {
			t.Fatal("missing original signature", err)
		}
		t.Run("authenticated endpoint handoff", func(t *testing.T) {
			run.checkEndpointHandoff(t, restored, dst, frozen)
			if err := restored.Close(); err != nil {
				t.Fatal(err)
			}
			restored, err = node.OpenNode(dst, image)
			if err != nil || !restored.Halted() || restored.Head() != want || !restored.Recovered(pubs[0].Accepted.H, pubs[0].AcceptedID) {
				t.Fatal("lost halt, installed Head or original recovery identity on restart", err)
			}
		})
		return
	}
	t.Run("withdrawal before commit", func(t *testing.T) {
		t.Setenv("METIS_RECOVERY_APPROVAL", "")
		var report bytes.Buffer
		if err := replay.Finalized(t.Context(), &report, image, dst, native, "", false, pubs, blobs); err == nil || !bytes.Contains(report.Bytes(), []byte("approval changed")) {
			t.Fatal("stale approval", err, report.String())
		}
		if _, err := os.Lstat(filepath.Join(dst, "genesis")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("published stale generation", err)
		}
	})
	for _, resume := range []bool{false, true} {
		report.Reset()
		check(replay.Finalized(ctx, &report, image, dst, native, "", resume, pubs, blobs))
		var result struct {
			CommonHead       protocol.Head
			VerifiedThrough  uint64
			TargetAcceptedID common.Hash
			Gap              *json.RawMessage
		}
		check(json.Unmarshal(report.Bytes(), &result))
		if result.Gap != nil || result.CommonHead != want || result.TargetAcceptedID != target.AcceptedID || result.VerifiedThrough != want.H {
			t.Fatal("incomplete recovery", report.String())
		}
		verifyPreparedReuse(t, image, dst, store, owner, want, box, frozen, resume)
		if !resume {
			t.Run("duplicate delivery after publication", func(t *testing.T) {
				checkDuplicateDelivery(t, image, dst, original, want)
			})
			extra := t.TempDir()
			check(os.WriteFile(filepath.Join(extra, "2.history.json"), []byte("{}"), 0600))
			report.Reset()
			err := replay.Finalized(ctx, &report, image, dst, extra, "", true, pubs, replay.BlobSources{})
			if err == nil || !bytes.Contains(report.Bytes(), []byte(`"Height":2`)) {
				t.Fatal("unchecked overlap Witness", err, report.String())
			}
			t.Run("snapshot from recovered history", func(t *testing.T) {
				run.verifyRecoveredSnapshot(t, dst, native, blobs)
			})
		}
		// Reopening a fully verified target needs no further download.
		blobs = replay.BlobSources{}
	}
	t.Run("offline export", func(t *testing.T) {
		// Re-export without a live settlement RPC or any signed source.
		var summary bytes.Buffer
		opts := ExportOptions{L1Evidence: evidence, AcceptedID: target.AcceptedID, Blobs: filepath.Join(t.TempDir(), "export.blobs"), Transitions: filepath.Join(t.TempDir(), "export.jsonl")}
		if err := ExportInputs(t.Context(), &summary, store, dst, source, route, opts, ids); err != nil {
			t.Fatal(err)
		}
		var result struct {
			Target     da.SettlementTarget
			Post       protocol.Head
			PostOutbox protocol.OutboxCheckpoint
		}
		if err := json.Unmarshal(summary.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Target != owner || result.Post != want || result.PostOutbox != box {
			t.Fatal("offline export differs from signed settlement", result)
		}
		exported, err := os.ReadFile(opts.Blobs)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(exported, bytes.Join([][]byte{frozen[0].blob[:], frozen[1].blob[:]}, nil)) {
			t.Fatal("changed Blob order or contents")
		}
		lines, err := os.ReadFile(opts.Transitions)
		if err != nil {
			t.Fatal(err)
		}
		checkExportedTransitions(t, image, original, lines)
	})
	t.Run("withdrawal on restart", func(t *testing.T) {
		t.Setenv("METIS_RECOVERY_APPROVAL", "")
		if reopened, err := node.OpenNode(dst, image); err == nil {
			_ = reopened.Close()
			t.Fatal("reopened unsigned records under withdrawn approval")
		}
	})
	t.Run("missing proof page", func(t *testing.T) {
		db, err := pebble.New(filepath.Join(dst, "genesis", "cl"), 16, 16, "", false)
		if err != nil {
			t.Fatal(err)
		}
		it := db.NewIterator([]byte("history-evidence-part/"), nil)
		if !it.Next() {
			t.Fatal("missing stored proof")
		}
		key := bytes.Clone(it.Key())
		it.Release()
		if err := errors.Join(db.Delete(key), db.Close()); err != nil {
			t.Fatal(err)
		}
		if reopened, err := node.OpenNode(dst, image); err == nil {
			_ = reopened.Close()
			t.Fatal("missing original L1 proof accepted")
		}
	})
	t.Logf("Verified H%d/E%d %s, AcceptedID %s, Batches %s and %s", want.H, want.E, want.BlockID, target.AcceptedID, frozen[0].ID, frozen[1].ID)
}

// Derive the expected rows from an independent signed installation.
func checkExportedTransitions(t *testing.T, image *genesis.Image, original string, lines []byte) {
	t.Helper()
	signed, err := node.OpenNode(original, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = signed.Close() }()
	for h := uint64(1); h <= signed.Head().H; h++ {
		line, rest, ok := bytes.Cut(lines, []byte{'\n'})
		if !ok {
			t.Fatalf("missing transition H%d", h)
		}
		lines = rest
		var row struct {
			Replay, Witness, Header, BAL hexutil.Bytes
			Requests                     []hexutil.Bytes
			Source                       json.RawMessage
		}
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatalf("H%d: %v", h, err)
		}
		want, err := signed.History().ExportArchive(t.Context(), h)
		if err != nil {
			t.Fatal(err)
		}
		record, err := protocol.DecodeRecord(want.Record)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := record.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := protocol.MarshalSSZ(&replay)
		if err != nil || !bytes.Equal(row.Replay, raw) || !bytes.Equal(row.Witness, want.Witness) || !bytes.Equal(row.Source, want.Source) {
			t.Fatalf("H%d: replay, witness or source differs from signed history: %v", h, err)
		}
		header, requests := want.Header, want.Requests
		if want.Candidate != nil {
			header, requests = want.Candidate.Header, want.Candidate.Requests
		}
		if row.Header == nil || !bytes.Equal(row.Header, header) || !bytes.Equal(row.BAL, want.BAL) || row.Requests == nil || len(row.Requests) != len(requests) {
			t.Fatalf("H%d: wrong execution opening", h)
		}
		for i, req := range requests {
			if !bytes.Equal(row.Requests[i], req) {
				t.Fatalf("H%d: wrong execution request %d", h, i)
			}
		}
	}
	if len(lines) != 0 {
		t.Fatal("unexpected data after final transition")
	}
}

// Change the historical program at the local verifier boundary, keeping
// every state field and the Outbox identical to the verified H2 record.
func (d finalizedDeployment) alternative(t *testing.T) (checkpoint.VerifiedAccepted, common.Hash) {
	t.Helper()
	other, route := d.pubs[0].Accepted, d.route
	other.ProofConfigHash[0] ^= 1
	id := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), route.Network[:], route.Instance[:], other.RecordABI())
	if err := other.CheckID(route, id); err != nil || id == d.pubs[0].AcceptedID {
		t.Fatal("invalid prior identity", err)
	}
	return other, id
}

// Model the durable identity left by a previous rotation.
func (d finalizedDeployment) checkStoredIdentity(t *testing.T, dir string, operation func() error) {
	t.Helper()
	image, want := d.image, d.head
	other, id := d.alternative(t)
	path := filepath.Join(dir, "genesis", "cl")
	db, err := pebble.New(path, 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	key := append([]byte("metis/state-accepted/"), storage.CommitKey(other.H)...)
	if err := errors.Join(db.Put(key, id[:]), db.Close()); err != nil {
		t.Fatal(err)
	}
	if err := operation(); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal("missed identity conflict", err)
	}
	n, err := node.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	_, match, err := n.History().MatchAnchor(other.StateAnchor)
	if err != nil || match != node.AnchorMatched || n.Head() != want || !n.Halted() {
		t.Fatal("expected same anchor and halted original head", err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	d.checkConflictEvidence(t, dir, id)
}

func (d finalizedDeployment) checkEndpointHandoff(t *testing.T, restored *node.Node, dst string, frozen []frozenRange) {
	t.Helper()
	ctx := t.Context()
	reg, err := jsonfile.Read[struct{ ID common.Hash }](filepath.Join(d.root, "window", "settlement-next.json"))
	if err != nil {
		t.Fatal(err)
	}
	opening, err := publication.ReadNativeOpening(filepath.Join(d.root, "accepted-finality"), d.pubs[0].AcceptedID, reg.ID)
	if err != nil {
		t.Fatal(err)
	}
	record := func(a checkpoint.VerifiedAccepted, id common.Hash) protocol.FinalizedRange {
		return protocol.FinalizedRange{ID: id, Head: a.BlockAnchor, Outbox: &a.Outbox, ProofConfigHash: a.ProofConfigHash, BatchCommitment: a.BatchCommitment, RegisteredID: reg.ID, HistoryVersion: opening.Registration.HistoryVersion}
	}
	other, alt := d.alternative(t)
	first := record(other, alt)
	last := record(d.pubs[1].Accepted, d.pubs[1].AcceptedID)
	facts := protocol.SettlementFacts{Network: d.route.Network, Genesis: d.image.Commitments.GenesisBlockID, Instance: d.route.Instance, Finalized: &last.Head, FinalizedID: last.ID, FinalizedRecords: []protocol.FinalizedRange{first, last}}
	if !restored.Recovered(first.Head.H, d.pubs[0].AcceptedID) || restored.Recovered(1, d.pubs[0].AcceptedID) {
		t.Fatal("wrong recovered endpoint")
	}
	foreign := facts
	foreign.Instance[0] ^= 1
	if err := restored.PublishSettlement(foreign); err == nil || restored.Halted() {
		t.Fatal("incorrect cross-deployment handling", err)
	}
	cursor := filepath.Join(dst, "genesis", "da-replay-checkpoint.json")
	before, err := os.ReadFile(cursor)
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.PublishSettlement(facts); !errors.Is(err, consensus.ErrSafetyHalt) || !restored.Halted() || restored.Head() != d.head {
		t.Fatal("H5 hid an H2 conflict after offline recovery", err)
	}
	if got, err := os.ReadFile(cursor); err != nil || !bytes.Equal(got, before) {
		t.Fatal("changed checkpoint on halt", err)
	}
	if v, err := restored.History().SettlementView(); err != nil || v.FinalizedID == last.ID {
		t.Fatal("published the conflicting view", err)
	}

	for _, mode := range []string{"mounted", "missing manifest", "attached certificate"} {
		t.Run(mode, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			history := filepath.Join(d.root, "history")
			_, err := replay.Signed(ctx, d.image, dir, history, "", d.head.H, false, &d.head)
			check(err)
			coord := &node.Coordinator{}
			n, err := coord.Open(ctx, dir, d.image)
			check(err)
			defer func() {
				if n != nil {
					_ = n.Close()
				}
			}()
			check(n.PublishSettlement(facts))
			var result error
			if mode == "attached certificate" {
				coord.VerifyFinality = func(_ *publication.NativeOpening, img *genesis.Image, instance common.Hash, f protocol.FinalizedRange, m da.BatchManifest) (bool, error) {
					if img != d.image || instance != d.route.Instance || !reflect.DeepEqual(f, first) || m != d.pubs[0].Batches[0].Manifest {
						return false, errors.New("wrong local certificate")
					}
					return false, nil
				}
				attach, err := n.PrepareFinalizedHistory(ctx, da.SettledManifests{d.pubs[0].Batches[0].Manifest})
				check(err)
				check(attach())
				check(n.Close())
				n, err = coord.Open(ctx, dir, d.image)
				check(err)
				_, result = n.CheckRecoveryEndpoints(d.pubs)
			} else {
				mount := t.TempDir()
				check(os.Symlink(filepath.Join(d.root, "publication-evidence-next"), filepath.Join(mount, "finality")))
				check(os.Symlink(history, filepath.Join(mount, "history")))
				if mode == "mounted" {
					for _, b := range frozen {
						raw, err := b.Manifest.ABIEncode()
						check(err)
						manifest := filepath.Join(mount, dastore.ManifestKey(d.route.Network, b.ID))
						blob := filepath.Join(mount, dastore.BlobKey(d.route.Network, b.ID, 0))
						check(os.MkdirAll(filepath.Dir(blob), 0700))
						check(os.WriteFile(manifest, raw, 0600))
						check(os.WriteFile(blob, b.blob[:], 0600))
					}
				}
				_, result = recoveryarchive.Verify(ctx, d.image, filepath.Join(d.root, "route.json"), mount, last, n)
			}
			if !errors.Is(result, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != d.head {
				t.Fatal("missed H2 identity conflict", result)
			}
			check(n.Close())
			n, err = coord.Open(ctx, dir, d.image)
			check(err)
			if !n.Halted() || n.Head() != d.head {
				t.Fatal("lost halt or installed head on restart")
			}
			check(n.Close())
			n = nil
			d.checkConflictEvidence(t, dir, alt)
		})
	}
}

func (d finalizedDeployment) checkConflictEvidence(t *testing.T, dir string, prior common.Hash) {
	t.Helper()
	db, err := pebble.New(filepath.Join(dir, "genesis", "cl"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := storage.ReadConflictEvidence(db)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Prior       struct{ ID common.Hash }
		Publication struct{ AcceptedID common.Hash }
		Proof       json.RawMessage
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	proof, err := d.pubs[0].FinalizedEvidence()
	if err != nil || proof == nil {
		t.Fatal("missing reference proof", err)
	}
	want, err := json.Marshal(proof)
	if err != nil || saved.Prior.ID != prior || saved.Publication.AcceptedID != d.pubs[0].AcceptedID || !bytes.Equal(saved.Proof, want) {
		t.Fatal("lost conflicting IDs or original publication proof", err)
	}
}

func checkDuplicateDelivery(t *testing.T, image *genesis.Image, dir, original string, want protocol.Head) {
	t.Helper()
	src, err := node.OpenNode(original, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	dst, err := node.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dst.Close() }()
	for h := uint64(1); h <= want.H; h++ {
		header, err := src.Records().SignedHeaderAt(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := dst.CheckInstalledHeader(header); err != nil {
			t.Fatal(h, err)
		}
		raw, err := src.Records().InstalledRecord(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := dst.Import(t.Context(), raw); err != nil || dst.Head() != want || dst.Halted() {
			t.Fatal("duplicate changed unsigned generation", h, err)
		}
		if _, err := dst.Records().InstalledRecord(h); !errors.Is(err, chainview.ErrSignedRecordUnavailable) {
			t.Fatal("duplicate installed signatures", h, err)
		}
	}
}

type frozenRange struct {
	da.Prepared
	blob       kzg4844.Blob
	signatures map[uint64][]byte
}

func freezeSignedRanges(t *testing.T, signed *node.Node, image *genesis.Image, dir string, target da.SettlementTarget) []frozenRange {
	t.Helper()
	a, err := da.OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	}()
	installed := signed.Records()
	load := func(_ context.Context, h uint64) ([]byte, error) { return installed.InstalledRecord(h) }
	var frozen []frozenRange
	parent := installed.GenesisHead()
	for _, end := range []uint64{2, 5} {
		policy := da.CollectionPolicy{Through: end, Compress: true, MaxWait: time.Minute}
		p, err := a.Collect(t.Context(), parent, target, image.Schedule, policy, load)
		if err != nil || p.Manifest.EndHeight != end || p.Manifest.BlobCount() != 1 || p.PreparedAt.IsZero() {
			t.Fatal("unexpected frozen range", p, err)
		}
		blob, err := a.Blob(p.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		inputs := make(map[uint64][]byte)
		for h := parent.H + 1; h <= end; h++ {
			inputs[h], err = a.PreparedInput(p.ID, h, da.SignatureInput)
			if err != nil || len(inputs[h]) == 0 {
				t.Fatal("missing original signature", h, err)
			}
		}
		frozen = append(frozen, frozenRange{p, blob, inputs})
		parent, err = installed.InstalledHeadAt(end)
		if err != nil {
			t.Fatal(err)
		}
	}
	return frozen
}

func publicationBlobs(t *testing.T, image *genesis.Image, fixture string, pubs []publication.Settlement, frozen []frozenRange) replay.BlobSources {
	t.Helper()
	responses := map[string][]hexutil.Bytes{}
	authority := image.SourceAuthority()
	for i, name := range []string{"first", "next"} {
		if len(pubs[i].Batches) != 1 {
			t.Fatal("expected one Batch per interval")
		}
		batch := pubs[i].Batches[0]
		b := &frozen[i]
		raw, err := os.ReadFile(filepath.Join(fixture, name+".blobs"))
		if err != nil || !bytes.Equal(raw, b.blob[:]) || b.ID != batch.BatchID || b.Manifest != batch.Manifest || !reflect.DeepEqual(b.BlobVersionedHashes, batch.BlobVersionedHashes) {
			t.Fatal("signed freeze differs from archived publication", name, b.ID, batch.BatchID, err)
		}
		location := batch.BeaconBlobs[0][0]
		slot := (location.Timestamp - authority.BeaconGenesis.Time) / authority.SlotSeconds
		path := "/eth/v1/beacon/blobs/" + strconv.FormatUint(slot, 10)
		data := responses[path]
		for len(data) <= location.Index {
			data = append(data, nil)
		}
		data[location.Index] = raw
		responses[path] = data
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string][]hexutil.Bytes{"data": data})
	}))
	t.Cleanup(server.Close)
	return replay.BlobSources{Beacon: []l1source.Reference{{BeaconURL: server.URL}}}
}

// Derive an H2 seed on every run from the unsigned node and the original
// Registry opening. This also covers a deployment with no saved snapshot.
func (d finalizedDeployment) verifyRecoveredSnapshot(t *testing.T, dst, native string, blobs replay.BlobSources) {
	t.Helper()
	image, fixture, route, pubs, want := d.image, d.root, d.route, d.pubs, d.head
	registered, err := jsonfile.Read[struct{ ID common.Hash }](filepath.Join(fixture, "window", "settlement-next.json"))
	if err != nil {
		t.Fatal(err)
	}
	opening, err := publication.ReadNativeOpening(filepath.Join(fixture, "accepted-finality"), pubs[0].AcceptedID, registered.ID)
	if err != nil {
		t.Fatal(err)
	}
	trust := chainsnapshot.Trust{Route: route, RegisteredID: opening.RegisteredID, AcceptedID: opening.AcceptedID, HistoryVersion: opening.Registration.HistoryVersion}
	source, err := node.OpenNode(dst, image)
	if err != nil {
		t.Fatal(err)
	}
	job, err := source.History().PrepareStateRotation(t.Context(), trust, opening.Registration, opening.Target)
	if err != nil {
		t.Fatal("replay the recovered suffix for rotation", err)
	}
	if err := job.Close(); err != nil {
		t.Fatal(err)
	}
	snap, err := source.History().ExportSnapshot(t.Context(), trust, opening.Registration, opening.Target)
	if err := errors.Join(err, source.Close()); err != nil {
		t.Fatal(err)
	}
	base, seed := t.TempDir(), t.TempDir()
	if err := node.InstallSnapshot(base, image, snap, trust); err != nil {
		t.Fatal(err)
	}
	var report bytes.Buffer
	if err := replay.Finalized(t.Context(), &report, image, seed, native, base, false, pubs, blobs); err != nil {
		t.Fatal(err, report.String())
	}
	reopened, err := node.OpenNode(seed, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if reopened.Head() != want || reopened.Records().FirstRecord() != 3 || !reopened.Recovered(5, pubs[1].AcceptedID) {
		t.Fatal("snapshot suffix", report.String())
	}
}

func verifyPreparedReuse(t *testing.T, image *genesis.Image, dst, store string, owner da.SettlementTarget, want protocol.Head, box protocol.OutboxCheckpoint, frozen []frozenRange, resume bool) {
	t.Helper()
	recovered, err := node.OpenNode(dst, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := recovered.Close(); err != nil {
			t.Error(err)
		}
	}()
	got, err := recovered.InstalledOutbox(recovered.Head())
	if err != nil || recovered.Head() != want || got != box || recovered.Halted() {
		t.Fatal("restored Head or Outbox differs", err)
	}
	records := recovered.Records()
	for h := uint64(1); h <= want.H; h++ {
		if _, err := records.InstalledRecord(h); !errors.Is(err, chainview.ErrSignedRecordUnavailable) {
			t.Fatal("expected unsigned source", h, err)
		}
	}
	a, err := da.OpenArchive(store, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	}()
	second, online := owner, owner
	second.Instance[0] ^= 1
	online.Instance[0] ^= 2
	targets := []da.SettlementTarget{owner, second, online}
	if resume {
		// Check custody before any new selection can repair a lost link.
		checkTargetCoverage(t, a, image, records, targets, want)
	}
	collectRecoveredHeaders(t, recovered, image, a, online, frozen)
	policy := da.CollectionPolicy{Through: want.H, MaxWait: time.Minute, ReadInstalled: func(_ context.Context, h uint64) ([]byte, error) {
		t.Fatalf("reuse requested a signed record at H%d", h)
		return nil, nil
	}}
	for i := range frozen {
		b := &frozen[i]
		var out bytes.Buffer
		err = buildRange(t.Context(), &out, a, image.Schedule, b.Parent, second, policy, records.InstalledHeadAt, true)
		if err != nil {
			t.Fatal(err)
		}
		var selected da.Prepared
		if err = json.Unmarshal(out.Bytes(), &selected); err != nil || !reflect.DeepEqual(selected, b.Prepared) {
			t.Fatal("changed frozen task", b.ID, err)
		}
		if blob, err := a.Blob(b.ID, 0); err != nil || blob != b.blob {
			t.Fatal("changed Blob", b.ID, err)
		}
		for h, signature := range b.signatures {
			if raw, err := a.PreparedInput(b.ID, h, da.SignatureInput); err != nil || !bytes.Equal(raw, signature) {
				t.Fatal("changed signing material", h, err)
			}
		}
	}
	checkTargetCoverage(t, a, image, records, targets, want)
}

func checkTargetCoverage(t *testing.T, a *da.Archive, image *genesis.Image, records chainview.Records, targets []da.SettlementTarget, want protocol.Head) {
	t.Helper()
	for _, target := range targets {
		end, err := a.CoveredHead(records.GenesisHead(), target, image.Schedule, records.InstalledHeadAt)
		if err != nil || end != want {
			t.Fatal("lost target selection", target, err)
		}
	}
}

// Exercise the online Builder against the reopened CL and EL stores. The
// fixture offers only installed headers, never a substitute signing sidecar.
func collectRecoveredHeaders(t *testing.T, n *node.Node, image *genesis.Image, a *da.Archive, target da.SettlementTarget, frozen []frozenRange) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /committed/{height}", func(w http.ResponseWriter, r *http.Request) {
		h, err := strconv.ParseUint(r.PathValue("height"), 10, 64)
		if err != nil || r.URL.Query().Get("form") != "header" {
			t.Errorf("unexpected request for signed history: %s", r.URL)
			w.WriteHeader(http.StatusGone)
			return
		}
		head, err := n.Records().InstalledHeadAt(h)
		if err != nil {
			t.Error(err)
			http.NotFound(w, r)
			return
		}
		result, err := n.InstalledResultHeader(h)
		if err != nil {
			t.Error(err)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(struct {
			Head            protocol.Head
			ResultHeader    protocol.ResultHeader
			ExecutionHeader *types.Header
		}{head, result, n.GetHeaderByHash(head.ExecutionHash)})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	src := commitSource{url: server.URL, schedule: image.Schedule}
	accepted := n.Records().GenesisHead()
	route := func(context.Context) (da.SettlementTarget, protocol.Head, error) { return target, accepted, nil }
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for _, b := range frozen {
		if err := collectWhileCurrent(ctx, a, src, time.Minute, b.Parent, target, accepted, route); err != nil {
			t.Fatal(err)
		}
	}
}
