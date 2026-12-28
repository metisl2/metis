package noderun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/replay/settled"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/internal/testsettlement"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

// The same synthetic committee attests Genesis, the native chain, Ethereum
// publication finality and a conflicting observation. Reopen the whole prefix
// under that test checkpoint without changing any installed L2 commitments.
func conflictingHistoryFixture(t *testing.T) string {
	t.Helper()
	src := os.Getenv("METIS_RETENTION_FIXTURE")
	if src == "" {
		t.Skip("requires the archived two-range settlement fixture")
	}
	dir := t.TempDir()
	for _, sub := range []string{"source", "history", "publication-evidence-next", "accepted-finality", "window"} {
		if err := os.CopyFS(filepath.Join(dir, sub), os.DirFS(filepath.Join(src, sub))); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"first.blobs", "next.blobs", "next.verified-publication.json", "route.json"} {
		raw, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "node", "../../spec/testvectors/scripts/replay-finality.mjs", dir)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var changes map[string]json.RawMessage
	if err = json.Unmarshal(out, &changes); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for name, raw := range changes {
		if err := root.WriteFile(name, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// Register a live route so the test observes the host's cached authority
// independently of the node's persisted halt.
func reserveValidatorRoute(t *testing.T, s *service, fixture string) peer.ID {
	t.Helper()
	validator := serviceAtGenesis(t, filepath.Join(fixture, "source"), "")
	openWitnessValidator(t, validator)
	remote := validator.host
	route, err := s.node.RouteAuthority().Sign(t.Context(), validator.signer, protocol.ValidatorRoute(), []byte(remote.ID()), wallClock{}.Now())
	if err != nil {
		t.Fatal(err)
	}
	gateway := peer.AddrInfo{ID: s.host.ID(), Addrs: s.host.Addrs()}
	if err := (p2p.Reservations{}).Ensure(t.Context(), remote, gateway, route); err != nil || !s.host.AllowReserve(remote.ID(), nil) {
		t.Fatal("validator route unavailable before archive replay", err)
	}
	return remote.ID()
}

var archiveMaintenancePasses = []struct {
	name string
	run  func(*service, context.Context, bool) (bool, error)
}{
	{"History", (*service).maintainHistoryWitness},
	{"signatures", (*service).maintainSignatures},
}

// The development verifier accepted a different consensus root at H3 with
// the original BlockID. H5 matches the signed chain. A node that has learned
// only H5 first encounters the H3 contradiction in the archive prefix.
func TestArchiveSettlementConflict(t *testing.T) {
	fixture := t.TempDir()
	testarchive.Extract(t, "testdata/settlement-conflict.tar.gz", fixture)
	t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(fixture, "history-approval.json"))
	evidence := filepath.Join(fixture, "publication-evidence-next")
	index, err := jsonfile.Read[publication.Index](filepath.Join(evidence, "publications.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range archiveMaintenancePasses {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := serviceAtGenesis(t, filepath.Join(fixture, "source"), "")
			s.retention.Mode = HistoryFull
			s.retention.SettlementRoute = filepath.Join(fixture, "route.json")
			s.retention.SignatureHistory, s.retention.HistoryWitness = 2, 2
			sets, err := publication.VerifyFinalized(ctx, s.image, s.retention.SettlementRoute, evidence, 5, index.AcceptedID, publication.ExactEndpoint)
			if err != nil || len(sets) != 2 || sets[0].Accepted.H != 3 {
				t.Fatal("expected finalized H3 and H5", err)
			}
			history := filepath.Join(fixture, "history")
			if err := s.bootstrap(ctx, history, 5); err != nil {
				t.Fatal(err)
			}
			h3, err := s.node.Records().InstalledHeadAt(3)
			if err != nil || h3.BlockID != sets[0].Accepted.BlockID || h3.ConsensusRoot == sets[0].Accepted.ConsensusRoot || s.node.Head().BlockAnchor() != sets[1].Accepted.BlockAnchor {
				t.Fatal("expected a conflicting intermediate root only", err)
			}
			produceRotationTail(t, s.node, func(uint64, []byte) {})
			facts := historyWitnessFacts(t, fixture, sets)
			facts.FinalizedRecords = facts.FinalizedRecords[1:]
			if err := s.node.PublishSettlement(facts); err != nil {
				t.Fatal(err)
			}
			openWitnessValidator(t, s)
			s.retention.SignatureArchives = testsettlement.ArchivePair(t, fixture, sets)
			for _, mount := range s.retention.SignatureArchives {
				for _, sub := range []string{"history", "native"} {
					if err := os.CopyFS(filepath.Join(mount.Root, sub), os.DirFS(history)); err != nil {
						t.Fatal(err)
					}
				}
			}
			before := s.node.Head()
			route := reserveValidatorRoute(t, s, fixture)
			batch := sets[0].Batches[0]
			blob := filepath.Join(s.retention.SignatureArchives[0].Root, dastore.BlobKey(batch.Manifest.NetworkInstanceID, batch.BatchID, 0))
			if err := os.Rename(blob, blob+".offline"); err != nil {
				t.Fatal(err)
			}
			if changed, err := tc.run(s, ctx, true); changed || !errors.Is(err, os.ErrNotExist) || errors.Is(err, consensus.ErrSafetyHalt) || s.node.Halted() || !s.host.AllowReserve(route, nil) {
				t.Fatal("missing Blob affected live duties", err)
			}
			if err := os.Rename(blob+".offline", blob); err != nil {
				t.Fatal(err)
			}
			changed, err := tc.run(s, ctx, true)
			conflict, ok := errors.AsType[*settled.Conflict](err)
			if changed || s.node.Head() != before || !ok || conflict.Height != 3 {
				t.Fatal("expected H3 conflict without advancing maintenance", err)
			}
			raw := restartAfterHalt(t, s, before, route, err)
			var saved struct {
				Conflict    settled.Conflict
				Publication publication.Settlement
			}
			if err := json.Unmarshal(raw, &saved); err != nil || saved.Conflict.Height != 3 || saved.Conflict.InstalledHead == nil || *saved.Conflict.InstalledHead != h3 ||
				saved.Publication.AcceptedID != sets[0].AcceptedID || saved.Publication.Accepted != sets[0].Accepted {
				t.Fatal("lost H3 replay or conflicting settlement on restart", err)
			}
		})
	}
}

func TestRecoveredFinalityHalt(t *testing.T) {
	fixture := conflictingHistoryFixture(t)
	t.Run("DA mounts", func(t *testing.T) {
		t.Setenv("METIS_RECOVERY_APPROVAL", nativeHistoryApproval(t, os.Getenv("METIS_RECOVERY_APPROVAL")))
		for _, tc := range archiveMaintenancePasses {
			for mount := range 2 {
				t.Run(fmt.Sprintf("%s/%d", tc.name, mount), func(t *testing.T) {
					s, _ := validatorWithHistory(t, fixture)
					s.retention.SignatureHistory = 3
					before := s.node.Head()
					registered := reserveValidatorRoute(t, s, fixture)
					for _, a := range s.retention.SignatureArchives {
						if err := os.CopyFS(filepath.Join(a.Root, "history"), os.DirFS(filepath.Join(fixture, "history"))); err != nil {
							t.Fatal(err)
						}
					}
					// The isolated restore installs H1 before seeing a second
					// Beacon root for H1's finalized slot in the H2 proof.
					path := filepath.Join(s.retention.SignatureArchives[mount].Root, "history", "2.history.json")
					fork := fixtureHistory(t, fixture, "1.conflict.json")
					bad := fork
					bad.Evidence.Light.Data.Finalized.Beacon.ProposerIndex++
					writeHistoryProof(t, path, bad)
					if changed, err := tc.run(s, t.Context(), true); changed || err == nil || errors.Is(err, consensus.ErrSafetyHalt) || s.node.Halted() || !s.host.AllowReserve(registered, nil) {
						t.Fatal("unauthenticated proof affected live duties", err)
					}
					writeHistoryProof(t, path, fork)
					changed, err := tc.run(s, t.Context(), true)
					if changed || s.node.Head() != before {
						t.Fatal("conflict advanced maintenance or changed the installed head", err)
					}
					checkSourceHalt(t, s, before, registered, fork, err)
				})
			}
		}
	})
	for _, tc := range []struct {
		name   string
		height uint64
		entry  string
	}{
		{"offline candidate", 2, "stage"}, {"released publication", 1, "stage"},
		{"signed retry", 2, "replay"}, {"supplement", 2, "restore"},
		{"supplement without ancestry", 2, "incomplete"},
		{"older supplement", 2, "older"},
		{"Validator publication", 1, "publish"},
		{"native Archive audit", 1, "audit"},
		{"proven Archive audit", 1, "proven"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var s *service
			if tc.height == 2 {
				s, _, _ = recoveredSigningPrefix(t, fixture)
			} else {
				s, _ = validatorWithHistory(t, fixture)
				if changed, err := s.maintainHistoryWitness(ctx, true); err != nil || !changed {
					t.Fatal("release", err)
				}
				if p, err := s.node.HistoryProgress(); err != nil || p.Through != 2 || p.Released == 0 {
					t.Fatal("missing release", p, err)
				}
			}
			if present, err := s.node.HasNativeSource(tc.height); err != nil || present {
				t.Fatal("unexpected native coverage", err)
			}
			before := s.node.Head()
			observed := tc.height
			if tc.entry == "older" {
				observed = 0 // Genesis predates the original H2 parent.
			}
			control := fixtureHistory(t, fixture, fmt.Sprintf("%d.history.json", observed))
			fork := fixtureHistory(t, fixture, fmt.Sprintf("%d.conflict.json", observed))
			authority := s.image.SourceAuthority()
			known, err := l1source.Authenticate(authority, control.Evidence)
			if err != nil {
				t.Fatal(err)
			}
			other, err := l1source.Authenticate(authority, fork.Evidence)
			if err != nil || known.BeaconSlot != other.BeaconSlot || known.Finality == other.Finality || known.Execution != other.Execution {
				t.Fatal("expected two attested Beacon roots at one slot", err)
			}
			if ok, err := s.node.PublishedL1Coverage(known); !ok || err != nil {
				t.Fatal("lost endpoint", err)
			}
			// Incomplete ancestry cannot hide an independently authenticated
			// contradiction. The read-only view reports it to the coordinator.
			record, err := s.node.Records().InstalledNativeReplay(tc.height)
			if err != nil {
				t.Fatal(err)
			}
			cursor, err := s.node.History().ArchiveCursorAt(ctx, record.Public().Body().BuildContext().Parent.H)
			if err != nil {
				t.Fatal(err)
			}
			incomplete := fork
			incomplete.Beacon = nil
			raw, err := json.Marshal(incomplete)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.node.History().CheckReplayBundle(ctx, cursor, &record, storage.ReplayBundle{Source: raw}); !errors.Is(err, l1source.ErrFinalityConflict) || s.node.Halted() {
				t.Fatal("download misclassified a contradictory endpoint", err)
			}
			if _, err := matchEvidenceBundle(ctx, s.node.History(), storage.ReplayBundle{Witness: []byte{1}, Source: raw}, &record, cursor); !errors.Is(err, l1source.ErrFinalityConflict) {
				t.Fatal("download discarded authenticated conflict evidence")
			}
			bad := fork
			bad.Evidence.Light.Data.Finalized.Beacon.ProposerIndex++
			if err := s.node.StageHistory(&bad); err == nil || s.node.Halted() {
				t.Fatal("unauthenticated observation", err)
			}
			var registered peer.ID
			switch tc.entry {
			case "stage":
				err = s.node.StageHistory(&fork)
			case "replay":
				err = s.node.StageReplayHistory(&fork, new(record.Public()))
			case "publish", "audit":
				registered = reserveValidatorRoute(t, s, fixture)
				path := filepath.Join(s.retention.SignatureArchives[0].Root, "native", "1.history.json")
				// The second mount remains valid. Failover is only safe when
				// the first proof has not established a contradiction.
				writeHistoryProof(t, path, bad)
				alternate, readErr := os.ReadFile(filepath.Join(s.retention.SignatureArchives[1].Root, "native", "1.history.json"))
				if readErr != nil {
					t.Fatal(readErr)
				}
				signed, readErr := s.node.Records().InstalledRecord(1)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if msg, err := s.historyPublication(ctx, 1); err != nil || !bytes.Equal(msg.Replay.Source, alternate) ||
					!bytes.Equal(msg.Replay.Record, signed) || s.node.Halted() || !s.host.AllowReserve(registered, nil) {
					t.Fatal("did not publish the retained record with the second mount's proof", err)
				}
				if msg, err := s.historyPublication(ctx, before.H); err != nil || len(msg.Replay.Record) == 0 || len(msg.Route.Signature) == 0 {
					t.Fatal("missing local publication before halt", err)
				}
				writeHistoryProof(t, path, fork)
				if tc.entry == "publish" {
					var msg p2p.ReplayPublication
					msg, err = s.historyPublication(ctx, 1)
					if len(msg.Replay.Record) != 0 || len(msg.Replay.Source) != 0 || len(msg.Route.Signature) != 0 {
						t.Fatal("published after an authenticated contradiction")
					}
				} else {
					var changed bool
					changed, err = s.maintainHistoryWitness(ctx, true)
					if changed {
						t.Fatal("advanced History during failed audit")
					}
				}
				// Another Gateway may need only the locally retained suffix.
				if msg, retryErr := s.historyPublication(ctx, before.H); !errors.Is(retryErr, consensus.ErrSafetyHalt) || len(msg.Replay.Record) != 0 || len(msg.Route.Signature) != 0 {
					t.Fatal("signed a local publication after halt", retryErr)
				}
			case "proven":
				registered = reserveValidatorRoute(t, s, fixture)
				fork = incomplete
				err = s.withWriter(func(chainWriter) error {
					_, err := s.replayInstalledWitness(ctx, s.node.GenesisArchiveCursor(), &record, storage.ReplayBundle{Source: raw}, nil)
					return err
				})
			case "restore", "incomplete", "older":
				if tc.entry == "older" {
					if err := s.node.RestoreHistoryCoverage(tc.height, &control); !errors.Is(err, l1source.ErrNotSuccessor) || s.node.Halted() {
						t.Fatal("consistent older endpoint", err)
					}
				}
				if tc.entry == "incomplete" {
					fork = incomplete
				}
				err = s.node.RestoreHistoryCoverage(tc.height, &fork)
			}
			checkSourceHalt(t, s, before, registered, fork, err)
		})
	}
}

