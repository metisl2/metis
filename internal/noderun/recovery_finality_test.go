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

	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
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
			cursor, err := s.node.History().ReplaySourceAt(record.BuildContext().Parent)
			if err != nil {
				t.Fatal(err)
			}
			incomplete := fork
			incomplete.Beacon = nil
			raw, err := json.Marshal(incomplete)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = cursor.Next(&record, raw); !errors.Is(err, l1source.ErrFinalityConflict) || s.node.Halted() {
				t.Fatal("download misclassified a contradictory endpoint", err)
			}
			if _, err := matchEvidenceBundle(storage.ReplayBundle{Witness: []byte{1}, Source: raw}, &record, cursor); !errors.Is(err, l1source.ErrFinalityConflict) {
				t.Fatal("download discarded authenticated conflict evidence")
			}
			bad := fork
			bad.Evidence.Light.Data.Finalized.Beacon.ProposerIndex++
			if err := s.node.StageHistory(&bad); err == nil || s.node.Halted() {
				t.Fatal("unauthenticated observation", err)
			}
			switch tc.entry {
			case "stage":
				err = s.node.StageHistory(&fork)
			case "replay":
				err = s.node.StageReplayHistory(&fork, &record)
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
			if !errors.Is(err, consensus.ErrSafetyHalt) || !s.node.Halted() {
				t.Fatal("authenticated contradiction did not halt", err)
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
			want, err := json.Marshal(fork)
			if err != nil || !bytes.Equal(saved, want) {
				t.Fatal("wrong durable conflict evidence", err)
			}
			n, err := node.OpenNodeContext(ctx, s.dataDir, s.image)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = n.Close() }()
			if !n.Halted() || n.Head() != before {
				t.Fatal("halt or installed head changed on restart")
			}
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
