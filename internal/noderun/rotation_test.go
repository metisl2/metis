package noderun

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/internal/testsettlement"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
)

// TestProduceRotationTail creates the third Accepted endpoint's native input
// and two NORMAL successors, each advancing the CL and EL windows.
func TestProduceRotationTail(t *testing.T) {
	work := os.Getenv("METIS_ROTATION_SOURCE")
	if work == "" {
		t.Skip("requires the settlement snapshot fixture")
	}
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), developmentArtifacts)
	if err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNode(filepath.Join(work, "producer"), image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	dir := filepath.Join(work, "rotation-tail")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	produceRotationTail(t, n, func(h uint64, raw []byte) {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.ssz", h)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	})
}

func produceRotationTail(t *testing.T, n *node.Node, emit func(h uint64, raw []byte)) {
	t.Helper()
	anchor, _ := n.PublishedL1Anchor()
	facts := l1source.ArchivedFacts{anchor.Finality: anchor}
	v, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	seq, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 2).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := errors.Join(v.Close(), seq.Close()); err != nil {
			t.Error(err)
		}
	}()
	clock := nativeSigningClock(n.Head().Time + 1)
	for h := uint64(6); h <= 8; h++ {
		before := n.Head()
		if before.H+1 != h {
			t.Fatalf("expected parent H%d, got H%d", h-1, before.H)
		}
		raw, err := n.Produce(t.Context(), &clock, v, seq, protocol.Quote{BidGwei: 30})
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		if after := n.Head(); after.H != h || after.E != before.E+1 {
			t.Fatalf("expected NORMAL at H%d, got %+v", h, after)
		}
		emit(h, raw)
	}
}

// Fetch outside the writer and require the complete native transport.
func fetchNativeSuccessor(t *testing.T, full, archive *service) {
	t.Helper()
	ctx := t.Context()
	height := full.node.Head().H + 1
	bundle, err := full.host.FetchBundle(ctx, archive.host.ID(), height)
	if err != nil || len(bundle.Record) == 0 || len(bundle.Witness) == 0 {
		t.Fatalf("missing native successor H%d: %v", height, err)
	}
	if err := full.withWriter(func(w chainWriter) error {
		_, err := w.apply(func() error {
			_, err := full.node.ReplayBundle(ctx, bundle, nil, nil)
			return err
		})
		return err
	}); err != nil || full.node.Head().H != height {
		t.Fatalf("failed to install H%d: %v", height, err)
	}
}

