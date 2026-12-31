package l1sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
)

func TestFinalizedIndexOpenings(t *testing.T) {
	work := os.Getenv("METIS_RETENTION_FIXTURE")
	if work == "" {
		t.Skip("requires two finalized settlements")
	}
	img, err := genesis.BuildApproved(filepath.Join(work, "source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := img.Install(dir); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	route := filepath.Join(work, "route.json")
	open := func(evidence string) (*Sync, error) {
		return Open(dir, route, evidence, img, n, n.L1CollectionArchive(), func() (*node.History, func()) { return n.History(), func() {} }, l1source.Reference{}, l1source.Reference{})
	}
	index, err := jsonfile.Read[publication.Index](filepath.Join(work, "publication-evidence-next", "publications.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := open(filepath.Join(work, "accepted-finality"))
	if err != nil {
		t.Fatal(err)
	}
	anchor, _, err := index.VerifyTarget(img.SourceAuthority(), s.route)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.pollFinality(t.Context(), anchor); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = open("")
	if err != nil {
		t.Fatal(err)
	}
	groups, err := publication.VerifyFinalized(t.Context(), img, route, filepath.Join(work, "publication-evidence-next"), 5, index.AcceptedID, publication.ExactEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	got := n.History().FinalizedCandidates(0)
	if len(got) != 2 || len(groups) != 2 {
		t.Fatal("lost historical endpoint", len(got))
	}
	for i, f := range got {
		if f.ProofConfigHash != groups[i].Accepted.ProofConfigHash || f.ID != groups[i].AcceptedID || f.BatchCommitment != groups[i].Accepted.BatchCommitment || f.Head != groups[i].Accepted.BlockAnchor {
			t.Fatal("index disagrees with authenticated receipt history", i)
		}
	}
	if err := s.db.Delete(finalityProofKey(got[0].ID, got[0].RegisteredID)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = open(""); err == nil {
		_ = s.Close()
		t.Fatal("reopened with only the later L1 proof")
	} else if !strings.Contains(err.Error(), "finalized H2") || n.Halted() {
		t.Fatal("missing opening was not a local H2 gap", err)
	}
}
