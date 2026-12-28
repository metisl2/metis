package publication

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/prover"
)

// Exercise the event decoder against a real contract receipt. This development
// proof fixture covers the full carriers, signed history and ABI transcript.
func TestSettlementCapacityArchive(t *testing.T) {
	t.Run("133_positions", func(t *testing.T) { checkCapacityArchive(t, "history.tar.gz", 40, 133) })
	t.Run("256_positions", func(t *testing.T) { checkCapacityArchive(t, "history-256.tar.gz", 70, 256) })
}

func checkCapacityArchive(t *testing.T, archive string, height uint64, firstBlobs int) {
	dir := t.TempDir()
	testarchive.Extract(t, filepath.Join("../../spec/testvectors/settlement-capacity", archive), dir)
	in, err := jsonfile.Read[struct {
		Prepared                 []da.Prepared
		Target                   da.SettlementTarget
		Parent, Post             protocol.Head
		ParentOutbox, PostOutbox protocol.OutboxCheckpoint
		da.SettlementClaims
	}](filepath.Join(dir, "capacity.inputs.json"))
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := jsonfile.Read[struct {
		AcceptedID, ProofConfigHash, Checkpoint, TransactionHash common.Hash
		HistoryCheckpoint                                        checkpoint.Registration
		RegisteredHistoryVersion                                 protocol.HistoryVersion
		PublicValues                                             hexutil.Bytes
		Batches                                                  []common.Hash
		da.SettlementClaims
	}](filepath.Join(dir, "capacity.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := jsonfile.Read[types.Receipt](filepath.Join(dir, "capacity.receipt.json"))
	if err != nil || receipt.Status != types.ReceiptStatusSuccessful || receipt.TxHash != accepted.TransactionHash || len(receipt.Logs) != 1 {
		t.Fatal("invalid settlement receipt", err)
	}
	event := *receipt.Logs[0]
	start, end, before, after, p, err := acceptedRange(rangeAcceptedEvent, event)
	if err != nil || start != 1 || end != height || event.Address != in.Target.Address ||
		event.Topics[1] != accepted.AcceptedID || event.Topics[2] != in.BatchCommitment || p != accepted.ProofConfigHash {
		t.Fatal("wrong RangeAccepted identity", err)
	}
	ids, err := acceptedBatches(rangeAcceptedEvent, event)
	if err != nil || len(ids) != 2 || !slices.Equal(ids, accepted.Batches) || len(in.Prepared) != len(ids) {
		t.Fatal("wrong RangeAccepted members", err)
	}
	schedule, err := protocol.NewSchedule(protocol.ProtocolV1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	manifests := checkCapacityHistory(t, dir, in.Prepared, ids, schedule, firstBlobs)
	claims, err := manifests.Claims(schedule)
	if err != nil || claims != in.SettlementClaims || claims != accepted.SettlementClaims ||
		manifests.First().StartHeight != start || manifests.Last().EndHeight != end ||
		in.Prepared[0].Parent != in.Parent || manifests.Last().LastBlockID != in.Post.BlockID {
		t.Fatal("ordered publication claims differ", err)
	}
	historyID, err := accepted.HistoryCheckpoint.ID()
	if err != nil || historyID != accepted.Checkpoint || accepted.RegisteredHistoryVersion != accepted.HistoryCheckpoint.HistoryVersion ||
		accepted.HistoryCheckpoint.Network != in.Target.GenesisHash {
		t.Fatal("history checkpoint mismatch", err)
	}
	prefix, err := prover.ScheduleCommitment(schedule, protocol.ProtocolV1)
	if err != nil {
		t.Fatal(err)
	}
	Route := checkpoint.AcceptedRoute{Network: manifests.First().NetworkInstanceID, Instance: in.Target.Instance}
	if in.Parent.Anchor(in.ParentOutbox) != before.anchor() || in.Post.Anchor(in.PostOutbox) != after.anchor() {
		t.Fatal("wrong anchors in RangeAccepted")
	}
	record := checkpoint.VerifiedAccepted{StateAnchor: after.anchor(), BatchCommitment: claims.BatchCommitment, ProofConfigHash: p}
	if err := record.CheckID(Route, accepted.AcceptedID); err != nil {
		t.Fatal(err)
	}
	parent := checkpoint.VerifiedAccepted{StateAnchor: before.anchor()}
	journal := bytes.Join([][]byte{
		Route.Network[:], Route.Instance[:], p[:], prefix[:], claims.BatchCommitment[:], claims.ReplayCommitment[:],
		claims.RangePublicationCommitment[:], historyID[:], parent.RecordABI()[64:], record.RecordABI()[64:],
	}, nil)
	if _, err := prover.Settlement(p, prefix, journal); err != nil || !bytes.Equal(journal, accepted.PublicValues) {
		t.Fatal("reconstructed journal differs from development proof input", err)
	}
}

func checkCapacityHistory(t *testing.T, dir string, prepared []da.Prepared, ids []common.Hash, schedule protocol.Schedule, firstBlobs int) da.SettledManifests {
	t.Helper()
	published := testda.GenesisPublished(t, filepath.Join(dir, "source"))
	carriers, err := os.Open(filepath.Join(dir, "capacity.blobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = carriers.Close() }()
	var manifests da.SettledManifests
	for i, batch := range prepared {
		id, err := batch.Manifest.ID()
		if err != nil || id != batch.ID || id != ids[i] || len(batch.BlobVersionedHashes) != []int{firstBlobs, 1}[i] {
			t.Fatal("wrong prepared Batch", i, err)
		}
		blobs := make([]kzg4844.Blob, len(batch.BlobVersionedHashes))
		for j := range blobs {
			if _, err := io.ReadFull(carriers, blobs[j][:]); err != nil {
				t.Fatal(i, j, err)
			}
		}
		replayed, err := da.RecoverIndexedBatch(batch.Manifest, blobs, batch.BlobVersionedHashes, schedule, published)
		if err != nil {
			t.Fatal(i, err)
		}
		for j := range replayed {
			h := batch.Manifest.StartHeight + uint64(j)
			raw, err := os.ReadFile(filepath.Join(dir, "history", fmt.Sprintf("%d.ssz", h)))
			if err != nil {
				t.Fatal(err)
			}
			signed, err := protocol.DecodeRecord(raw)
			if err != nil || j == 0 && signed.Open.Parent != batch.Parent {
				t.Fatal("signed history", h, err)
			}
			inputs, err := signed.NativeReplay()
			if err != nil || !inputs.Public().Equal(replayed[j]) {
				t.Fatal("recovered inputs differ from signed history", h, err)
			}
		}
		manifests = append(manifests, batch.Manifest)
	}
	if n, err := carriers.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatal("trailing Blob data", err)
	}
	return manifests
}
