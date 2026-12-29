// Package testsettlement builds separate read-only recovery archives from a
// settlement fixture. Each mount starts from its own copy of the L1 evidence.
package testsettlement

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/protocol"
)

func ArchivePair(t *testing.T, fixture string, batches []publication.Settlement) []da.RecoveryArchive {
	t.Helper()
	names := []string{"first", "next"}
	if len(batches) == 1 {
		names = []string{"indexed"}
	}
	if len(names) != len(batches) {
		t.Fatal("unexpected fixture settlement count")
	}
	pair := []da.RecoveryArchive{{FailureDomain: "a", Root: t.TempDir()}, {FailureDomain: "b", Root: t.TempDir()}}
	evidence := filepath.Join(fixture, "publication-evidence-"+names[len(names)-1])
	for _, a := range pair {
		root, err := os.OpenRoot(a.Root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()
		if err := os.CopyFS(filepath.Join(a.Root, "finality"), os.DirFS(evidence)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(a.Root, "history")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("DA recovery must have no native History", err)
		}
		for j, name := range names {
			data, err := fs.ReadFile(os.DirFS(fixture), name+".blobs")
			if err != nil {
				t.Fatal(err)
			}
			for _, b := range batches[j].Batches {
				data = writeArchiveBatch(t, root, b, data)
			}
			if len(data) != 0 {
				t.Fatal("extra fixture Blob bytes")
			}
		}
	}
	return pair
}

func writeArchiveBatch(t *testing.T, root *os.Root, b publication.Batch, data []byte) []byte {
	t.Helper()
	raw, err := b.Manifest.ABIEncode()
	if err != nil {
		t.Fatal(err)
	}
	network := b.Manifest.NetworkInstanceID
	path := dastore.ManifestKey(network, b.BatchID)
	if err := root.MkdirAll(filepath.Join(filepath.Dir(path), "blobs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	const size = len(kzg4844.Blob{})
	for i := range b.BlobVersionedHashes {
		if len(data) < size {
			t.Fatal("missing fixture Blob", b.BatchID, i)
		}
		path := dastore.BlobKey(network, b.BatchID, i)
		if err := root.WriteFile(path, data[:size], 0600); err != nil {
			t.Fatal(err)
		}
		data = data[size:]
	}
	return data
}

func ArchiveFacts(t *testing.T, fixture string, batches []publication.Settlement) (instance common.Hash, facts []protocol.FinalizedRange) {
	t.Helper()
	deployment, err := jsonfile.Read[struct{ Instance common.Hash }](filepath.Join(fixture, "route.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range batches {
		checkpoint, err := jsonfile.Read[struct {
			Checkpoint struct {
				ID           common.Hash
				Registration struct{ HistoryVersion protocol.HistoryVersion }
			}
		}](filepath.Join(fixture, "window", "accepted-"+b.AcceptedID.Hex()+".json"))
		if err != nil {
			t.Fatal(err)
		}
		facts = append(facts, protocol.FinalizedRange{Head: b.Accepted.BlockAnchor, BatchCommitment: b.Accepted.BatchCommitment, ID: b.AcceptedID, RegisteredID: checkpoint.Checkpoint.ID, HistoryVersion: checkpoint.Checkpoint.Registration.HistoryVersion, Outbox: &b.Accepted.Outbox})
	}
	return deployment.Instance, facts
}

// FixedRecovery models two successful restores under an unchanging policy
// for tests of local installation, ownership and journal persistence.
func FixedRecovery(manifests ...da.BatchManifest) func(da.RecoveryArchive) (da.ArchiveRecovery, error) {
	return func(da.RecoveryArchive) (da.ArchiveRecovery, error) {
		return da.ArchiveRecovery{Manifests: manifests, CheckPolicy: func(common.Hash) error { return nil }}, nil
	}
}
