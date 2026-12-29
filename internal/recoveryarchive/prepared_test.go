package recoveryarchive

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testsettlement"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

// Inject omissions and substitutions at the comparison boundary after
// independently authenticating both domains. The CLI gate separately checks
// the real signature checkpoint, window and both native Archive peers.
func TestCrossAcceptedComparison(t *testing.T) {
	dir := os.Getenv("METIS_CUSTODY_WINDOW")
	if dir == "" {
		t.Skip("requires the custody settlement gate")
	}
	t.Chdir("../..")
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	path := func(name string) string { return filepath.Join(dir, name) }
	image, err := genesis.BuildApproved(path("source"), "contracts/out")
	check(err)
	datadir := t.TempDir()
	check(os.CopyFS(datadir, os.DirFS(path("producer"))))
	n, err := node.OpenNodeContext(ctx, datadir, image)
	check(err)
	defer func() { check(n.Close()) }()
	tail, err := jsonfile.Read[publication.Settlement](path("next.verified-publication.json"))
	check(err)
	route := path("route.json")
	sets, err := publication.VerifyFinalized(ctx, image, route, path("publication-evidence-next"), 200, tail.AcceptedID, publication.ExactEndpoint)
	check(err)
	instance, facts := testsettlement.ArchiveFacts(t, dir, sets)
	pair := testsettlement.ArchivePair(t, dir, sets)
	a, err := da.OpenArchive(t.TempDir(), false)
	check(err)
	defer func() { check(a.Close()) }()
	local := n.History()
	parent, err := local.Records().InstalledHeadAt(97)
	check(err)
	owner := da.SettlementTarget{Instance: instance}
	p, err := a.Collect(ctx, parent, owner, image.Schedule, da.CollectionPolicy{Through: 102, Opening: local.PublishedOpening, Anchor: local.PublicationAnchor, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) { return local.Records().InstalledRecord(h) })
	check(err)
	if p.Manifest.StartHeight != 98 || p.Manifest.EndHeight != 102 || len(facts) != 2 || facts[0].Head.H != 100 || facts[1].Head.H != 200 {
		t.Fatal("wrong boundaries")
	}
	original, err := a.PreparedInput(p.ID, 99, da.InvalidCandidateInput)
	check(err)
	rows := make(map[string]map[uint64]protocol.PublicReplay)
	recovered, err := verifyPair(ctx, image, route, pair, facts[1], local, n.HaltFromRecovery, func(domain string, restored *node.History) error {
		if err := local.ComparePrepared(ctx, restored, p); err != nil {
			return err
		}
		rows[domain] = make(map[uint64]protocol.PublicReplay)
		var invalid []uint64
		for h := uint64(98); h <= 102; h++ {
			r, err := restored.Records().InstalledReplay(h)
			if err != nil {
				return err
			}
			rows[domain][h] = r.Public()
			if _, ok := r.Native(); !ok {
				invalid = append(invalid, h)
			}
		}
		if !slices.Equal(invalid, []uint64{99}) {
			t.Fatal("wrong invalid heights", invalid)
		}
		t.Logf("%s H98-102 invalid %v", domain, invalid)
		return nil
	})
	check(err)
	for _, domain := range []string{"a", "b"} {
		for _, mode := range []string{"omit", "change"} {
			t.Run(domain+"-"+mode, func(t *testing.T) {
				probeComparison(t, a, owner, p, rows, recovered.Coverage, local.Records().InstalledNativeReplay, domain, mode)
				got, err := a.PreparedInput(p.ID, 99, da.InvalidCandidateInput)
				if err != nil || !bytes.Equal(got, original) {
					t.Fatal("lost H99 custody", err)
				}
			})
		}
	}
}