func writeHistoryProof(t *testing.T, path string, proof l1source.History) {
	t.Helper()
	data, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func checkSourceHalt(t *testing.T, s *service, before protocol.Head, registered peer.ID, fork l1source.History, cause error) {
	t.Helper()
	want, err := json.Marshal(fork)
	if err != nil {
		t.Fatal(err)
	}
	checkArchiveHalt(t, s, before, registered, want, cause)
}

func checkArchiveHalt(t *testing.T, s *service, before protocol.Head, registered peer.ID, want []byte, cause error) {
	t.Helper()
	if saved := restartAfterHalt(t, s, before, registered, cause); !bytes.Equal(saved, want) {
		t.Fatal("wrong durable conflict evidence")
	}
}

func restartAfterHalt(t *testing.T, s *service, before protocol.Head, registered peer.ID, cause error) []byte {
	t.Helper()
	if !errors.Is(cause, consensus.ErrSafetyHalt) || !s.node.Halted() {
		t.Fatalf("authenticated contradiction: halted=%t, err=%v", s.node.Halted(), cause)
	}
	if registered != "" && s.host.AllowReserve(registered, nil) {
		t.Fatal("host kept the validator route after a conflict")
	}
	if err := s.node.Close(); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNodeContext(t.Context(), s.dataDir, s.image)
	if err != nil {
		t.Fatal(err)
	}
	if !n.Halted() || n.Head() != before {
		_ = n.Close()
		t.Fatal("halt or installed head changed on restart")
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := pebble.New(filepath.Join(s.dataDir, "genesis", "cl"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := storage.ReadConflictEvidence(db)
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	return saved
}

func TestValidatorArchiveSignedConflict(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	for _, action := range []string{"publication", "audit"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			s, _ := validatorWithHistory(t, fixture)
			if changed, err := s.maintainHistoryWitness(ctx, true); err != nil || !changed {
				t.Fatal("release", err)
			}
			before := s.node.Head()
			registered := reserveValidatorRoute(t, s, fixture)
			path := filepath.Join(s.retention.SignatureArchives[0].Root, "native", "1.ssz")
			original, err := s.node.Records().InstalledRecord(1)
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(original)
			if err != nil {
				t.Fatal(err)
			}
			check := func() error {
				t.Helper()
				digest, err := protocol.SigningDigest(protocol.ResultSigning, &r.Header)
				if err != nil {
					t.Fatal(err)
				}
				r.Signature = alternateValidatorSignature(t, digest)
				raw, err := protocol.MarshalSSZ(r)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
				if action == "audit" {
					_, err = s.maintainHistoryWitness(ctx, true)
					return err
				}
				msg, err := s.historyPublication(ctx, 1)
				if err == nil && !bytes.Equal(msg.Replay.Record, original) {
					t.Fatal("served a different signed representation")
				}
				if err != nil && (len(msg.Replay.Record) != 0 || len(msg.Route.Signature) != 0) {
					t.Fatal("returned publication materials after a conflict")
				}
				return err
			}
			// A different signature on the same header can neither stop the
			// Validator nor replace its own retained representation.
			if err := check(); (err != nil) != (action == "audit") || s.node.Halted() {
				t.Fatal("alternate signature on the same header", err)
			}
			if action == "publication" {
				if err := os.Remove(filepath.Join(filepath.Dir(path), "1.history.json")); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Truncate(filepath.Join(filepath.Dir(path), "1.witness.rlp"), 0); err != nil {
				t.Fatal(err)
			}
			r.Header.ConsensusRoot[0] ^= 1
			err = check()
			want, encodeErr := protocol.MarshalSSZ(&protocol.SignedHeader{Header: r.Header, Signature: r.Signature})
			if encodeErr != nil {
				t.Fatal(encodeErr)
			}
			checkArchiveHalt(t, s, before, registered, want, err)
		})
	}
}

func recordHighest(highest *atomic.Uint64, h uint64) {
	for seen := highest.Load(); h > seen; seen = highest.Load() {
		if highest.CompareAndSwap(seen, h) {
			return
		}
	}
}

var rangePaths = [...]struct {
	name     string
	download bool
}{
	{"download", true},
	{"installer", false},
}

func TestArchiveFinalityHalt(t *testing.T) {
	ctx := t.Context()
	fixture := conflictingHistoryFixture(t)
	source := filepath.Join(fixture, "source")
	archive, batches := historyWitnessService(t, fixture, 5)
	archive.retention.Mode = HistoryArchive
	if err := archive.maintainRecoverySnapshots(ctx); err != nil {
		t.Fatal(err)
	}
	route, err := jsonfile.Read[checkpoint.AcceptedRoute](archive.retention.SettlementRoute)
	if err != nil {
		t.Fatal(err)
	}
	facts := historyWitnessFacts(t, fixture, batches)
	trust := func(i int) snapshot.Trust {
		r := facts.FinalizedRecords[i]
		return snapshot.Trust{Route: route, RegisteredID: r.RegisteredID, AcceptedID: r.ID, HistoryVersion: r.HistoryVersion}
	}
	t.Run("state rotation", func(t *testing.T) {
		full := serviceAtGenesis(t, source, "")
		full.role, full.retention.Mode = GatewayRole, HistoryFull
		if err := full.bootstrap(ctx, filepath.Join(fixture, "history"), 5); err != nil {
			t.Fatal(err)
		}
		before := full.node.Head()
		registered := reserveValidatorRoute(t, full, fixture)
		fork := fixtureHistory(t, fixture, "2.conflict.json")
		raw, err := json.Marshal(fork)
		if err != nil {
			t.Fatal(err)
		}
		archive.host.ServeRecoverySnapshots(archive.readRecoverySnapshot)
		archive.host.ServeHistory(func(h uint64) (storage.ReplayBundle, error) {
			b, err := archive.node.ExportBundle(h)
			if h == 4 {
				b.Source = raw
			}
			return b, err
		})
		if err := full.host.Connect(ctx, peer.AddrInfo{ID: archive.host.ID(), Addrs: archive.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
		// Rebuild H3-H5 in a disposable node from the authenticated H2.
		// H4 must halt the live Gateway even after the workspace is deleted.
		_, err = full.recoverArchiveRange(ctx, archive.host.ID(), trust(0), true, before)
		checkSourceHalt(t, full, before, registered, fork, err)
	})
	importSnapshot := func(t *testing.T, target snapshot.Trust) *service {
		t.Helper()
		snap, err := jsonfile.Read[snapshot.Snapshot](archive.recoverySnapshotPath(target.AcceptedID, target.RegisteredID))
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := node.InstallSnapshot(dir, archive.image, &snap, target); err != nil {
			t.Fatal(err)
		}
		return serviceAtDataDir(t, dir, source, HistoryFull)
	}
	t.Run("download across snapshot", func(t *testing.T) {
		s := importSnapshot(t, trust(0))
		parent := s.node.Head()
		if parent.H != 2 {
			t.Fatal("expected H2 snapshot")
		}
		// The alternate history is valid from Genesis, but reaches a
		// different H2. Its H3 must never be requested or executed.
		other := serviceAtGenesis(t, source, HistoryArchive)
		produceRangeHistory(t, other, 3, other.node.Head().Time+1)
		var highest atomic.Uint64
		srv := other.host.ServeHistoryParts(func(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
			recordHighest(&highest, h)
			return other.node.ExportReplayPart(h, part)
		})
		srv.ServeReplayRecords(func() p2p.CanonicalReplaySource { return other.node.History().Records() })
		stage := func(from *service, parent protocol.Head) error {
			t.Helper()
			if err := s.host.Connect(ctx, peer.AddrInfo{ID: from.host.ID(), Addrs: from.host.Addrs()}); err != nil {
				t.Fatal(err)
			}
			f, err := os.CreateTemp(t.TempDir(), "prefix")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			return s.stageEvidenceSuffix(ctx, from.host.ID(), parent, 1, parent.H+1, nil, f)
		}
		if err := stage(other, parent); err == nil || !strings.Contains(err.Error(), "snapshot") || highest.Load() != 2 || s.node.Halted() || s.node.Head() != parent {
			t.Fatalf("inconsistent prefix fetched through H%d: %v", highest.Load(), err)
		}
		// With H3 already installed, resume at H4 after matching H2. The
		// archive deliberately withholds the intervening witness.
		if err := s.bootstrap(ctx, filepath.Join(fixture, "history"), 3); err != nil {
			t.Fatal(err)
		}
		installed := s.node.Head()
		srv = archive.host.ServeHistoryParts(func(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
			recordHighest(&highest, h)
			if h == 3 {
				return storage.ReplayBundle{}, storage.WitnessIndex{}, p2p.ErrMissingWitness
			}
			return archive.node.ExportReplayPart(h, part)
		})
		srv.ServeReplayRecords(func() p2p.CanonicalReplaySource { return archive.node.History().Records() })
		if err := stage(archive, installed); err != nil || highest.Load() != 4 || s.node.Head() != installed {
			t.Fatal("matching snapshot prefix", err)
		}
	})
	t.Run("candidate across snapshot", func(t *testing.T) {
		h2 := fixtureHistory(t, fixture, "2.history.json")
		fork := fixtureHistory(t, fixture, "2.conflict.json")
		raw, err := json.Marshal(fork)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range rangePaths {
			t.Run(path.name, func(t *testing.T) {
				s := importSnapshot(t, trust(0))
				before := s.node.Head()
				published, _ := s.node.PublishedL1Anchor()
				candidate, err := h2.Successor(s.image.SourceAuthority(), published)
				if err != nil || before.H != 2 {
					t.Fatal("missing candidate above the snapshot Published anchor", err)
				}
				other, err := fork.Successor(s.image.SourceAuthority(), published)
				if err != nil || other.BeaconSlot != candidate.BeaconSlot || other.Finality == candidate.Finality {
					t.Fatal("expected a contradictory H3 retry", err)
				}
				serveCostProof(t, archive, s, 5)
				proof, err := archive.node.History().SignatureEvidence(3)
				if err != nil {
					t.Fatal(err)
				}
				var highest atomic.Uint64
				inputs := rangeTestInputs{archive, archive.node.History().Records(), func(h uint64, b *storage.ReplayBundle) {
					recordHighest(&highest, h)
					if h == 3 && len(b.Source) != 0 {
						b.Source = raw
					}
				}}
				if path.download {
					inputs.serve(t, s)
					err = s.pullStep(ctx, archive.host.ID(), before, false, func(ctx context.Context, step *historyStep) error {
						return s.syncEvidenceSuffix(ctx, step, 1, 5, proof, nil)
					})
				} else {
					err = s.node.InstallSignatureRange(ctx, s.proofVerifier, proof, inputs.load)
				}
				if highest.Load() != 3 {
					t.Fatalf("stopped at H%d instead of H3: %v", highest.Load(), err)
				}
				checkTentativeHalt(t, s, before, err, published, candidate, other)
			})
		}
	})
	t.Run("before imported snapshot", func(t *testing.T) {
		s := importSnapshot(t, trust(1))
		view := s.node.History()
		base, ok := view.SnapshotHead()
		if !ok || base.H != 5 {
			t.Fatal("expected H5 snapshot")
		}
		b, err := archive.node.ExportBundle(1)
		if err != nil {
			t.Fatal(err)
		}
		check := func() error {
			_, err := s.replaySignedArchiveHeight(ctx, view, base, view.GenesisArchiveCursor(), b, nil)
			return err
		}
		if err := check(); err != nil {
			t.Fatal("valid pre-snapshot history", err)
		}
		fork := fixtureHistory(t, fixture, "1.conflict.json")
		b.Source, err = json.Marshal(fork)
		if err != nil {
			t.Fatal(err)
		}
		r, err := archive.node.Records().InstalledNativeReplay(1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := view.CheckReplayBundle(ctx, view.GenesisArchiveCursor(), &r, b); !errors.Is(err, l1source.ErrFinalityConflict) || s.node.Halted() {
			t.Fatal("download missed a pre-snapshot endpoint", err)
		}
		checkSourceHalt(t, s, base, "", fork, check())
	})
	for _, kind := range []string{"staged", "rolling"} {
		t.Run(kind, func(t *testing.T) {
			s := serviceAtGenesis(t, source, "")
			if err := s.bootstrap(ctx, filepath.Join(fixture, "history"), 1); err != nil {
				t.Fatal(err)
			}
			before := s.node.Head()
			record, err := s.node.Records().InstalledNativeReplay(1)
			if err != nil {
				t.Fatal(err)
			}
			// B is known above the current Published A, but absent from Replay.
			next := fixtureHistory(t, fixture, "2.history.json")
			if kind == "rolling" {
				raw, err := json.Marshal(next)
				if err != nil {
					t.Fatal(err)
				}
				parent, _ := s.node.PublishedL1Anchor()
				if err := s.node.L1CollectionArchive().OfferWitness(parent, raw, s.image.AnchorRoot, time.Now()); err != nil {
					t.Fatal(err)
				}
			} else if err := s.node.StageHistory(&next); err != nil {
				t.Fatal(err)
			}
			if err := s.node.ObserveReplayHistory(new(record.Public()), &next); err == nil || s.node.Halted() {
				t.Fatal("wrong Plan alone is not a conflict", err)
			}
			fork := fixtureHistory(t, fixture, "2.conflict.json")
			fork.Beacon = nil
			raw, err := json.Marshal(fork)
			if err != nil {
				t.Fatal(err)
			}
			cursor := s.node.History().GenesisArchiveCursor()
			if _, err := s.node.History().CheckReplayBundle(ctx, cursor, &record, storage.ReplayBundle{Source: raw}); !errors.Is(err, l1source.ErrFinalityConflict) || s.node.Halted() {
				t.Fatal("download skipped a conflict with a current candidate", err)
			}
			checkSourceHalt(t, s, before, "", fork, s.node.ObserveReplayHistory(new(record.Public()), &fork))
		})
	}
}

func fixtureHistory(t *testing.T, fixture, name string) l1source.History {
	t.Helper()
	h, err := jsonfile.Read[l1source.History](filepath.Join(fixture, "history", name))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestTentativeFinalityConflict(t *testing.T) {
	ctx := t.Context()
	fixture := conflictingHistoryFixture(t)
	native, ranges := historyWitnessService(t, fixture, 2)
	s := serviceAtGenesis(t, filepath.Join(fixture, "source"), "")
	if err := s.node.PublishSettlement(historyWitnessFacts(t, fixture, ranges[:1])); err != nil {
		t.Fatal(err)
	}
	before := s.node.Head()
	registered := reserveValidatorRoute(t, s, fixture)
	// The first UPDATE has only been downloaded when H2 supplies the
	// contradictory proof. Neither finalized endpoint is installed.
	first := fixtureHistory(t, fixture, "1.history.json")
	fork := fixtureHistory(t, fixture, "1.conflict.json")
	a, err := first.Successor(s.image.SourceAuthority(), s.image.Anchor())
	if err != nil {
		t.Fatal(err)
	}
	if present, err := s.node.PublishedL1Coverage(a); present || err != nil || before.H != 0 {
		t.Fatal("unexpected local coverage", err)
	}
	raw, err := json.Marshal(fork)
	if err != nil {
		t.Fatal(err)
	}
	srv := native.host.ServeHistoryParts(func(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
		b, idx, err := native.node.ExportReplayPart(h, part)
		if h == 2 && len(b.Source) != 0 {
			b.Source = raw
		}
		return b, idx, err
	})
	srv.ServeReplayRecords(func() p2p.CanonicalReplaySource { return native.node.History().Records() })
	if err := s.host.Connect(ctx, peer.AddrInfo{ID: native.host.ID(), Addrs: native.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	m := da.SettledManifests{ranges[0].Batches[0].Manifest}
	err = s.pullStep(ctx, native.host.ID(), before, false, func(ctx context.Context, step *historyStep) error {
		return s.syncEvidenceSuffix(ctx, step, 1, 2, nil, m)
	})
	prior, incoming := restartWithSourcePair(t, s, before, registered, err)
	parent, err := prior.Successor(s.image.SourceAuthority(), s.image.Anchor())
	if err != nil || parent.Finality != a.Finality {
		t.Fatal("missing tentative H1 proof after restart", err)
	}
	child, err := incoming.Successor(s.image.SourceAuthority(), s.image.Anchor())
	if err != nil || child.BeaconSlot != a.BeaconSlot || child.Execution != a.Execution || child.Finality == a.Finality {
		t.Fatal("missing contradictory H2 proof after restart", err)
	}
}

// Supply identical records and source substitutions over the wire and to
// the direct range installer.
type rangeTestInputs struct {
	remote  *service
	records p2p.CanonicalReplaySource
	replace func(uint64, *storage.ReplayBundle)
}

func (in rangeTestInputs) load(h uint64) (node.EvidenceHeight, error) {
	r, err := in.records.InstalledNativeReplay(h)
	if err != nil {
		return node.EvidenceHeight{}, err
	}
	b, err := in.remote.node.History().ExportBundle(h)
	in.replace(h, &b)
	return node.EvidenceHeight{Record: r, Source: b.Source, Witness: b.Witness}, err
}

func (in rangeTestInputs) serve(t *testing.T, local *service) *p2p.HistoryServer {
	t.Helper()
	host := in.remote.host
	srv := host.ServeHistoryParts(func(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
		b, idx, err := in.remote.node.ExportReplayPart(h, part)
		if part == 0 {
			in.replace(h, &b)
		}
		return b, idx, err
	})
	srv.ServeReplayRecords(func() p2p.CanonicalReplaySource { return in.records })
	if err := local.host.Connect(t.Context(), peer.AddrInfo{ID: host.ID(), Addrs: host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	return srv
}

func restartWithSourcePair(t *testing.T, s *service, before protocol.Head, registered peer.ID, cause error) (l1source.History, l1source.History) {
	t.Helper()
	saved := restartAfterHalt(t, s, before, registered, cause)
	var pair struct{ Prior, Incoming l1source.History }
	if err := json.Unmarshal(saved, &pair); err != nil {
		t.Fatal(err)
	}
	return pair.Prior, pair.Incoming
}

func checkTentativeHalt(t *testing.T, s *service, before protocol.Head, cause error, parent, want, other l1source.Anchor) {
	t.Helper()
	first, incoming := restartWithSourcePair(t, s, before, "", cause)
	prior, err := first.Successor(s.image.SourceAuthority(), parent)
	if err != nil || prior.Finality != want.Finality {
		t.Fatal("missing prior observation after restart", err)
	}
	child, err := l1source.Authenticate(s.image.SourceAuthority(), incoming.Evidence)
	if err != nil || child.Finality != other.Finality {
		t.Fatal("missing contradictory retry after restart", err)
	}
}

// The alternate tip has its own coherent transport identity. Its UPDATE
// must still be compared with the earlier native proofs before installation.
type alternateReplayTip struct {
	p2p.CanonicalReplaySource
	tip protocol.NativeReplay
	id  common.Hash
}

func (v alternateReplayTip) Head() protocol.Head {
	head := v.CanonicalReplaySource.Head()
	head.BlockID = v.id
	return head
}

func (v alternateReplayTip) BlockIDAt(h uint64) (common.Hash, error) {
	if h == v.tip.Public().Header().Height {
		return v.id, nil
	}
	return v.CanonicalReplaySource.BlockIDAt(h)
}

func (v alternateReplayTip) ReplayAvailability(h uint64) (protocol.NativeReplay, bool, error) {
	if h == v.tip.Public().Header().Height {
		return v.tip, false, nil
	}
	return v.CanonicalReplaySource.ReplayAvailability(h)
}

func (v alternateReplayTip) InstalledNativeReplay(h uint64) (protocol.NativeReplay, error) {
	if h == v.tip.Public().Header().Height {
		return v.tip, nil
	}
	return v.CanonicalReplaySource.InstalledNativeReplay(h)
}

func TestTentativeCandidateConflict(t *testing.T) {
	ctx := t.Context()
	fixture := conflictingHistoryFixture(t)
	dir := filepath.Join(fixture, "source")
	remote := serviceAtGenesis(t, dir, HistoryArchive)
	if err := remote.bootstrap(ctx, filepath.Join(fixture, "history"), 5); err != nil {
		t.Fatal(err)
	}
	remote.handlers(ctx, true)
	remote.host.Handle(p2p.HeadersByRange, remote.headerExchange().ServeRange)
	// One range keeps H2 and both retries speculative until H5.
	manifests, facts := finalizedBatches(t, remote, 1)
	if err := remote.node.PublishSettlement(facts); err != nil {
		t.Fatal(err)
	}
	if err := remote.node.InstallFinalizedRange(ctx, manifests, nil); err != nil {
		t.Fatal(err)
	}
	first := fixtureHistory(t, fixture, "1.history.json")
	auth := remote.image.SourceAuthority()
	parent, err := first.Successor(auth, remote.image.Anchor())
	if err != nil {
		t.Fatal(err)
	}
	h1, err := remote.node.Records().InstalledHeadAt(1)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := remote.node.Records().InstalledHeadAt(2)
	if err != nil || h2.E != h1.E {
		t.Fatal("expected CL-only H2", err)
	}
	b, err := remote.node.History().ExportBundle(2)
	if err != nil {
		t.Fatal(err)
	}
	var candidate l1source.History
	if err := json.Unmarshal(b.Source, &candidate); err != nil {
		t.Fatal(err)
	}
	want, err := candidate.Successor(auth, parent)
	if err != nil {
		t.Fatal(err)
	}
	fork := fixtureHistory(t, fixture, "2.conflict.json")
	other, err := fork.Successor(auth, parent)
	if err != nil || other.BeaconSlot != want.BeaconSlot || other.Execution != want.Execution || other.Finality == want.Finality {
		t.Fatal("expected conflicting attestations above H1", err)
	}
	t.Run("earlier published endpoint", func(t *testing.T) {
		// H4 publishes B. The next untrusted UPDATE carries a conflicting
		// observation of A, the earlier endpoint first published at H1.
		fork := fixtureHistory(t, fixture, "1.conflict.json")
		genesis := remote.image.Anchor()
		other, err := fork.Successor(auth, genesis)
		if err != nil || other.BeaconSlot != parent.BeaconSlot || other.Finality == parent.Finality {
			t.Fatal("expected a contradiction at A", err)
		}
		raw, err := json.Marshal(fork)
		if err != nil {
			t.Fatal(err)
		}
		// H5 is an INVALID_PAYLOAD auction. Rebind its bid and selection to
		// the new publication plan so the peer can fetch the original candidate.
		encoded, err := remote.node.Records().InstalledRecord(5)
		if err != nil {
			t.Fatal(err)
		}
		record, err := protocol.DecodeRecord(encoded)
		if err != nil {
			t.Fatal(err)
		}
		record.Open.PublicationPlan, err = remote.image.UpdateRoot(record.BuildContext(), other)
		if err != nil {
			t.Fatal(err)
		}
		id := testda.RecommitRecord(t, record)
		tip, err := record.NativeReplay()
		if err != nil {
			t.Fatal(err)
		}
		view := alternateReplayTip{remote.node.History().Records(), tip, id}
		inputs := rangeTestInputs{remote, view, func(h uint64, b *storage.ReplayBundle) {
			if h == 5 {
				b.Record, b.Source = nil, raw
			}
		}}
		for _, path := range rangePaths {
			t.Run(path.name, func(t *testing.T) {
				local := serviceAtGenesis(t, dir, HistoryArchive)
				before := local.node.Head()
				if err := local.node.PublishSettlement(facts); err != nil {
					t.Fatal(err)
				}
				var err error
				if path.download {
					inputs.serve(t, local)
					err = local.pullFinalized(ctx, remote.host.ID())
				} else {
					err = local.node.InstallFinalizedRange(ctx, manifests, inputs.load)
				}
				checkTentativeHalt(t, local, before, err, genesis, parent, other)
			})
		}
	})
	for _, tc := range []struct {
		name    string
		swap    uint64
		advance bool
		partial bool
		public  bool
		install bool
		invalid bool
	}{
		{name: "control"},
		{name: "CL-only retry", swap: 3},
		{name: "installed during retry", swap: 3, advance: true},
		{name: "NORMAL retry", swap: 4},
		{name: "partial ancestry", swap: 4, partial: true},
		{name: "public fallback", swap: 4, public: true},
		{name: "installer", swap: 4, install: true},
		{name: "unauthenticated", swap: 4, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := serviceAtGenesis(t, dir, HistoryArchive)
			before := local.node.Head()
			if err := local.node.PublishSettlement(facts); err != nil {
				t.Fatal(err)
			}
			incoming := fork
			if tc.invalid {
				incoming.Evidence.Light.Data.Finalized.Beacon.ProposerIndex++
			}
			if tc.partial {
				incoming.Beacon = nil
			}
			raw, err := json.Marshal(incoming)
			if err != nil {
				t.Fatal(err)
			}
			var highest, signed atomic.Uint64
			advance := sync.OnceValue(func() error {
				return local.bootstrap(ctx, filepath.Join(fixture, "history"), 2)
			})
			inputs := rangeTestInputs{remote, remote.node.History().Records(), func(h uint64, b *storage.ReplayBundle) {
				recordHighest(&highest, h)
				if h == tc.swap && len(b.Source) != 0 {
					if tc.advance {
						// The same H2 candidate is now known to the live node.
						// The saved pair must still identify H2 and its retry.
						if err := advance(); err != nil {
							t.Error(err)
						}
					}
					b.Source = raw
				}
			}}
			if tc.install {
				err = local.node.InstallFinalizedRange(ctx, manifests, inputs.load)
			} else {
				srv := inputs.serve(t, local)
				srv.ServeSignedReplay(func(h uint64) (storage.SignedReplay, error) {
					signed.Add(1)
					return remote.node.ExportSignedReplay(h)
				})
				if tc.public {
					_, err = pullPublicPage(local, ctx, remote.host.ID())
				} else {
					err = local.pullFinalized(ctx, remote.host.ID())
				}
			}
			if tc.swap == 0 {
				if err != nil || local.node.Head() != remote.node.Head() || local.node.Halted() {
					t.Fatal("consistent retries", err)
				}
				return
			}
			if tc.advance {
				before = h2
			}
			if highest.Load() != tc.swap || signed.Load() != 0 || local.node.Head() != before {
				t.Fatalf("continued after H%d: highest=%d signed=%d installed=%d err=%v", tc.swap, highest.Load(), signed.Load(), local.node.Head().H, err)
			}
			if tc.invalid {
				if !errors.Is(err, p2p.ErrMissingWitness) || local.node.Halted() {
					t.Fatal("unauthenticated candidate", err)
				}
				return
			}
			checkTentativeHalt(t, local, before, err, parent, want, other)
		})
	}
}

func TestRecoveredFinalitySuffix(t *testing.T) {
	fixture := conflictingHistoryFixture(t)
	ctx := t.Context()
	other := fixtureHistory(t, fixture, "2.conflict.json")
	for _, test := range []struct {
		name                          string
		advance, conflict, omitBeacon bool
	}{
		{name: "control"},
		{name: "complete", conflict: true},
		{name: "incomplete", conflict: true, omitBeacon: true},
		{name: "advanced conflict", advance: true, conflict: true},
		{name: "advanced control", advance: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, ranges, _ := recoveredSigningPrefix(t, fixture)
			if err := s.node.PublishSettlement(historyWitnessFacts(t, fixture, ranges)); err != nil {
				t.Fatal(err)
			}
			native := serviceAtGenesis(t, filepath.Join(fixture, "source"), HistoryArchive)
			if err := native.bootstrap(ctx, filepath.Join(fixture, "history"), 5); err != nil {
				t.Fatal(err)
			}
			alt := other
			if test.omitBeacon {
				alt.Beacon = nil
			}
			src, err := json.Marshal(alt)
			if err != nil {
				t.Fatal(err)
			}
			endpoint, err := l1source.Authenticate(s.image.SourceAuthority(), alt.Evidence)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.node.PublishedL1Coverage(endpoint); !errors.Is(err, l1source.ErrFinalityConflict) {
				t.Fatal("not a contradictory endpoint", err)
			}
			// Hold the first H4 response until an independent signed import
			// has moved the installer past the download's H2 parent.
			advance := sync.OnceValue(func() error {
				return s.bootstrap(ctx, filepath.Join(fixture, "history"), 3)
			})
			var highest atomic.Uint64
			srv := native.host.ServeHistoryParts(func(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
				b, idx, e := native.node.ExportReplayPart(h, part)
				recordHighest(&highest, h)
				if h == 4 && test.advance {
					if err := advance(); err != nil {
						return b, idx, err
					}
				}
				if h == 4 && len(b.Source) > 0 && test.conflict {
					b.Source = src
				}
				return b, idx, e
			})
			srv.ServeReplayRecords(func() p2p.CanonicalReplaySource { return native.node.History().Records() })
			if err := s.host.Connect(ctx, peer.AddrInfo{ID: native.host.ID(), Addrs: native.host.Addrs()}); err != nil {
				t.Fatal(err)
			}
			step := &historyStep{from: native.host.ID(), parent: s.node.Head()}
			s.syncer.active = step
			defer func() { s.syncer.active = nil }()
			m := da.SettledManifests{ranges[1].Batches[0].Manifest}
			err = s.syncEvidenceSuffix(ctx, step, 3, 5, nil, m)
			if !test.advance && !test.conflict {
				if err != nil || s.node.Head().H != 5 || s.node.Halted() {
					t.Fatal("normal suffix", err)
				}
				return
			}
			if test.advance {
				want, readErr := native.node.Records().InstalledHeadAt(3)
				if readErr != nil || s.node.Head() != want || step.parent.H != 2 {
					t.Fatal("stale range changed the signed H3", s.node.Head().H, readErr, err)
				}
				if !test.conflict {
					if err == nil || s.node.Halted() || highest.Load() != 5 {
						t.Fatal("stale valid range", highest.Load(), err)
					}
					return
				}
				if highest.Load() != 4 {
					t.Fatal("download continued past the contradiction", highest.Load())
				}
				// The download already authenticated the H3 retry before the
				// live import. Require both original proofs byte for byte.
				h3, readErr := native.node.History().ExportBundle(3)
				if readErr != nil || len(h3.Source) == 0 {
					t.Fatal("missing H3 source", readErr)
				}
				pair, encodeErr := json.Marshal(struct{ Prior, Incoming json.RawMessage }{h3.Source, src})
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				checkArchiveHalt(t, s, want, "", pair, err)
				return
			}
			// H5 inherits B. After a conflict at H4, the tentative cursor is
			// still A and cannot be used to decide what H5 should carry.
			if !errors.Is(err, consensus.ErrSafetyHalt) || !s.node.Halted() || s.node.Head().H != 2 || highest.Load() != 4 {
				t.Fatalf("H4 conflict: fetched H%d, installed H%d, halted=%v, err=%v", highest.Load(), s.node.Head().H, s.node.Halted(), err)
			}
		})
	}
}
