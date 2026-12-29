package node

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Exercise the authorization boundary between preflight and publication.
// H3 is an offline public penalty, while H4 and H5 depend on the new proof.
func TestPublicPenaltyRangeRestart(t *testing.T) {
	root := os.Getenv("METIS_PENALTY_PROGRAMS")
	if root == "" {
		t.Skip("requires the penalty-programs deployment")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	img := testgenesis.ApprovedFrom(t, filepath.Join(root, "source"))
	approved, revoked := filepath.Join(root, "both.json"), filepath.Join(root, "history-approval.json")
	t.Setenv("METIS_RECOVERY_APPROVAL", approved)
	target, err := jsonfile.Read[publication.Settlement](filepath.Join(root, "next.verified-publication.json"))
	check(err)
	ranges, err := publication.VerifyFinalized(ctx, img, filepath.Join(root, "route.json"), filepath.Join(root, "publication-evidence-next"), 5, target.AcceptedID, publication.ExactEndpoint)
	check(err)
	if len(ranges) != 2 || ranges[0].Accepted.H != 3 {
		t.Fatal("expected H3 and H5 settlements")
	}
	evidence, err := ranges[0].FinalizedEvidence()
	check(err)
	native := installed(t, t.TempDir(), img)
	defer func() { check(native.Close()) }()
	check(native.ReplayDirectory(ctx, filepath.Join(root, "history"), 5, nil))
	t.Run("native penalty takes precedence", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		// Isolate dispatch from Manifest authentication. The H5 candidate
		// violates the execution hash predicate. Recommit its decision as a
		// size fault so that only re-executing F can disprove that claim.
		dst := installed(t, t.TempDir(), img)
		defer func() { check(dst.Close()) }()
		check(dst.ReplayDirectory(ctx, filepath.Join(root, "history"), 4, nil))
		before := dst.Head()
		r := reopenRecord(t, root, 5)
		if r.Decision.Predicate != protocol.InvalidExecutionHashPredicate {
			t.Fatal("unexpected native fault")
		}
		r.Decision.Predicate = protocol.InvalidExecutionBlockSizePredicate
		rootHash, err := r.BodyRoot()
		check(err)
		r.Header.BodyRoot = rootHash
		full, err := r.NativeReplay()
		check(err)
		p := full.Public()
		scope := ranges[1].Penalties(img)
		if !scope.Covers(img, &p) || ranges[0].Penalties(img).Covers(img, &p) {
			t.Fatal("wrong applicable penalty range")
		}
		if _, err = dst.fork().verifyRecovered(ctx, &p, nil, nil, nil, scope); err != nil {
			t.Fatal("public constraints rejected control", err)
		}
		if _, err = dst.fork().verifyRecovered(ctx, &p, &full, nil, nil, scope); err == nil || !strings.Contains(err.Error(), "result predicate differs from replay") {
			t.Fatal("did not rejudge the supplied original", err)
		}
		if err = dst.ApplyAcceptedReplay(ctx, &full); err == nil || dst.Head() != before {
			t.Fatal("installed false penalty", err)
		}
		for _, key := range [][]byte{storage.ReplayKey(5), storage.AuthenticatedReplayKey(5), storage.InvalidCandidateKey(5), storage.MissingCandidateKey(5)} {
			if ok, err := dst.cl.Has(key); err != nil || ok {
				t.Fatal("failed rejudgment left installed material", err)
			}
		}
		// Exercise the real Accepted H5 with its original public record. It
		// inherits the published anchor and needs no native supplement.
		accepted, err := native.Records().InstalledPublicReplay(5)
		check(err)
		evidence, err := ranges[1].FinalizedEvidence()
		check(err)
		check(dst.ApplyRecoveredReplay(ctx, &accepted, nil, evidence, ranges[1].AcceptedID, func(uint64) (storage.ReplayBundle, error) {
			t.Fatal("opened a supplement despite approval")
			return storage.ReplayBundle{}, protocol.ErrMissingCandidate
		}))
		if dst.Head() != native.Head() {
			t.Fatal("wrong accepted H5")
		}
		checkReopenedHeight(t, dst, root, "both", 5)
	})
	verifier, proof, load := installedTestRange(t, native, 3, 5)
	path := t.TempDir()
	n := installed(t, path, img)
	defer func() {
		if n != nil {
			check(n.Close())
		}
	}()
	for h := uint64(1); h <= 3; h++ {
		p, err := native.Records().InstalledPublicReplay(h)
		check(err)
		source, err := jsonfile.Read[l1source.History](filepath.Join(root, "updates", fmt.Sprintf("%d.history.json", h)))
		check(err)
		check(n.StageReplayHistory(&source, &p))
		check(n.ApplyPublishedReplay(ctx, &p, ranges[0].Penalties(img), func(uint64) (storage.ReplayBundle, error) {
			t.Fatal("opened unneeded native supplement")
			return storage.ReplayBundle{}, protocol.ErrMissingCandidate
		}))
	}
	check(n.BindRecoveredRange(ctx, evidence, ranges[0].AcceptedID))
	parent := n.Head()
	identity, err := n.cl.Get(storage.AuthenticatedReplayKey(3))
	check(err)
	n.afterSync = func(point string) {
		if point == "signature-height" {
			t.Setenv("METIS_RECOVERY_APPROVAL", revoked)
		}
	}
	err = n.InstallSignatureRange(ctx, verifier, &proof, load)
	if !errors.Is(err, protocol.ErrMissingCandidate) || n.Head() != parent {
		t.Fatal("published after revocation", n.Head(), err)
	}
	check(n.Close())
	n = nil
	failed, err := OpenNodeContext(ctx, path, img)
	if err == nil {
		t.Fatal("recovered without H3 authorization", failed.Close())
	}
	if !errors.Is(err, protocol.ErrMissingCandidate) {
		t.Fatal("unexpected restart error", err)
	}
	db, err := pebble.New(filepath.Join(path, "genesis", "cl"), 16, 16, "", true)
	check(err)
	raw, err := db.Get([]byte(storage.CommonHeadKey))
	check(err)
	var head protocol.Head
	check(protocol.UnmarshalSSZ(&head, raw))
	if head != parent {
		t.Fatal("durable head advanced")
	}
	for h := uint64(3); h <= 5; h++ {
		if ok, err := db.Has(signatureCoverageKey(h)); err != nil || ok {
			t.Fatal("published coverage before approval", h, err)
		}
	}
	if pending, err := db.Has([]byte(rangeIntentKey)); err != nil || !pending {
		t.Fatal("lost pending installation", err)
	}
	check(db.Close())
	t.Setenv("METIS_RECOVERY_APPROVAL", approved)
	n, err = OpenNodeContext(ctx, path, img)
	check(err)
	if n.Head() != native.Head() {
		t.Fatal("wrong recovered head")
	}
	got, err := n.cl.Get(storage.AuthenticatedReplayKey(3))
	check(err)
	if !bytes.Equal(got, identity) {
		t.Fatal("changed H3 authorization")
	}
	for h := uint64(3); h <= 5; h++ {
		coverage, err := n.History().SignatureEvidence(h)
		if err != nil || coverage == nil {
			t.Fatal("missing discovery entry", h, err)
		}
		for _, key := range [][]byte{storage.SignatureSidecarKey(h), storage.FinalizedReplayKey(h)} {
			if ok, err := n.cl.Has(key); err != nil || ok {
				t.Fatal("fabricated material", h, err)
			}
		}
		if ok, err := n.cl.Has(storage.SignatureReplayKey(h)); err != nil || ok != (h > 3) {
			t.Fatal("wrong proof dependency", h, err)
		}
		row, err := n.Records().InstalledReplay(h)
		check(err)
		if _, ok := row.Native(); ok != (h > 3) {
			t.Fatal("changed native custody", h)
		}
		if _, err := n.signingReplay(h); (err == nil) != (h > 3) {
			t.Fatal("wrong signing authority", h, err)
		}
	}
}
