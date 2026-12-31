package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
)

// Use a genuine registered checkpoint and EIP-1186 witnesses from the gate.
func TestAcceptedEvidenceIdentity(t *testing.T) {
	dir := os.Getenv("METIS_ACCEPTED_ARCHIVE")
	if dir == "" {
		t.Skip("requires accepted evidence archive")
	}
	route, err := jsonfile.Read[AcceptedRoute](filepath.Join(dir, "route.json"))
	if err != nil {
		t.Fatal(err)
	}
	auth, err := jsonfile.Read[l1source.Authority](filepath.Join(dir, "source", "authority.json"))
	if err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(dir, "accepted-finality")
	files, err := filepath.Glob(filepath.Join(prefix, "*.evidence.json"))
	if err != nil || len(files) == 0 {
		t.Fatal("no accepted evidence", err)
	}
	type record struct {
		file   string
		id     common.Hash
		anchor Anchor
	}
	records := make([]record, 0, len(files))
	for _, file := range files {
		names := strings.Split(filepath.Base(file), ".")
		id, checkpoint := common.HexToHash(names[0]), common.HexToHash(names[1])
		if filepath.Base(file) != id.Hex()+"."+checkpoint.Hex()+".evidence.json" {
			t.Fatalf("invalid evidence filename %s", file)
		}
		registration, err := jsonfile.Read[Registration](filepath.Join(prefix, checkpoint.Hex()+".registration.json"))
		if err != nil {
			t.Fatal(err)
		}
		anchor, err := registration.Anchor(checkpoint, HistoryV1, ApprovedRules(auth))
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, record{file, id, anchor})
	}
	// Name each check once. A Go subtest filter must never select which
	// Accepted records or alternative checkpoints a check verifies.
	for _, tc := range []struct {
		name string
		edit func(*AcceptedRoute, *AcceptedEvidence, *common.Hash, *Anchor)
	}{
		{"valid", nil},
		{"instance", func(r *AcceptedRoute, _ *AcceptedEvidence, _ *common.Hash, _ *Anchor) { r.Instance[0] ^= 1 }},
		{"network", func(r *AcceptedRoute, _ *AcceptedEvidence, _ *common.Hash, _ *Anchor) { r.Network[0] ^= 1 }},
		{"address", func(r *AcceptedRoute, _ *AcceptedEvidence, _ *common.Hash, _ *Anchor) { r.Address[0] ^= 1 }},
		{"proxy", func(r *AcceptedRoute, _ *AcceptedEvidence, _ *common.Hash, _ *Anchor) { r.ProxyCodeHash[0] ^= 1 }},
		{"slot", func(_ *AcceptedRoute, e *AcceptedEvidence, _ *common.Hash, _ *Anchor) { e.Height++ }},
		{"layout word missing", func(_ *AcceptedRoute, e *AcceptedEvidence, _ *common.Hash, _ *Anchor) {
			e.Proxy.StorageProof = e.Proxy.StorageProof[:len(e.Proxy.StorageProof)-1]
		}},
		{"accepted id", func(_ *AcceptedRoute, _ *AcceptedEvidence, id *common.Hash, _ *Anchor) { id[0] ^= 1 }},
		{"checkpoint", func(_ *AcceptedRoute, _ *AcceptedEvidence, _ *common.Hash, a *Anchor) { a.StateRoot[0] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, r := range records {
				e, err := jsonfile.Read[AcceptedEvidence](r.file)
				if err != nil {
					t.Errorf("%s: %v", r.file, err)
					continue
				}
				if len(e.Proxy.StorageProof) == 0 {
					t.Errorf("%s: missing storage proof", r.file)
					continue
				}
				approved, id, a := route, r.id, r.anchor
				if tc.edit != nil {
					tc.edit(&approved, &e, &id, &a)
				}
				head, err := a.VerifyAccepted(approved, id, e)
				if tc.edit == nil {
					if err != nil || head.H != e.Height {
						t.Errorf("%s: valid record: %+v, %v", r.file, head, err)
					}
				} else if err == nil {
					t.Errorf("%s: accepted invalid evidence", r.file)
				}
			}
		})
	}
}

func TestReorgSettlementCursor(t *testing.T) {
	dir := os.Getenv("METIS_SETTLEMENT_REORG")
	if dir == "" {
		t.Skip("requires captured Gloas branches")
	}
	route, err := jsonfile.Read[AcceptedRoute](filepath.Join(dir, "route.json"))
	if err != nil {
		t.Fatal(err)
	}
	for label, height := range map[string]uint64{"orphan": 2, "winning": 0} {
		header, err := jsonfile.Read[types.Header](filepath.Join(dir, label+".el.json"))
		if err != nil {
			t.Fatal(err)
		}
		proof, err := jsonfile.Read[AccountOpening](filepath.Join(dir, label+".proof.json"))
		if err != nil {
			t.Fatal(err)
		}
		root, err := verifyAccount(header.Root, route.Address, route.ProxyCodeHash, proof)
		if err != nil {
			t.Fatal(err)
		}
		words, err := proof.verifyStorage(root)
		if value, ok := words[word(4)]; err != nil || !ok || value != word(height) {
			t.Fatalf("%s: wrong Settlement cursor at %s: %v", label, header.Hash(), err)
		}
	}
}

func TestAcceptedEmptyOutbox(t *testing.T) {
	domain := common.Hash{3}
	var record [12]common.Hash
	record[8], record[9] = word(1), domain
	got, err := acceptedOutbox(domain, record)
	if err != nil || !got.Present || got.Identity != domain || got.Root != (common.Hash{}) || got.Count != 0 {
		t.Fatal("lost present empty checkpoint", got, err)
	}
	record[10] = word(1)
	if _, err = acceptedOutbox(domain, record); err == nil {
		t.Fatal("accepted nonzero empty root")
	}
}