// Verify the two independent native archives before every automatic rotation.
// Neither recovering Full node has the A -> B History, even after a restart.
func checkRecoveredRotations(t *testing.T, run string, archives []*service, trust chainsnapshot.Trust, retention historySettings) {
	t.Helper()
	ctx := t.Context()
	work := filepath.Dir(run)
	rotation, err := jsonfile.Read[struct{ AcceptedID common.Hash }](filepath.Join(work, "rotation.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	publications, err := publication.VerifyFinalized(ctx, archives[0].image, retention.SettlementRoute, filepath.Join(work, "publication-evidence-rotation"), 6, rotation.AcceptedID, publication.ExactEndpoint)
	if err != nil || len(publications) != 3 {
		t.Fatal("expected three verified Accepted endpoints", len(publications), err)
	}
	instance, facts := testsettlement.ArchiveFacts(t, work, publications)
	for i, want := range []uint64{2, 5, 6} {
		if facts[i].Head.H != want {
			t.Fatalf("expected Accepted H%d, got H%d", want, facts[i].Head.H)
		}
		if i < 2 {
			facts[i].RegisteredID, facts[i].HistoryVersion = trust.RegisteredID, trust.HistoryVersion
		}
	}
	observed := protocol.SettlementFacts{Network: trust.Route.Network, Instance: instance,
		Genesis: archives[0].node.Records().GenesisHead().BlockID, Finalized: &facts[2].Head, FinalizedID: facts[2].ID,
		FinalizedRecords: facts}
	for _, archive := range archives {
		for h := uint64(6); h <= 8; h++ {
			raw, err := os.ReadFile(filepath.Join(work, "rotation-tail", fmt.Sprintf("%d.ssz", h)))
			if err != nil {
				t.Fatal(err)
			}
			if err := archive.withWriter(func(w chainWriter) error {
				_, err := w.apply(func() error { return archive.node.Import(ctx, raw) })
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := archive.node.PublishSettlement(observed); err != nil {
			t.Fatal(err)
		}
		if err := archive.maintainRecoverySnapshots(ctx); err != nil {
			t.Fatal(err)
		}
	}
	retention.Mode = HistoryFull
	for _, tc := range []struct {
		name, dir string
		base      uint64
		rotations [2]uint64
	}{
		{"Genesis", filepath.Join(work, "recovered"), 0, [2]uint64{2, 5}},
		{"Snapshot", filepath.Join(run, "da-recovered"), 2, [2]uint64{5, 6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.CopyFS(dir, os.DirFS(tc.dir)); err != nil {
				t.Fatal(err)
			}
			open := func() *service {
				t.Helper()
				full := serviceAtDataDir(t, dir, filepath.Join(work, "source"), HistoryFull)
				full.retention = retention
				full.handlers(t.Context(), true)
				for _, archive := range archives {
					info := peer.AddrInfo{ID: archive.host.ID(), Addrs: archive.host.Addrs()}
					if err := full.host.Connect(t.Context(), info); err != nil {
						t.Fatal(err)
					}
					full.archives = append(full.archives, info.ID)
				}
				if err := full.node.PublishSettlement(observed); err != nil {
					t.Fatal(err)
				}
				if full.node.Records().HistoryBaseHeight() != tc.base {
					t.Fatal("rotation changed the original import boundary")
				}
				if ok, err := full.node.History().HasNativeSource(3); err != nil || ok {
					t.Fatal("native H3 History unexpectedly available", err)
				}
				return full
			}
			full := open()
			if tc.base == 2 {
				fetchNativeSuccessor(t, full, archives[0])
			}
			for _, want := range tc.rotations {
				before := full.node.Head()
				if err := full.maintainState(t.Context()); err != nil {
					t.Fatalf("rotate to H%d with tip H%d: %v", want, before.H, err)
				}
				checkpoint, err := archives[0].node.Records().InstalledHeadAt(want)
				if err != nil || full.node.StateAnchor() != checkpoint || full.node.Head() != before || before.H <= want || before.E <= checkpoint.E {
					t.Fatalf("wrong state at rotation to H%d: %+v, head %+v, %v", want, full.node.StateAnchor(), full.node.Head(), err)
				}
				if err := errors.Join(full.host.Close(), full.node.Close()); err != nil {
					t.Fatal(err)
				}
				full = open()
				if full.node.StateAnchor() != checkpoint || full.node.Head() != before {
					t.Fatalf("restart changed state after rotation to H%d", want)
				}
				id, ok := full.node.StateCheckpointTrust()
				if !ok {
					t.Fatal("missing state checkpoint trust")
				}
				original, err := jsonfile.Read[chainsnapshot.Base](archives[0].recoverySnapshotPath(id.AcceptedID, id.RegisteredID))
				if err != nil {
					t.Fatal(err)
				}
				if exported, err := full.node.History().ExportSnapshot(t.Context(), id, original.Registration, original.Evidence, nil); err == nil || exported != nil || !strings.Contains(err.Error(), "snapshot missing native History") {
					t.Fatal("an internal checkpoint with missing native History satisfied external export", err)
				}
				t.Logf("rotated and restarted at H%d/E%d with tip H%d/E%d", want, checkpoint.E, before.H, before.E)
				fetchNativeSuccessor(t, full, archives[0])
			}
			for full.node.Head().H < 8 {
				fetchNativeSuccessor(t, full, archives[0])
			}
			if full.node.Head() != archives[1].node.Head() {
				t.Fatal("native synchronization differs after two rotations")
			}
		})
	}
}
