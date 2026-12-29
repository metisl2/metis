package recoveryarchive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testsettlement"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

// H3 requires native UPDATEs but its penalty can be proven independently.
// Neither DA mount has an original with which to rejudge that penalty.
func TestPenaltyRetirement(t *testing.T) {
	dir := os.Getenv("METIS_PENALTY_PROGRAMS")
	if dir == "" {
		t.Skip("requires the penalty-programs deployment")
	}
	path := func(name string) string { return filepath.Join(dir, name) }
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	approve := func() { t.Setenv("METIS_RECOVERY_APPROVAL", path("both.json")) }
	revoke := func() { t.Setenv("METIS_RECOVERY_APPROVAL", path("history-approval.json")) }
	approve()
	image, err := genesis.BuildApproved(path("source"), "../../contracts/out")
	check(err)
	target, err := jsonfile.Read[publication.Settlement](path("next.verified-publication.json"))
	check(err)
	route := path("route.json")
	sets, err := publication.VerifyFinalized(ctx, image, route, path("publication-evidence-next"), 5, target.AcceptedID, publication.ExactEndpoint)
	check(err)
	if len(sets) != 2 || !sets[0].NativeOnly() || sets[0].Accepted.H != 3 {
		t.Fatal("expected the historical program through H3")
	}
	instance, facts := testsettlement.ArchiveFacts(t, dir, sets)
	pair := testsettlement.ArchivePair(t, dir, sets)
	for _, a := range pair {
		check(os.CopyFS(filepath.Join(a.Root, "history"), os.DirFS(path("updates"))))
	}
	mounts := filepath.Join(t.TempDir(), "mounts.json")
	data, err := json.Marshal(pair)
	check(err)
	check(os.WriteFile(mounts, data, 0600))
	settlement := protocol.SettlementFacts{Network: image.NetworkInstanceID(), Genesis: image.Commitments.GenesisBlockID, Instance: instance, Finalized: &target.Accepted.BlockAnchor, FinalizedID: target.AcceptedID, FinalizedRecords: facts}
	local := t.TempDir()
	check(os.CopyFS(local, os.DirFS(path("producer"))))
	n, err := node.OpenNodeContext(ctx, local, image)
	check(err)
	defer func() {
		if n != nil {
			check(n.Close())
		}
	}()
	check(n.PublishSettlement(settlement))
	r, err := jsonfile.Read[checkpoint.AcceptedRoute](route)
	check(err)
	auth := image.SourceAuthority()
	dest := da.SettlementTarget{ChainID: auth.Chain.ChainID.String(), GenesisHash: auth.Genesis, Address: r.Address, Instance: instance}
	archive := t.TempDir()
	a, err := da.OpenArchive(archive, false)
	check(err)
	defer func() {
		if a != nil {
			check(a.Close())
		}
	}()
	view := n.History()
	parent, err := view.Records().InstalledHeadAt(0)
	check(err)
	p, err := a.Collect(ctx, parent, dest, image.Schedule, da.CollectionPolicy{Opening: view.PublishedOpening, Anchor: view.PublicationAnchor, Through: 3, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) { return view.Records().InstalledRecord(h) })
	check(err)
	full, err := view.Records().InstalledNativeReplay(3)
	check(err)
	before, err := view.Records().InstalledRecord(3)
	check(err)
	recovered, err := VerifyPair(ctx, image, route, pair, facts[0], view, n.HaltFromRecovery)
	check(err)
	manifests, _, _ := recovered.Coverage.Settlement()
	attach, err := n.PrepareFinalizedHistory(ctx, manifests)
	check(err)
	check(attach())
	changed := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "historical recovery approval changed at H3") {
			t.Fatalf("expected withdrawn H3 approval, got %v", err)
		}
	}
	revoke()
	changed(n.PruneSignatureBatch(ctx, recovered.Coverage, 0))
	check(n.Close())
	n, err = node.OpenNodeContext(ctx, local, image)
	check(err)
	progress, err := n.SignatureProgress()
	check(err)
	got, err := n.Records().InstalledRecord(3)
	if err != nil || !bytes.Equal(got, before) || progress != (node.SignatureProgress{}) {
		t.Fatal("rejected prune changed signed history or progress", progress, err)
	}
	approve()
	check(n.PublishSettlement(settlement))
	check(n.PruneSignatureBatch(ctx, recovered.Coverage, 0))

	sig, err := a.PreparedInput(p.ID, 3, da.SignatureInput)
	check(err)
	release := func(n *node.Node, a *da.Archive, afterReads func()) error {
		t.Helper()
		var reads int
		open := func(context.Context) (map[string]da.NativeReader, func() error, error) {
			fetch := func(_ context.Context, want protocol.PublicReplay) (*protocol.NativeReplay, error) {
				if !full.Public().Equal(want) {
					t.Fatal("unexpected native request")
				}
				reads++
				return &full, nil
			}
			return map[string]da.NativeReader{"left": fetch, "right": fetch}, func() error {
				if reads != 2 {
					t.Fatal("missing native checks", reads)
				}
				afterReads()
				return nil
			}, nil
		}
		err := ReleasePrepared(ctx, image, n, a, route, mounts, p.ID, 0, open)
		if err == nil && reads != 2 {
			t.Fatal("released without both native copies", reads)
		}
		return err
	}
	changed(release(n, a, revoke))
	check(a.Close())
	copyDir := t.TempDir()
	check(os.CopyFS(copyDir, os.DirFS(archive)))
	a, err = da.OpenArchive(archive, false)
	check(err)
	got, err = a.PreparedInput(p.ID, 3, da.SignatureInput)
	if err != nil || !bytes.Equal(got, sig) {
		t.Fatal("lost frozen signature", err)
	}
	got, err = a.PreparedInput(p.ID, 3, da.InvalidCandidateInput)
	if err != nil || !full.EqualOriginal(got) {
		t.Fatal("lost frozen original", err)
	}
	approve()
	check(release(n, a, func() {}))
	for _, kind := range []da.ProverInputKind{da.SignatureInput, da.InvalidCandidateInput} {
		if _, err := a.PreparedInput(p.ID, 3, kind); !errors.Is(err, da.ErrPreparedInputReleased) {
			t.Fatal("approved retry did not retire input", kind, err)
		}
	}

	// A finalized observer with explicit gaps can close its own copy of
	// the same task. The two native peers still have to serve H3.
	dataDir := t.TempDir()
	check(os.CopyFS(dataDir, os.DirFS(path("both"))))
	observer, err := node.OpenNodeContext(ctx, dataDir, image)
	check(err)
	defer func() { check(observer.Close()) }()
	check(observer.PublishSettlement(settlement))
	if _, err := observer.Records().InstalledNativeReplay(3); !errors.Is(err, protocol.ErrMissingCandidate) {
		t.Fatal("expected a public-only penalty", err)
	}
	restored, err := VerifyPair(ctx, image, route, pair, facts[0], observer.History(), observer.HaltFromRecovery)
	check(err)
	attach, err = observer.PrepareFinalizedHistory(ctx, manifests)
	check(err)
	check(attach())
	check(observer.PruneSignatureBatch(ctx, restored.Coverage, 0))
	task, err := da.OpenArchive(copyDir, false)
	check(err)
	defer func() { check(task.Close()) }()
	check(release(observer, task, func() {}))
	if _, err := task.PreparedInput(p.ID, 3, da.InvalidCandidateInput); !errors.Is(err, da.ErrPreparedInputReleased) {
		t.Fatal("public-only observer retained the private input", err)
	}
	if _, err := observer.Records().InstalledNativeReplay(3); !errors.Is(err, protocol.ErrMissingCandidate) {
		t.Fatal("retirement changed native coverage", err)
	}
}
