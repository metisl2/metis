package noderun

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	gethmetrics "github.com/ethereum/go-ethereum/metrics"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/proofverify"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Compare the exact same three heights and execution inputs on loopback.
// Time only the transfers and installation, with both endpoints in this process.
func TestHistoryEvidenceCosts(t *testing.T) {
	ctx := t.Context()
	src := unpackHistory(t, "consensus")
	for _, mode := range []string{"native", "proof", "finalized", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			sender := serviceAtGenesis(t, testGenesis, "")
			if err := sender.bootstrap(ctx, src, 3); err != nil {
				t.Fatal(err)
			}
			sender.handlers(ctx, true)
			sender.host.Handle(p2p.HeadersByRange, sender.headerExchange().ServeRange)
			sender.retention.FinalityEvidence = t.TempDir()

			var raw [][]byte
			for h := uint64(1); h <= 3; h++ {
				record, err := sender.node.Records().InstalledRecord(h)
				if err != nil {
					t.Fatal(err)
				}
				raw = append(raw, record)
			}
			local := serviceAtGenesis(t, testGenesis, "")
			if err := local.host.Connect(ctx, peer.AddrInfo{ID: sender.host.ID(), Addrs: sender.host.Addrs()}); err != nil {
				t.Fatal(err)
			}
			var proofBytes int
			if mode == "proof" || mode == "mixed" {
				end := uint64(3)
				if mode == "mixed" {
					end = 1
				}
				proofBytes = serveCostProof(t, sender, local, end)
			}
			var view protocol.SettlementFacts
			if mode == "finalized" || mode == "mixed" {
				start, end := 1, 3
				if mode == "mixed" {
					start, end = 2, 2
				}
				view = serveCostManifest(t, sender, raw, start, end)
			}
			metrics, err := telemetry.New(ctx, telemetry.Config{}, "observer", io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			defer metrics.Close()
			local.host.SetTelemetry(metrics)
			var elapsed time.Duration
			var cpu float64
			for local.node.Head().H < 3 {
				h := local.node.Head().H
				if mode == "finalized" || mode == "mixed" && h == 1 {
					if err := local.node.PublishSettlement(view); err != nil {
						t.Fatal(err)
					}
				}
				var before, after gethmetrics.CPUStats
				gethmetrics.ReadCPUStats(&before)
				start := time.Now()
				ok, err := pullPublicPage(local, ctx, sender.host.ID())
				elapsed += time.Since(start)
				gethmetrics.ReadCPUStats(&after)
				cpu += after.LocalTime - before.LocalTime
				if err != nil || !ok {
					t.Fatal("history sync", h, err)
				}
			}
			if local.node.Head() != sender.node.Head() {
				t.Fatal("different installed head")
			}
			for h := uint64(1); h <= 3; h++ {
				_, err := local.node.Records().InstalledRecord(h)
				native := mode == "native" || mode == "mixed" && h == 3
				if native && err != nil || !native && !errors.Is(err, storage.ErrSignedRecordUnavailable) {
					t.Fatal("wrong authentication path", h, err)
				}
				s, f, err := local.node.History().EvidenceCoverage(h)
				wantProof := mode == "proof" || mode == "mixed" && h == 1
				wantFinal := mode == "finalized" || mode == "mixed" && h == 2
				if err != nil || (s.Start != 0) != wantProof || (f.Start != 0) != wantFinal {
					t.Fatal("incorrect evidence coverage", h, s, f, err)
				}
			}
			in := testutil.ToFloat64(metrics.Payload.WithLabelValues("inbound"))
			out := testutil.ToFloat64(metrics.Payload.WithLabelValues("outbound"))
			if in == 0 || out == 0 {
				t.Fatal("missing application traffic", in, out)
			}
			t.Logf("H1-H3 inbound=%.0f B outbound=%.0f B wall=%s process_cpu=%.3f s proof_envelope=%d B", in, out, elapsed, cpu, proofBytes)
		})
	}
}

func serveCostProof(t *testing.T, sender, local *service, end uint64) int {
	t.Helper()
	ctx := t.Context()
	id := common.Hash{1}
	schedule := sender.image.Schedule
	j, err := da.InstalledSignatureJournal(ctx, 1, end, 1, schedule, sender.node.Records())
	if err != nil {
		t.Fatal(err)
	}
	a := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: id, VerifyingKeyID: id, FormatID: id, PublicValues: j.Bytes(), Proof: []byte{9}}
	wire, err := protocol.MarshalSSZ(&a)
	if err != nil {
		t.Fatal(err)
	}

	local.proofConfig = proofverify.SignatureRoutes{{NetworkInstanceID: j.NetworkInstanceID, ProtocolVersion: j.ProtocolVersion, SignatureProofVersion: 1, ProgramID: id, VerifyingKeyID: id, FormatID: id, MaxProofBytes: 1}}
	local.proofVerifier = historyFixtureVerifier{j}
	if err := sender.node.InstallSignatureRange(ctx, local.proofVerifier, &a, nil); err != nil {
		t.Fatal(err)
	}
	return len(wire)
}

func serveCostManifest(t *testing.T, sender *service, raw [][]byte, start, end int) protocol.SettlementFacts {
	t.Helper()
	id := common.Hash{1}
	schedule := sender.image.Schedule
	pub, err := sender.node.History().InstalledPublication(uint64(start - 1))
	if err != nil || pub == nil {
		t.Fatal("missing parent publication", err)
	}
	m, _, err := da.BuildBatch(raw[start-1:end], schedule, pub.AnchorRoot, sender.node.SourceInput)
	if err != nil {
		t.Fatal(err)
	}
	// The Accepted record carries the commitment to the settled Batches, not a Batch's ID.
	batch, err := da.SettledManifests{m}.ID()
	if err != nil {
		t.Fatal(err)
	}
	wire, err := m.ABIEncode()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sender.retention.FinalityEvidence, batch.Hex()+".manifest.abi"), wire, 0600); err != nil {
		t.Fatal(err)
	}
	view := protocol.SettlementFacts{Network: m.NetworkInstanceID, Genesis: sender.image.Commitments.GenesisBlockID, Instance: id}
	for _, h := range []int{start - 1, end} {
		if h == 0 {
			continue
		}
		head, err := sender.node.Records().InstalledHeadAt(uint64(h))
		if err != nil {
			t.Fatal(err)
		}
		box, err := sender.node.InstalledOutbox(head)
		if err != nil {
			t.Fatal(err)
		}
		f := protocol.FinalizedRange{Head: head.BlockAnchor(), ID: common.Hash{byte(h)}, RegisteredID: id, Outbox: &box}
		if h == end {
			f.BatchCommitment = batch
		}
		view.FinalizedRecords = append(view.FinalizedRecords, f)
		view.Finalized, view.FinalizedID = new(head.BlockAnchor()), f.ID
	}
	return view
}
