package noderun

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/pk910/dynamic-ssz/sszutils"

	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestArchiveReplayCapacity(t *testing.T) {
	t.Chdir("../..")
	for _, tc := range []struct {
		name, file       string
		heights, gasUsed uint64
	}{
		{"full-block", "full-block-interval/history.tar.gz", 6, 60_000_000},
		{"state-block", "state-block-interval/history.tar.gz", 6, 59_960_700},
		{"source", "source-history.tar.gz", 5, 0},
		{"distributed", "distributed-history.tar.gz", 15, 0},
		{"recovery", "requests/TestMaximumRecoveryRecords.json.gz", 6, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "spec/testvectors/" + tc.file
			dir := t.TempDir()
			var v struct {
				Manifest json.RawMessage
				Steps    []struct{ Record hexutil.Bytes }
			}
			if tc.name == "recovery" {
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = f.Close() }()
				z, err := gzip.NewReader(f)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = z.Close() }()
				if err := json.NewDecoder(z).Decode(&v); err != nil {
					t.Fatal(err)
				}
				manifest := filepath.Join(dir, "manifest.json")
				if err := os.WriteFile(manifest, v.Manifest, 0600); err != nil {
					t.Fatal(err)
				}
				testgenesis.FreshPackageFrom(t, manifest, "spec/genesis", developmentArtifacts)
			} else {
				testarchive.Extract(t, path, dir)
			}
			archive, full := serviceAtGenesis(t, dir, HistoryArchive), serviceAtGenesis(t, dir, HistoryFull)
			if tc.name == "recovery" {
				for _, step := range v.Steps {
					if err := archive.node.Import(t.Context(), step.Record); err != nil {
						t.Fatal(err)
					}
				}
			} else if err := archive.bootstrap(t.Context(), dir, tc.heights); err != nil {
				t.Fatal(err)
			}
			if archive.node.Head().H != tc.heights {
				t.Fatal("incomplete archive")
			}
			archive.handlers(t.Context(), false)
			archive.host.Handle(p2p.HeadersByRange, archive.headerExchange().ServeRange)
			id := archive.host.ID()
			if err := full.host.Connect(t.Context(), peer.AddrInfo{ID: id, Addrs: archive.host.Addrs()}); err != nil {
				t.Fatal(err)
			}
			if err := full.headerExchange().SyncPage(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			if full.node.Head() != archive.node.Head() {
				t.Fatal("Full and Archive installed different heads")
			}
			// The two interval archives share every height before H6. Check the
			// distinct execution headers to rule out replaying only their setup.
			if tc.gasUsed != 0 {
				header := full.node.CurrentHeader()
				if full.node.Head().E != 5 || header.GasUsed != tc.gasUsed {
					t.Fatalf("wrong boundary E%d gas %d", full.node.Head().E, header.GasUsed)
				}
			}
			if full.evidence.FirstSource != id.String() || full.evidence.FirstSourceThrough != tc.heights {
				t.Fatalf("first source = %s through H%d, want %s through H%d", full.evidence.FirstSource, full.evidence.FirstSourceThrough, id, tc.heights)
			}
			for h := uint64(1); h <= tc.heights; h++ {
				want, err := archive.node.Records().InstalledHeadAt(h)
				if err != nil {
					t.Fatal(err)
				}
				got, err := full.node.Records().InstalledHeadAt(h)
				if err != nil || got != want {
					t.Fatalf("H%d installed head differs: %v", h, err)
				}
				b, err := archive.node.ExportBundle(h)
				if err != nil {
					t.Fatal(err)
				}
				logReplayCapacity(t, h, b)
			}
		})
	}
}

// RawValue includes each field's RLP prefix. Both list envelopes also occupy bytes.
func logReplayCapacity(t *testing.T, height uint64, b storage.ReplayBundle) {
	t.Helper()
	var w struct{ Parent, Snapshot, Frontier, EL rlp.RawValue }
	var el struct{ Headers, Codes, State, Keys rlp.RawValue }
	if err := rlp.DecodeBytes(b.Witness, &w); err != nil {
		t.Fatal(err)
	}
	if err := rlp.DecodeBytes(w.EL, &el); err != nil {
		t.Fatal(err)
	}
	if rlp.ListSize(uint64(len(w.Parent)+len(w.Snapshot)+len(w.Frontier)+len(w.EL))) != uint64(len(b.Witness)) ||
		rlp.ListSize(uint64(len(el.Headers)+len(el.Codes)+len(el.State)+len(el.Keys))) != uint64(len(w.EL)) {
		t.Fatal("inconsistent witness RLP lengths")
	}
	raw, err := protocol.MarshalSSZ(&b)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 12+len(b.Record)+len(b.Witness)+len(b.Source) {
		t.Fatal("inconsistent bundle SSZ lengths")
	}
	t.Logf("H%d record=%d witness=%d source=%d ssz=%d parent=%d snapshot=%d frontier=%d el=%d headers=%d codes=%d state=%d keys=%d",
		height, len(b.Record), len(b.Witness), len(b.Source), len(raw), len(w.Parent), len(w.Snapshot), len(w.Frontier), len(w.EL), len(el.Headers), len(el.Codes), len(el.State), len(el.Keys))
}

func TestReplayBundleCapacity(t *testing.T) {
	b := storage.ReplayBundle{Record: make([]byte, 12<<20), Witness: make([]byte, storage.WitnessSegmentBytes), Source: make([]byte, 4<<20)}
	raw, err := protocol.MarshalSSZ(&b)
	if err != nil || len(raw) != (24<<20)+12 {
		t.Fatalf("maximum SSZ bundle: %d %v", len(raw), err)
	}
	var decoded storage.ReplayBundle
	if err := p2p.Decode(raw, &decoded); err != nil || len(decoded.Record) != len(b.Record) || len(decoded.Witness) != len(b.Witness) || len(decoded.Source) != len(b.Source) {
		t.Fatal("maximum bundle decode", err)
	}

	signed := storage.SignedReplay{Record: b.Record, Source: b.Source}
	wire, err := protocol.MarshalSSZ(&signed)
	if err != nil || len(wire) != (16<<20)+8 {
		t.Fatalf("maximum signed replay SSZ: %d %v", len(wire), err)
	}
	var signedDecoded storage.SignedReplay
	if err := p2p.Decode(wire, &signedDecoded); err != nil || len(signedDecoded.Record) != len(b.Record) || len(signedDecoded.Source) != len(b.Source) {
		t.Fatal("maximum signed replay decode", err)
	}

	for _, tc := range []struct {
		name   string
		bundle storage.ReplayBundle
	}{
		{"record", storage.ReplayBundle{Record: make([]byte, len(b.Record)+1)}},
		{"inline witness", storage.ReplayBundle{Witness: make([]byte, len(b.Witness)+1)}},
		{"source", storage.ReplayBundle{Source: make([]byte, len(b.Source)+1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := protocol.MarshalSSZ(&tc.bundle); !errors.Is(err, sszutils.ErrListTooBig) {
				t.Fatalf("over-limit field: %v", err)
			}
		})
	}
}
