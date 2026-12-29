package node_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testsettlement"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

// Both the signed control and the two archives are disposable. The only
// inputs shared by subprocesses are the archived settlement and deployment.
func TestHistoryPruneCrash(t *testing.T) {
	const childDir = "METIS_TEST_HISTORY_CRASH_DIR"
	const stageEnv = "METIS_TEST_HISTORY_CRASH_STAGE"
	const exitCode = 86
	const withdraw = "withdraw after staging"
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires a two-range finalized settlement fixture")
	}
	ctx := t.Context()
	image := testgenesis.ApprovedFrom(t, filepath.Join(fixture, "source"))
	route := filepath.Join(fixture, "route.json")
	history := filepath.Join(fixture, "history")
	tail, err := jsonfile.Read[publication.Settlement](filepath.Join(fixture, "next.verified-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	publications, err := publication.VerifyFinalized(ctx, image, route, filepath.Join(fixture, "publication-evidence-next"), tail.Accepted.H, tail.AcceptedID, publication.ExactEndpoint)
	if err != nil || len(publications) != 2 || publications[0].Accepted.H != 2 || publications[1].Accepted.H != 5 {
		t.Fatal("expected a real H2 and H5 publication prefix", err)
	}
	instance, facts := testsettlement.ArchiveFacts(t, fixture, publications)
	target := facts[0]
	var settled da.SettledManifests
	for _, batch := range publications[0].Batches {
		settled = append(settled, batch.Manifest)
	}
	manifest, err := settled.ABIEncode()
	if err != nil {
		t.Fatal(err)
	}
	native, err := l1sync.NativeAccepted(route, filepath.Join(fixture, "accepted-finality"), image, target.ID, target.RegisteredID)
	if err != nil || native.Record() != publications[0].Accepted {
		t.Fatal("invalid native registration", err)
	}
	setup := func(t *testing.T, n *node.Node) (node.RecoveredHistory, [2]node.VerifiedArchive) {
		t.Helper()
		settlement := protocol.SettlementFacts{
			Network: image.NetworkInstanceID(), Genesis: image.Commitments.GenesisBlockID, Instance: instance,
			Finalized: &target.Head, FinalizedID: target.ID, FinalizedRecords: facts[:1],
		}
		if err := n.PublishSettlement(settlement); err != nil {
			t.Fatal(err)
		}
		pair := testsettlement.ArchivePair(t, fixture, publications)
		recovered, err := recoveryarchive.VerifyPair(ctx, image, route, pair, target, n.History(), n.HaltFromRecovery)
		if err != nil || recovered.Evidence == nil {
			t.Fatal("missing authenticated recovery evidence", err)
		}
		var archives [2]node.VerifiedArchive
		for i, mount := range pair {
			archive := filepath.Join(mount.Root, "native")
			if err := os.CopyFS(archive, os.DirFS(history)); err != nil {
				t.Fatal(err)
			}
			store := t.TempDir()
			if err := image.Install(store); err != nil {
				t.Fatal(err)
			}
			control, err := node.OpenNodeContext(ctx, store, image)
			if err != nil {
				t.Fatal(err)
			}
			if err := control.ReplayDirectory(ctx, archive, target.Head.H, nil); err != nil {
				_ = control.Close()
				t.Fatal(err)
			}
			archives[i] = node.VerifiedArchive{NativeDomain: mount.FailureDomain, Cursor: control.CurrentArchiveCursor()}
			if err := control.Close(); err != nil {
				t.Fatal(err)
			}
		}
		return recovered, archives
	}
	prune := func(n *node.Node, r node.RecoveredHistory, a [2]node.VerifiedArchive) error {
		commit, err := n.PrepareHistoryPrune(ctx, r, a, 1)
		if err != nil {
			return err
		}
		return commit()
	}
	if path := os.Getenv(childDir); path != "" {
		n, err := node.OpenNodeContext(ctx, path, image)
		if err != nil {
			t.Fatal(err)
		}
		recovered, archives := setup(t, n)
		stage := os.Getenv(stageEnv)
		if stage == withdraw {
			n.OnHistoryPruneAt("history-prune-staged", func() {
				t.Setenv("METIS_RECOVERY_APPROVAL", "")
			})
			err := prune(n, recovered, archives)
			if err == nil || !strings.Contains(err.Error(), "historical recovery approval changed at H2") {
				t.Fatalf("expected withdrawn H2 approval after staging, got %v", err)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			return
		}
		n.OnHistoryPruneAt(stage, func() { os.Exit(exitCode) })
		t.Fatal("missed durable boundary", prune(n, recovered, archives))
	}
	template := t.TempDir()
	if err := image.Install(template); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNodeContext(ctx, template, image)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.ReplayDirectory(ctx, history, 3, nil); err != nil {
		t.Fatal(err)
	}
	before, status := n.Head(), n.SourceStatus()
	first, err := n.ExportBundle(1)
	if err != nil || len(first.Source) == 0 {
		t.Fatal("missing G to A source", err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"history-prune-staged", "history-prune-written", "history-prune-synced", withdraw} {
		t.Run(stage, func(t *testing.T) {
			path := t.TempDir()
			if err := os.CopyFS(path, os.DirFS(template)); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHistoryPruneCrash$")
			cmd.Env = append(os.Environ(), childDir+"="+path, stageEnv+"="+stage, "TMPDIR="+t.TempDir())
			out, err := cmd.CombinedOutput()
			var crash *exec.ExitError
			if stage == withdraw {
				if err != nil {
					t.Fatalf("withdrawal failed %v: %s", err, out)
				}
			} else if !errors.As(err, &crash) || crash.ExitCode() != exitCode {
				t.Fatalf("subprocess failed %v: %s", err, out)
			}
			reopened, err := node.OpenNodeContext(t.Context(), path, image)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reopened.Close() }()
			p, err := reopened.HistoryProgress()
			if err != nil || reopened.Head() != before || reopened.SourceStatus() != status || reopened.Halted() || p.Through != 0 && p.Through != 2 {
				t.Fatal("incomplete history installation", p, err)
			}
			if (stage == "history-prune-staged" || stage == withdraw) && p.Through != 0 || stage == "history-prune-synced" && p.Through != 2 {
				t.Fatal("wrong commit at crash boundary", p.Through)
			}
			if p.Through == 0 {
				bundle, err := reopened.ExportBundle(1)
				if err != nil || !bytes.Equal(bundle.Source, first.Source) || p.Released != 0 || p.Bytes != 0 {
					t.Fatal("uncommitted release changed native proof or accounting", p, err)
				}
			}
			receipt, err := reopened.HistoryArchiveReceipt(target.BatchCommitment)
			if err != nil || (receipt != nil) != (p.Through == 2) {
				t.Fatal("receipt and progress diverged", err)
			}
			raw, err := reopened.History().FinalizedManifest(target.BatchCommitment)
			if p.Through == 2 && (err != nil || !bytes.Equal(raw, manifest)) || p.Through == 0 && err == nil {
				t.Fatal("forwarded manifest and release diverged", err)
			}
			for h := uint64(1); h <= 3; h++ {
				if has, err := reopened.HasNativeSource(h); err != nil || has != (h > p.Through) {
					t.Fatal("mixed source references", h, err)
				}
				if _, err := reopened.Records().InstalledRecord(h); err != nil {
					t.Fatal("signature changed", h, err)
				}
				if has, err := reopened.Records().HasWitness(h); err != nil || !has {
					t.Fatal("execution witness changed", h, err)
				}
			}
			recovered, archives := setup(t, reopened)
			if p.Through == 0 {
				// Recheck every input under the coordinator before the retry.
				commit, err := reopened.PrepareHistoryPrune(t.Context(), recovered, archives, 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Run("approval withdrawn", func(t *testing.T) {
					t.Setenv("METIS_RECOVERY_APPROVAL", "")
					if err := commit(); err == nil {
						t.Fatal("withdrawn approval accepted")
					}
				})
				view := protocol.SettlementFacts{Network: image.NetworkInstanceID(), Genesis: image.Commitments.GenesisBlockID, Instance: instance, Finalized: &target.Head, FinalizedID: target.ID, FinalizedRecords: facts[:1]}
				view.Instance[0] ^= 1
				if err := reopened.PublishSettlement(view); err != nil {
					t.Fatal(err)
				}
				if err := commit(); err == nil {
					t.Fatal("foreign settlement instance accepted")
				}
				view.Instance = instance
				if err := reopened.PublishSettlement(view); err != nil {
					t.Fatal(err)
				}
				wrong := archives
				wrong[0].Cursor.Applied[0] ^= 1
				if err := prune(reopened, recovered, wrong); err == nil {
					t.Fatal("wrong native Applied accepted")
				}
				if err := prune(reopened, recovered, archives); err != nil {
					t.Fatal("retry after crash", err)
				}
			}
			done, err := reopened.HistoryProgress()
			if err != nil || done.Through != 2 || done.Released != 1 || done.Bytes != uint64(len(first.Source)) || done.Retained != 1 {
				t.Fatal("incorrect History accounting", done, err)
			}
			sig, final, err := reopened.History().EvidenceCoverage(2)
			if err != nil || sig != (protocol.HistoryEvidenceRange{}) || final != (protocol.HistoryEvidenceRange{}) {
				t.Fatal("History retirement granted online authentication", err)
			}
			if err := prune(reopened, recovered, archives); err == nil {
				t.Fatal("repeated committed batch accepted")
			}
			got, err := reopened.HistoryProgress()
			if err != nil || !reflect.DeepEqual(got, done) {
				t.Fatal("retry changed a committed receipt", err)
			}
			if err := reopened.ReplayDirectory(t.Context(), history, 5, nil); err != nil || reopened.Head().BlockAnchor() != facts[1].Head {
				t.Fatal("failed to continue after History crash", err)
			}
			t.Logf("reopened H%d, continued to H5 with %d bytes released", p.Through, done.Bytes)
		})
	}
}
