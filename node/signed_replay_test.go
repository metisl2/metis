package node

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestSignedReplayFromLocalParent(t *testing.T) {
	t.Parallel()
	dir := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, dir)
	dest := installed(t, t.TempDir(), image)
	audit := installed(t, t.TempDir(), image)
	t.Cleanup(func() {
		if err := errors.Join(dest.Close(), audit.Close()); err != nil {
			t.Error(err)
		}
	})
	archive, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archive.Close() }()
	target, err := jsonfile.Read[protocol.Head](filepath.Join(dir, "head.json"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := storage.ReadReplayBundle(archive, 1)
	if err != nil {
		t.Fatal(err)
	}
	badRecord, err := protocol.DecodeRecord(first.Record)
	if err != nil {
		t.Fatal(err)
	}
	badRecord.Signature[0] ^= 1
	badSignature, err := protocol.MarshalSSZ(badRecord)
	if err != nil {
		t.Fatal(err)
	}
	badRecord.Header.ConsensusRoot[0] ^= 1
	digest, err := protocol.SigningDigest(protocol.ResultSigning, &badRecord.Header)
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	badRecord.Signature, err = testkeys.Sign(digest[:], key)
	if err != nil {
		t.Fatal(err)
	}
	badRoot, err := protocol.MarshalSSZ(badRecord)
	if err != nil {
		t.Fatal(err)
	}
	var source l1source.History
	if err := json.Unmarshal(first.Source, &source); err != nil {
		t.Fatal(err)
	}
	source.Execution[0].ParentHash[0] ^= 1
	wrongSource, err := json.Marshal(&source)
	if err != nil {
		t.Fatal(err)
	}
	parent := dest.Head()
	for _, tc := range []struct {
		name, reason   string
		record, source []byte
	}{
		{"missing source", storage.ErrMissingRow.Error(), first.Record, nil},
		{"wrong source", "invalid execution ancestor", first.Record, wrongSource},
		{"wrong signature", "signature", badSignature, first.Source},
		{"wrong root", "result header differs from replay", badRoot, first.Source},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := dest.ReplaySigned(t.Context(), storage.SignedReplay{Record: tc.record, Source: tc.source}, nil, nil, nil, nil)
			if err == nil || !strings.Contains(err.Error(), tc.reason) || dest.Head() != parent || dest.Halted() {
				t.Fatalf("head %+v, replay error %v", dest.Head(), err)
			}
			if pending, err := storage.PendingRecord(dest.cl); err != nil || pending != nil {
				t.Fatalf("invalid input reached WAL: %v", err)
			}
		})
	}
	metrics, err := telemetry.New(t.Context(), telemetry.Config{}, "observer", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer metrics.Close()
	ctx := metrics.Context(t.Context())
	for h := uint64(1); h <= target.H; h++ {
		b, err := storage.ReadReplayBundle(archive, h)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := dest.ReplaySigned(ctx, storage.SignedReplay{Record: b.Record, Source: b.Source}, nil, nil, nil, nil); err != nil {
				t.Fatalf("H%d: %v", h, err)
			}
		}
		generated, err := dest.ExportBundle(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := audit.ReplayBundle(t.Context(), generated, nil, nil); err != nil || audit.Head() != dest.Head() {
			t.Fatalf("H%d: independently replaying generated witness: %v", h, err)
		}
	}
	if dest.Head() != target {
		t.Fatalf("Common Head = %+v, want %+v", dest.Head(), target)
	}
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]uint64)
	for _, family := range families {
		if family.GetName() != "metis_sync_stage_duration_seconds" {
			continue
		}
		for _, metric := range family.Metric {
			for _, label := range metric.Label {
				if label.GetName() == "stage" {
					counts[label.GetValue()] += metric.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	if counts["replay_local"] != target.H || counts["replay_verify"] != 0 {
		t.Fatalf("signed sync replay counts: %v", counts)
	}
}
