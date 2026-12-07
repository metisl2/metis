package l1sync

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/da"
)

func TestPublicationEvidenceRequiresAcceptedPartition(t *testing.T) {
	batchID, instance := common.Hash{1}, common.Hash{2}
	var r route
	r.Instance, r.Address = instance, common.Address{3}
	hashes := []common.Hash{{4}, {5}}
	b := batch{id: batchID, manifest: da.BatchManifest{BlobVersionedHashes: hashes}}
	entry := publicationRange{
		Accept:   types.Log{BlockNumber: 3},
		Register: types.Log{BlockNumber: 1},
	}
	carriers := make(map[l1Event]authenticatedPublication)
	for i, hash := range hashes {
		slice := []common.Hash{hash}
		offset := uint32(i)
		data, err := publicationLogArgs.Pack(offset, slice)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := publicationIDArgs.Pack(publicationDomain, instance, batchID, offset, slice)
		if err != nil {
			t.Fatal(err)
		}
		log := types.Log{BlockNumber: 2, Index: uint(i), Address: r.Address, Data: data,
			Topics: []common.Hash{daPublished, batchID, crypto.Keccak256Hash(raw)}}
		entry.Blobs = append(entry.Blobs, log)
		carriers[eventPoint(log)] = authenticatedPublication{BlobHashes: slice}
	}
	carriers[eventPoint(entry.Accept)] = authenticatedPublication{AcceptanceCoverage: []uint32{2}}
	if err := b.verifyPublicationCoverage(r, entry, carriers); err == nil || !strings.Contains(err.Error(), "differs from acceptance calldata") {
		t.Fatalf("alternate complete partition was accepted: %v", err)
	}
	carriers[eventPoint(entry.Accept)] = authenticatedPublication{AcceptanceCoverage: []uint32{1, 1}}
	selected, err := b.selectPublications(entry.Accept, []types.Log{entry.Blobs[1], entry.Blobs[0]}, []uint32{1, 1})
	if err != nil {
		t.Fatal(err)
	}
	entry.Blobs = selected
	if err := b.verifyPublicationCoverage(r, entry, carriers); err != nil {
		t.Fatalf("accepted partition rejected: %v", err)
	}
	delete(carriers, eventPoint(entry.Blobs[1]))
	if err := b.verifyPublicationCoverage(r, entry, carriers); err == nil || !strings.Contains(err.Error(), "Blob 1") {
		t.Fatalf("unverified transaction hashes were accepted: %v", err)
	}
}