func probeComparison(t *testing.T, a *da.Archive, owner da.SettlementTarget, p da.Prepared, rows map[string]map[uint64]protocol.PublicReplay, coverage da.RecoveryCoverage, installed da.InstalledNativeReader, domain, mode string) {
	t.Helper()
	omitted := errors.New("omitted H99")
	audit := func(p da.Prepared, compare da.ComparePrepared) (da.RecoveryCoverage, error) {
		for _, d := range []string{"a", "b"} {
			err := compare(d, p.Parent, func(h uint64) (protocol.PublicReplay, error) {
				r, ok := rows[d][h]
				if !ok {
					t.Fatalf("uncovered H%d", h)
				}
				if d == domain && h == 99 {
					if mode == "omit" {
						return protocol.PublicReplay{}, omitted
					}
					r = rows[d][98]
				}
				return r, nil
			})
			if err != nil {
				return da.RecoveryCoverage{}, err
			}
		}
		return coverage, nil
	}
	err := a.ReleasePreparedInputs(t.Context(), p.ID, owner, installed, audit, nil)
	if err == nil || mode == "omit" && !errors.Is(err, omitted) || mode == "change" && !strings.Contains(err.Error(), domain+" differs from Prepared at H99") {
		t.Fatalf("missing H99 comparison: %v", err)
	}
}

func TestDomainLocalPenalty(t *testing.T) {
	dir := os.Getenv("METIS_PENALTY_PROGRAMS")
	if dir == "" {
		t.Skip("requires the two historical penalty programs")
	}
	t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(dir, "history-approval.json"))
	image, err := genesis.BuildApproved(filepath.Join(dir, "source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	tail, err := jsonfile.Read[publication.Settlement](filepath.Join(dir, "next.verified-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	route := filepath.Join(dir, "route.json")
	sets, err := publication.VerifyFinalized(t.Context(), image, route, filepath.Join(dir, "publication-evidence-next"), 5, tail.AcceptedID, publication.ExactEndpoint)
	if err != nil || len(sets) != 2 || !sets[0].NativeOnly() {
		t.Fatal("wrong historical program", err)
	}
	_, facts := testsettlement.ArchiveFacts(t, dir, sets)
	pair := testsettlement.ArchivePair(t, dir, sets)
	data := t.TempDir()
	if err = os.CopyFS(data, os.DirFS(filepath.Join(dir, "producer"))); err != nil {
		t.Fatal(err)
	}
	local, err := node.OpenNode(data, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := local.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, a := range pair {
		if err := os.CopyFS(filepath.Join(a.Root, "history"), os.DirFS(filepath.Join(dir, "updates"))); err != nil {
			t.Fatal(err)
		}
		if err := os.CopyFS(filepath.Join(a.Root, "native"), os.DirFS(filepath.Join(dir, "native-h3"))); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range pair {
		t.Run("missing from "+a.FailureDomain, func(t *testing.T) {
			record := filepath.Join(a.Root, "native", "3.ssz")
			withheld := filepath.Join(t.TempDir(), "3.ssz")
			if err := os.Rename(record, withheld); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Rename(withheld, record); err != nil {
					t.Error(err)
				}
			})
			_, err := VerifyPair(t.Context(), image, route, pair, facts[1], local.History(), local.HaltFromRecovery)
			if !errors.Is(err, protocol.ErrMissingCandidate) || !strings.HasPrefix(err.Error(), "archive "+a.FailureDomain+": ") {
				t.Fatalf("wrong failure for incomplete archive %s: %v", a.FailureDomain, err)
			}
		})
	}
	recovered, err := VerifyPair(t.Context(), image, route, pair, facts[1], local.History(), local.HaltFromRecovery)
	if err != nil {
		t.Fatal("each domain has its own H3 material", err)
	}
	manifests, accepted, domains := recovered.Coverage.Settlement()
	if accepted != facts[1].ID || manifests.Last().EndHeight != 5 || domains != [2]string{pair[0].FailureDomain, pair[1].FailureDomain} {
		t.Fatal("wrong restored endpoint or domains", accepted, domains)
	}
	// A later DA-authorized program cannot replace the earlier H3 policy.
	t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(dir, "both.json"))
	if err := recovered.Coverage.CheckPolicy(); err == nil || !strings.Contains(err.Error(), "historical recovery approval changed at H3") {
		t.Fatal("H5 coverage ignored the changed H3 program", err)
	}
}
