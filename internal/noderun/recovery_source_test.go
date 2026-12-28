package noderun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// An offline H2 authenticates candidate B without publishing it or making
// its native witness available for a repeated UPDATE against A.
func TestRecoveredHistoryBoundary(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires the archived two-range settlement fixture")
	}
	ctx := t.Context()
	s, _, _ := recoveredSigningPrefix(t, fixture)
	source := filepath.Join(fixture, "source")
	history := filepath.Join(fixture, "history")
	native := serviceAtGenesis(t, source, HistoryArchive)
	if err := native.bootstrap(ctx, history, 5); err != nil {
		t.Fatal(err)
	}
	first, err := jsonfile.Read[l1source.History](filepath.Join(history, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := jsonfile.Read[l1source.History](filepath.Join(history, "2.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := first.Successor(s.image.SourceAuthority(), s.image.Anchor())
	if err != nil {
		t.Fatal(err)
	}
	b, err := second.Successor(s.image.SourceAuthority(), a)
	if err != nil {
		t.Fatal(err)
	}
	checkKnown := func(child l1source.Anchor) {
		t.Helper()
		if ok, err := s.node.PublishedL1Coverage(child); !ok || err != nil {
			t.Fatal("authenticated endpoint missing", child.BeaconSlot, err)
		}
		child.AuthenticationVersion[0] ^= 1
		if ok, err := s.node.PublishedL1Coverage(child); !ok || err != nil {
			t.Fatal("different authentication version changed the endpoint", err)
		}
		child.Finality[0] ^= 1
		if _, err := s.node.PublishedL1Coverage(child); !errors.Is(err, l1source.ErrFinalityConflict) {
			t.Fatal("missed same-slot contradiction", err)
		}
	}
	checkKnown(s.image.Anchor())
	checkKnown(a)
	checkKnown(b)
	parent := s.node.SourceStatus().Published
	before := s.node.Head()
	if has, err := s.node.Records().HasWitness(2); err != nil || !has {
		t.Fatal("test requires retained execution witness", err)
	}
	if has, err := s.node.History().HasNativeSource(2); err != nil || has {
		t.Fatal("recovered candidate supplied native coverage", err)
	}
	if _, err := s.node.ExportSignedReplay(2); err == nil {
		t.Fatal("served unsigned recovered height")
	}
	if _, err := s.node.ExportBundle(2); err == nil {
		t.Fatal("served incomplete recovered bundle")
	}
	if _, _, err := s.node.ExportReplayPart(2, 0); !errors.Is(err, storage.ErrPublishedSourceMissing) {
		t.Fatal("served incomplete UPDATE base", err)
	}
	record, err := s.node.Records().InstalledReplay(2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.node.TransitionWitness(ctx, &record); err == nil {
		t.Fatal("proof input accepted a missing native source")
	}
	next, err := native.node.ExportBundle(3)
	if err != nil || len(next.Source) == 0 {
		t.Fatal("native retry missing original proof", err)
	}
	missing := next
	missing.Source = nil
	if _, err := s.node.ReplayBundle(ctx, missing, nil, nil); err == nil || s.node.Head() != before || s.node.Halted() {
		t.Fatal("recovered H2 was reused for native H3", err)
	}
	broken := second
	broken.Beacon = nil
	if err := s.node.StageHistory(&broken); err == nil || s.node.Halted() {
		t.Fatal("incomplete ancestry authorized B or caused a halt", err)
	}
	incomplete := serviceAtGenesis(t, source, "")
	native.handlers(ctx, false)
	accept := func(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult {
		return pubsub.ValidationAccept
	}
	mesh, err := native.host.JoinPublic(ctx, nil, accept, accept, accept)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mesh.Routing.Close() }()
	s.handlers(ctx, true)
	s.servePublicKeys(ctx, true)
	for _, remote := range []*service{incomplete, native} {
		if err := s.host.Connect(ctx, peer.AddrInfo{ID: remote.host.ID(), Addrs: remote.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := native.host.HistoryAvailability(ctx, s.host.ID(), p2p.AvailabilityRequest{Height: 2})
	if err != nil || page.Record.Height != 2 {
		t.Fatal("missing UPDATE hid the canonical replay record", err)
	}
	fetched, err := native.host.FetchReplayRecord(ctx, s.host.ID(), page.Record)
	if err != nil || !record.EqualInputs(fetched) {
		t.Fatal("independent replay record unavailable", err)
	}
	original, err := native.node.Records().InstalledRecord(2)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := protocol.DecodeRecord(original)
	if err != nil || len(signed.SignerKeys) == 0 {
		t.Fatal("native signer preimage unavailable", err)
	}
	signer := signed.SignerKeys[0]
	ref := protocol.KeyRecord{Algorithm: signer.Algorithm, KeyID: signer.ID(protocol.NetworkInstanceID(record.Header.NetworkInstanceID))}
	if _, err := incomplete.host.FetchPublicKeys(ctx, s.host.ID(), []protocol.KeyRecord{ref}); err == nil {
		t.Fatal("unauthorized peer received a public key")
	}
	keys, err := native.host.FetchPublicKeys(ctx, s.host.ID(), []protocol.KeyRecord{ref})
	if err != nil || len(keys) != 1 || !bytes.Equal(keys[0].PublicKey, signer.PublicKey) {
		t.Fatal("missing History hid an independent public key", err)
	}
	// Use a distinct peer per malformed manifest. A server can cache
	// its original response while transferring the witness in parts.
	encode := func(h l1source.History) []byte {
		t.Helper()
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	noExecution, noFinality := second, second
	noExecution.Execution = nil
	noFinality.Evidence.Light.Data.Branch = nil
	for _, tc := range []struct {
		name   string
		source []byte
	}{
		{"missing", nil},
		{"truncated", next.Source[:len(next.Source)-1]},
		{"empty object", []byte("{}")},
		{"wrong parent", encode(first)},
		{"missing Beacon ancestors", encode(broken)},
		{"missing execution ancestors", encode(noExecution)},
		{"missing finality branch", encode(noFinality)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cursor := s.node.CurrentArchiveCursor()
			bad := serviceAtGenesis(t, source, "")
			bad.host.ServeHistoryParts(func(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
				out, idx, err := native.node.ExportReplayPart(h, part)
				if len(out.Source) > 0 {
					out.Source = tc.source
				}
				return out, idx, err
			})
			if err := s.host.Connect(ctx, peer.AddrInfo{ID: bad.host.ID(), Addrs: bad.host.Addrs()}); err != nil {
				t.Fatal(err)
			}
			gateway := serviceAtGenesis(t, source, "")
			for _, remote := range []*service{bad, native} {
				if err := gateway.host.Connect(ctx, peer.AddrInfo{ID: remote.host.ID(), Addrs: remote.host.Addrs()}); err != nil {
					t.Fatal(err)
				}
			}
			var firstTried, secondTried atomic.Bool
			gateway.host.ServeArchiveWitnessRelay(ctx, func(h uint64) []peer.ID {
				if h != 3 {
					return nil
				}
				return []peer.ID{bad.host.ID(), native.host.ID()}
			}, func(ctx context.Context, id peer.ID) error {
				if id == bad.host.ID() {
					firstTried.Store(true)
				} else if id == native.host.ID() {
					secondTried.Store(true)
				}
				return nil
			})
			if err := s.host.Connect(ctx, peer.AddrInfo{ID: gateway.host.ID(), Addrs: gateway.host.Addrs()}); err != nil {
				t.Fatal(err)
			}
			peers := p2p.EvidenceSources{Records: []peer.ID{native.host.ID()}, Witnesses: []peer.ID{bad.host.ID()}}
			if _, err := s.fetchEvidenceHeight(ctx, peers, 3, s.node.History(), &cursor); !errors.Is(err, p2p.ErrMissingWitness) {
				t.Error("incomplete first source selected", err)
			}
			peers.Witnesses = append(peers.Witnesses, native.host.ID())
			input, err := s.fetchEvidenceHeight(ctx, peers, 3, s.node.History(), &cursor)
			if err != nil || !bytes.Equal(input.Source, next.Source) || !bytes.Equal(input.Witness, next.Witness) {
				t.Error("did not retry with complete source", err)
			}
			peers.Witnesses, peers.Relays = nil, []peer.ID{gateway.host.ID()}
			cursor = s.node.CurrentArchiveCursor()
			input, err = s.fetchEvidenceHeight(ctx, peers, 3, s.node.History(), &cursor)
			if err != nil || !bytes.Equal(input.Source, next.Source) || !bytes.Equal(input.Witness, next.Witness) || !firstTried.Load() || !secondTried.Load() {
				t.Fatal("single Gateway did not switch after the incomplete Archive", err)
			}
		})
	}
	if _, err := s.node.ReplayBundle(ctx, next, nil, nil); err != nil || s.node.SourceStatus().Published != parent {
		t.Fatal("native CL-only retry did not preserve Published", err)
	}
	if err = s.bootstrap(ctx, history, 5); err != nil || s.node.Head() != native.node.Head() {
		t.Fatal("native suffix after recovered candidate", err)
	}
	if out, err := s.node.ExportBundle(5); err != nil || len(out.Source) != 0 {
		t.Fatal("INHERIT required a source", err)
	}
	checkKnown(a)
	checkKnown(b)
	if err = s.node.StageHistory(&first); !errors.Is(err, l1source.ErrNotSuccessor) || s.node.Halted() {
		t.Fatal("A is the authenticated interval parent", err)
	}
	// The suffix's A -> B proof supplies no coverage for points inside G -> A.
	interior := l1source.Anchor{
		BeaconSlot: first.Beacon[0].Slot, Finality: first.Beacon[0].Hash(),
		Number: first.Execution[0].Number.Uint64(), Execution: first.Execution[0].Hash(),
	}
	bad := interior
	bad.Execution[0] ^= 1
	for _, child := range []l1source.Anchor{interior, bad} {
		if ok, err := s.node.PublishedL1Coverage(child); ok || err != nil {
			t.Fatal("a gap implied ancestry or conflict", err)
		}
	}
	if err := s.node.RestoreHistoryCoverage(1, &second); err == nil || s.node.Halted() {
		t.Fatal("wrong interval repaired coverage", err)
	}
	if err := s.node.RestoreHistoryCoverage(1, &first); err != nil {
		t.Fatal(err)
	}
	if err := s.node.Close(); err != nil {
		t.Fatal(err)
	}
	s = serviceAtDataDir(t, s.dataDir, source, "")
	if ok, err := s.node.PublishedL1Coverage(interior); !ok || err != nil {
		t.Fatal("lost repaired native ancestry", err)
	}
	if _, err := s.node.PublishedL1Coverage(bad); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("lost contradiction inside repaired coverage", err)
	}
	if _, err := s.node.ExportSignedReplay(1); err == nil {
		t.Fatal("restored ancestry granted a signature")
	}
	if has, err := s.node.History().HasNativeSource(2); err != nil || has {
		t.Fatal("a shared proof silently authorized a different height", err)
	}
}

// TestSnapshotNativeSuffix uses an H2 snapshot with a public-only suffix.
// Consume announcements and transport chunks from a second libp2p host.
func TestSnapshotNativeSuffix(t *testing.T) {
	run := os.Getenv("METIS_SNAPSHOT_RUN")
	if run == "" {
		t.Skip("requires snapshot-check.sh")
	}
	work := filepath.Dir(run)
	network := filepath.Join(work, "source")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	dir := t.TempDir()
	check(os.CopyFS(dir, os.DirFS(filepath.Join(run, "da-recovered"))))
	server := serviceAtDataDir(t, dir, network, HistoryArchive)
	client := serviceAtGenesis(t, network, "")
	server.handlers(ctx, true)
	check(client.host.Connect(ctx, peer.AddrInfo{ID: server.host.ID(), Addrs: server.host.Addrs()}))
	records := server.node.Records()
	if records.FirstRecord() != 3 {
		t.Fatal("snapshot record boundary")
	}
	for _, h := range []uint64{1, 2} {
		if _, err := records.InstalledReplay(h); err == nil {
			t.Fatal("historical replay before snapshot", h)
		}
	}
	root, err := os.OpenRoot(filepath.Join(work, "history"))
	check(err)
	defer func() { check(root.Close()) }()
	verify := func(end, first uint64) {
		t.Helper()
		id, err := records.BlockIDAt(end)
		check(err)
		for h := uint64(3); h <= end; h++ {
			q := p2p.AvailabilityRequest{Height: h, ViewHeight: end, ViewBlockID: id}
			page, err := client.host.HistoryAvailability(ctx, server.host.ID(), q)
			check(err)
			if page.FirstReplay != first || page.HasRawSignatures {
				t.Fatalf("H%d view H%d start %d want %d", h, end, page.FirstReplay, first)
			}
			if first == 0 || h < first {
				if page.Record != (p2p.ReplayRecordRequest{}) || page.SignatureRange != (protocol.HistoryEvidenceRange{}) || page.FinalizedRange != (protocol.HistoryEvidenceRange{}) {
					t.Fatal("announced missing material", h)
				}
				continue
			}
			got, err := client.host.FetchReplayRecord(ctx, server.host.ID(), page.Record)
			check(err)
			bundle, err := storage.ReadReplayBundle(root, h)
			check(err)
			signed, err := protocol.DecodeRecord(bundle.Record)
			check(err)
			expected, err := signed.ReplayInputs()
			check(err)
			if !got.EqualInputs(&expected) || got.PublicOnly() {
				t.Fatal("native bytes", h)
			}
		}
		t.Logf("view H%d FirstReplay=%d", end, first)
	}
	verify(5, 0)
	verify(4, 4)
	for _, h := range []uint64{3, 4} {
		proof, err := jsonfile.Read[l1source.History](filepath.Join(work, "history", fmt.Sprintf("%d.history.json", h)))
		check(err)
		check(server.node.RestoreHistoryCoverage(h, &proof))
	}
	if _, _, err := server.node.ExportReplayPart(5, 0); !errors.Is(err, protocol.ErrMissingCandidate) {
		t.Fatal("served H5 without its private execution witness", err)
	}
	// H3 has a bad SSZ envelope. Its native verification reads no private
	// execution state and the independent UPDATE proof was restored above.
	if _, _, err := server.node.ExportReplayPart(3, 0); err != nil {
		t.Fatal("lost H3 witness", err)
	}
	for _, h := range []uint64{5, 3} {
		bundle, err := storage.ReadReplayBundle(root, h)
		check(err)
		damaged := bundle
		damaged.Witness = bundle.Witness[:len(bundle.Witness)-1]
		if err := server.node.RestoreCandidate(ctx, h, damaged); err == nil {
			t.Fatal("truncated witness", h)
		}
		check(server.node.RestoreCandidate(ctx, h, bundle))
		if h == 5 {
			verify(5, 4)
		} else {
			verify(5, 3)
		}
	}
}
