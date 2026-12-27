package noderun

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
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

func TestRecoveredFinalityHalt(t *testing.T) {
	fixture := conflictingHistoryFixture(t)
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
			read := func(suffix string) l1source.History {
				t.Helper()
				src, err := jsonfile.Read[l1source.History](filepath.Join(fixture, "history", fmt.Sprintf("%d.%s.json", observed, suffix)))
				if err != nil {
					t.Fatal(err)
				}
				return src
			}
			control, fork := read("history"), read("conflict")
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
			// contradiction. Download preflight must leave the halt to installation.
			record, err := s.node.Records().InstalledReplay(tc.height)
			if err != nil {
				t.Fatal(err)
			}
			cursor, err := s.node.History().ArchiveCursorAt(ctx, record.BuildContext().Parent.H)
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
				err = s.node.StageReplayHistory(&fork, &record)
			case "publish", "audit":
				registered = reserveValidatorRoute(t, s, fixture)
				path := filepath.Join(s.retention.SignatureArchives[0].Root, "native", "1.history.json")
				write := func(proof l1source.History) {
					t.Helper()
					data, err := json.Marshal(proof)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				// The second mount remains valid. Failover is only safe when
				// the first proof has not established a contradiction.
				write(bad)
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
				write(fork)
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
	if !errors.Is(cause, consensus.ErrSafetyHalt) || !s.node.Halted() {
		t.Fatalf("authenticated contradiction: halted=%t, err=%v", s.node.Halted(), cause)
	}
	if registered != "" && s.host.AllowReserve(registered, nil) {
		t.Fatal("host kept the validator route after a conflict")
	}
	if err := s.node.Close(); err != nil {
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
	if !bytes.Equal(saved, want) {
		t.Fatal("wrong durable conflict evidence")
	}
	n, err := node.OpenNodeContext(t.Context(), s.dataDir, s.image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	if !n.Halted() || n.Head() != before {
		t.Fatal("halt or installed head changed on restart")
	}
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
	read := func(name string) l1source.History {
		t.Helper()
		h, err := jsonfile.Read[l1source.History](filepath.Join(fixture, "history", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	t.Run("state rotation", func(t *testing.T) {
		full := serviceAtGenesis(t, source, "")
		full.role, full.retention.Mode = GatewayRole, HistoryFull
		if err := full.bootstrap(ctx, filepath.Join(fixture, "history"), 5); err != nil {
			t.Fatal(err)
		}
		before := full.node.Head()
		registered := reserveValidatorRoute(t, full, fixture)
		fork := read("2.conflict")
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
	t.Run("before imported snapshot", func(t *testing.T) {
		target := trust(1)
		snap, err := jsonfile.Read[snapshot.Snapshot](archive.recoverySnapshotPath(target.AcceptedID, target.RegisteredID))
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := node.InstallSnapshot(dir, archive.image, &snap, target); err != nil {
			t.Fatal(err)
		}
		s := serviceAtDataDir(t, dir, source, HistoryFull)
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
		fork := read("1.conflict")
		b.Source, err = json.Marshal(fork)
		if err != nil {
			t.Fatal(err)
		}
		r, err := archive.node.Records().InstalledReplay(1)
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
			record, err := s.node.Records().InstalledReplay(1)
			if err != nil {
				t.Fatal(err)
			}
			// B is known above the current Published A, but absent from Replay.
			next := read("2.history")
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
			if err := s.node.ObserveReplayHistory(&record, &next); err == nil || s.node.Halted() {
				t.Fatal("wrong Plan alone is not a conflict", err)
			}
			fork := read("2.conflict")
			fork.Beacon = nil
			raw, err := json.Marshal(fork)
			if err != nil {
				t.Fatal(err)
			}
			cursor := s.node.History().GenesisArchiveCursor()
			if _, err := s.node.History().CheckReplayBundle(ctx, cursor, &record, storage.ReplayBundle{Source: raw}); !errors.Is(err, l1source.ErrFinalityConflict) || s.node.Halted() {
				t.Fatal("download skipped a conflict with a current candidate", err)
			}
			checkSourceHalt(t, s, before, "", fork, s.node.ObserveReplayHistory(&record, &fork))
		})
	}
}

func TestRecoveredFinalitySuffix(t *testing.T) {
	fixture := conflictingHistoryFixture(t)
	ctx := t.Context()
	other, err := jsonfile.Read[l1source.History](filepath.Join(fixture, "history", "2.conflict.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []string{"control", "complete", "incomplete"} {
		t.Run(test, func(t *testing.T) {
			s, ranges, _ := recoveredSigningPrefix(t, fixture)
			if err := s.node.PublishSettlement(historyWitnessFacts(t, fixture, ranges)); err != nil {
				t.Fatal(err)
			}
			native := serviceAtGenesis(t, filepath.Join(fixture, "source"), HistoryArchive)
			if err := native.bootstrap(ctx, filepath.Join(fixture, "history"), 5); err != nil {
				t.Fatal(err)
			}
			alt := other
			if test == "incomplete" {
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
			var highest atomic.Uint64
			srv := native.host.ServeHistoryParts(func(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
				b, idx, e := native.node.ExportReplayPart(h, part)
				highest.Store(h)
				if h == 4 && len(b.Source) > 0 && test != "control" {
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
			if test == "control" {
				if err != nil || s.node.Head().H != 5 || s.node.Halted() {
					t.Fatal("normal suffix", err)
				}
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
