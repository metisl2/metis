package noderun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/internal/replay/settled"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

func restartAfterHalt(t *testing.T, s *service, before protocol.Head, registered peer.ID, cause error) []byte {
	t.Helper()
	if !errors.Is(cause, consensus.ErrSafetyHalt) || !s.node.Halted() {
		t.Fatalf("authenticated contradiction: halted=%t, err=%v", s.node.Halted(), cause)
	}
	if registered != "" && s.host.AllowReserve(registered, nil) {
		t.Fatal("host kept the validator route after a conflict")
	}
	if err := s.node.Close(); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNodeContext(t.Context(), s.dataDir, s.image)
	if err != nil {
		t.Fatal(err)
	}
	if !n.Halted() || n.Head() != before {
		_ = n.Close()
		t.Fatal("halt or installed head changed on restart")
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := pebble.New(filepath.Join(s.dataDir, "genesis", "cl"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := storage.ReadConflictEvidence(db)
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	return saved
}

func TestArchiveSettlementConflict(t *testing.T) {
	fixture := t.TempDir()
	testarchive.Extract(t, "testdata/settlement-conflict.tar.gz", fixture)
	evidence := filepath.Join(fixture, "publication-evidence-next")
	index, err := jsonfile.Read[publication.Index](filepath.Join(evidence, "publications.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	s := serviceAtGenesis(t, filepath.Join(fixture, "source"), "")
	route := filepath.Join(fixture, "route.json")
	prefix, err := publication.VerifyFinalized(ctx, s.image, route, evidence, 5, index.AcceptedID, publication.ExactEndpoint)
	if err != nil || len(prefix) != 2 {
		t.Fatal("verify H3/H5", err)
	}
	history := filepath.Join(fixture, "history")
	if err := s.bootstrap(ctx, history, 5); err != nil {
		t.Fatal(err)
	}
	before := s.node.Head()
	h3, err := s.node.Records().InstalledHeadAt(3)
	if err != nil || h3.BlockID != prefix[0].Accepted.BlockID || h3.ConsensusRoot == prefix[0].Accepted.ConsensusRoot || before.BlockAnchor() != prefix[1].Accepted.BlockAnchor {
		t.Fatal("fixture must disagree only at intermediate endpoint", err)
	}
	openWitnessValidator(t, s)
	registered := reserveValidatorRoute(t, s, fixture)
	target := prefix[1]
	f := protocol.FinalizedRange{ID: target.AcceptedID, Head: target.Accepted.BlockAnchor, Outbox: &target.Accepted.Outbox, BatchCommitment: target.Accepted.BatchCommitment, RegisteredID: index.RegisteredID}
	proofRoute, err := publication.ReadRoute(route, s.image)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.node.PublishSettlement(protocol.SettlementFacts{Network: s.image.NetworkInstanceID(), Genesis: s.image.Commitments.GenesisBlockID, Instance: proofRoute.Instance, Finalized: &f.Head, FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}); err != nil {
		t.Fatal(err)
	}
	pair := []da.RecoveryArchive{{Root: t.TempDir(), FailureDomain: "first"}, {Root: t.TempDir(), FailureDomain: "second"}}
	s.retention.SignatureArchives = pair
	s.retention.SettlementRoute = route
	s.retention.SignatureHistory = 0
	if changed, err := s.maintainSignatures(ctx, true); err == nil || changed || s.node.Halted() {
		t.Fatal("missing proof caused halt", err)
	}
	if err := os.CopyFS(filepath.Join(pair[0].Root, "finality"), os.DirFS(evidence)); err != nil {
		t.Fatal(err)
	}
	changed, err := s.maintainSignatures(ctx, true)
	if changed {
		t.Fatal("reclaimed after conflict")
	}
	saved := restartAfterHalt(t, s, before, registered, err)
	var proof struct {
		Proof         json.RawMessage
		Publication   publication.Settlement
		InstalledHead protocol.Head
	}
	if err := json.Unmarshal(saved, &proof); err != nil || !bytes.Contains(proof.Proof, []byte("Ranges")) || proof.InstalledHead != h3 || proof.Publication.Accepted != prefix[0].Accepted {
		t.Fatal("lost H3 proof", err)
	}
}

func openWitnessValidator(t *testing.T, s *service) {
	t.Helper()
	s.role, s.signerJournal = ValidatorRole, t.TempDir()
	key := auctionFixtureKey(t, 1)
	var err error
	s.signer, err = testkeys.Open(s.signerJournal, key.Private, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.signer.Close() })
}

func reserveValidatorRoute(t *testing.T, s *service, fixture string) peer.ID {
	t.Helper()
	validator := serviceAtGenesis(t, filepath.Join(fixture, "source"), "")
	openWitnessValidator(t, validator)
	remote := validator.host
	route, err := s.node.RouteAuthority().Sign(t.Context(), validator.signer, protocol.ValidatorRoute(), []byte(remote.ID()), wallClock{}.Now())
	if err != nil {
		t.Fatal(err)
	}
	gateway := peer.AddrInfo{ID: s.host.ID(), Addrs: s.host.Addrs()}
	if err := (p2p.Reservations{}).Ensure(t.Context(), remote, gateway, route); err != nil || !s.host.AllowReserve(remote.ID(), nil) {
		t.Fatal("validator route unavailable before archive replay", err)
	}
	return remote.ID()
}

func TestTentativeFinalityConflict(t *testing.T) {
	fixture := t.TempDir()
	testarchive.Extract(t, "testdata/settlement-conflict.tar.gz", fixture)
	ctx := t.Context()
	src := filepath.Join(fixture, "source")
	history := filepath.Join(fixture, "history")
	remote := serviceAtGenesis(t, src, HistoryArchive)
	if err := remote.bootstrap(ctx, history, 5); err != nil {
		t.Fatal(err)
	}
	foreign, err := os.ReadFile(filepath.Join(history, "1.conflict.json"))
	if err != nil {
		t.Fatal(err)
	}
	native, err := jsonfile.Read[l1source.History](filepath.Join(history, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                      string
		relay, missingPage, retry bool
	}{
		{name: "witness retry"},
		{name: "relay retry", relay: true},
		{name: "incomplete ancestry"},
		{name: "missing inline"},
		{name: "missing page", missingPage: true},
		{name: "relay missing page", relay: true, missingPage: true},
		{name: "matching source", missingPage: true, retry: true},
		{name: "invalid source", missingPage: true, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Both Archives serve the same L2 record. The first supplies an
			// authenticated sibling that cannot open its publication plan.
			sibling := foreign
			if tc.name == "incomplete ancestry" {
				var partial l1source.History
				if err := json.Unmarshal(foreign, &partial); err != nil {
					t.Fatal(err)
				}
				partial.Beacon = nil
				sibling, err = json.Marshal(partial)
				if err != nil {
					t.Fatal(err)
				}
			}
			other := serviceAtGenesis(t, src, HistoryArchive)
			var attempts, pages, fallback atomic.Int32
			other.host.ServeHistoryParts(func(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
				if part > 0 {
					pages.Add(1)
					return storage.ReplayBundle{}, storage.WitnessIndex{}, p2p.ErrMissingWitness
				}
				attempts.Add(1)
				b, err := remote.node.ExportBundle(h)
				if err != nil {
					return b, storage.WitnessIndex{}, err
				}
				switch tc.name {
				case "matching source":
				case "invalid source":
					b.Source = []byte("{}")
				default:
					b.Source = sibling
				}
				if tc.missingPage {
					b.Witness = make([]byte, storage.WitnessSegmentBytes+1)
				} else if tc.name == "missing inline" {
					b.Witness = nil
				}
				return b.TransportPart(part)
			})
			remote.host.ServeHistory(func(h uint64) (storage.ReplayBundle, error) {
				fallback.Add(1)
				return remote.node.ExportBundle(h)
			})
			s := serviceAtGenesis(t, src, "")
			cur := s.node.GenesisArchiveCursor()
			route := reserveValidatorRoute(t, s, fixture)
			var peers p2p.EvidenceSources
			client := s
			if tc.relay {
				client = serviceAtGenesis(t, src, "")
				gateway := client.host
				if err := s.host.Connect(ctx, peer.AddrInfo{ID: gateway.ID(), Addrs: gateway.Addrs()}); err != nil {
					t.Fatal(err)
				}
				gateway.ServeArchiveWitnessRelay(ctx, func(uint64) []peer.ID {
					return []peer.ID{other.host.ID(), remote.host.ID()}
				}, func(context.Context, peer.ID) error { return nil })
				peers.Relays = []peer.ID{gateway.ID()}
			}
			for _, archive := range []*service{other, remote} {
				id := archive.host.ID()
				if err := client.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: archive.host.Addrs()}); err != nil {
					t.Fatal(err)
				}
				if client == s {
					peers.Witnesses = append(peers.Witnesses, id)
				}
			}
			record, err := remote.node.Records().InstalledReplay(1)
			if err != nil {
				t.Fatal(err)
			}
			next, err := s.fetchEvidenceWitness(ctx, peers, s.node.History(), cur, &node.EvidenceHeight{Record: record})
			if attempts.Load() == 0 || fallback.Load() == 0 || tc.missingPage && pages.Load() == 0 || s.node.Head() != cur.Head {
				t.Fatalf("Archive calls %d/%d, page requests %d, installed H%d, error %v", attempts.Load(), fallback.Load(), pages.Load(), s.node.Head().H, err)
			}
			if tc.retry {
				if err != nil || next.Head.H != 1 || s.node.Halted() {
					t.Fatal("matching or invalid Source must allow Witness failover", err)
				}
				return
			}
			if next.Head != cur.Head || !errors.Is(err, l1source.ErrFinalityConflict) {
				t.Fatalf("retry lost authenticated sibling, next H%d, error %v", next.Head.H, err)
			}
			raw := restartAfterHalt(t, s, cur.Head, route, s.confirmArchiveFailure(err))
			var pair struct{ Prior, Incoming l1source.History }
			if err := json.Unmarshal(raw, &pair); err != nil {
				t.Fatal(err)
			}
			auth := s.image.SourceAuthority()
			first, err := l1source.Authenticate(auth, pair.Prior.Evidence)
			if err != nil {
				t.Fatal(err)
			}
			second, err := pair.Incoming.Successor(auth, cur.Published)
			if err != nil || first.BeaconSlot != second.BeaconSlot || first.Finality == second.Finality ||
				second.Finality != native.Evidence.Light.Data.Finalized.Beacon.Hash() {
				t.Fatal("lost authenticated sibling on retry", err)
			}
		})
	}
	for _, tc := range []struct {
		path    string
		rolling bool
	}{
		{"archive", false}, {"archive", true}, {"signed", false}, {"signed", true}, {"stage", false},
	} {
		kind := "staged"
		if tc.rolling {
			kind = "rolling"
		}
		t.Run("local "+kind+" "+tc.path, func(t *testing.T) {
			s := serviceAtGenesis(t, src, "")
			b, err := remote.node.ExportBundle(1)
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(b.Record)
			if err != nil {
				t.Fatal(err)
			}
			cur := s.node.GenesisArchiveCursor()
			if !tc.rolling {
				err = s.node.StageHistory(&native)
			} else {
				err = s.node.OpenL1Archive(0).OfferWitness(cur.Published, b.Source, s.image.AnchorRoot, time.Now())
			}
			if err != nil {
				t.Fatal(err)
			}
			b.Source = foreign
			switch tc.path {
			case "archive":
				_, _, err = s.node.History().AdvanceArchiveCursor(ctx, cur, r, b)
				if !errors.Is(err, l1source.ErrFinalityConflict) {
					t.Fatal("discarded an authenticated contradiction during download", err)
				}
				err = s.confirmArchiveFailure(err)
			case "signed":
				_, err = s.node.ReplaySigned(ctx, storage.SignedReplay{Record: b.Record, Source: b.Source}, nil, nil, nil, nil)
			case "stage":
				var incoming l1source.History
				if err := json.Unmarshal(b.Source, &incoming); err != nil {
					t.Fatal(err)
				}
				record, errRead := remote.node.Records().InstalledReplay(1)
				if errRead != nil {
					t.Fatal(errRead)
				}
				err = s.node.StageReplayHistory(&incoming, &record)
			}
			restartAfterHalt(t, s, cur.Head, "", err)
		})
	}
	for _, tc := range []struct {
		name string
		h    uint64
		file string
	}{{"resumed publication", 1, "1.conflict.json"}, {"resumed CL candidate", 2, "2.conflict.json"}} {
		t.Run(tc.name, func(t *testing.T) {
			s := serviceAtGenesis(t, src, "")
			if err := s.bootstrap(ctx, history, tc.h); err != nil {
				t.Fatal(err)
			}
			before := s.node.Head()
			r, err := s.node.Records().InstalledReplay(tc.h)
			if err != nil {
				t.Fatal(err)
			}
			incoming, err := jsonfile.Read[l1source.History](filepath.Join(history, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			slot := &incoming.Evidence.Light.Data.Finalized.Beacon
			slot.ParentRoot[0] ^= 1
			if err := s.node.CheckReplayHistory(ctx, &incoming, &r); err == nil || s.node.Halted() {
				t.Fatal("unverified replacement triggered a halt or passed", err)
			}
			slot.ParentRoot[0] ^= 1
			// The authenticated sibling contradicts the original source
			// even though it cannot match the installed L2 commitment.
			err = s.node.CheckReplayHistory(ctx, &incoming, &r)
			raw := restartAfterHalt(t, s, before, "", err)
			var pair struct{ Prior, Incoming l1source.History }
			if err := json.Unmarshal(raw, &pair); err != nil ||
				pair.Incoming.Evidence.Light.Data.Finalized.Beacon.Hash() != slot.Hash() ||
				pair.Prior.Evidence.Light.Data.Finalized.Beacon.Hash() == slot.Hash() {
				t.Fatal("wrong retained overlap evidence", err)
			}
		})
	}
	// A bad saved cursor can disagree with a genuine opening. The live
	// authority has no such contradiction.
	t.Run("untrusted cursor", func(t *testing.T) {
		s := serviceAtGenesis(t, src, "")
		cur := s.node.GenesisArchiveCursor()
		b, err := remote.node.ExportBundle(1)
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(b.Record)
		if err != nil {
			t.Fatal(err)
		}
		cur.Published, err = native.Successor(s.image.SourceAuthority(), cur.Published)
		if err != nil {
			t.Fatal(err)
		}
		cur.Published.Finality[0] ^= 1
		_, _, err = s.node.History().AdvanceArchiveCursor(ctx, cur, r, b)
		if !errors.Is(err, l1source.ErrFinalityConflict) {
			t.Fatal("cursor did not disagree", err)
		}
		if err = s.confirmArchiveFailure(err); err == nil || s.node.Halted() || errors.Is(err, consensus.ErrSafetyHalt) {
			t.Fatal("cursor authorized a halt", err)
		}
	})
	for _, tc := range []struct {
		name    string
		through uint64
		fork    string
	}{
		{"CL-only candidate", 2, "2.conflict.json"},
		{"earlier published endpoint", 4, "1.conflict.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := serviceAtGenesis(t, src, "")
			cur := s.node.GenesisArchiveCursor()
			before := cur.Head
			spool, err := os.CreateTemp(t.TempDir(), "sources-")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = spool.Close() }()
			for h := uint64(1); h <= tc.through; h++ {
				b, err := remote.node.ExportBundle(h)
				if err != nil {
					t.Fatal(err)
				}
				r, err := protocol.DecodeRecord(b.Record)
				if err != nil {
					t.Fatal(err)
				}
				parent := cur.Published.BeaconSlot
				cur, _, err = s.node.History().AdvanceArchiveCursor(ctx, cur, r, b)
				if err != nil {
					t.Fatal(h, err)
				}
				row := stagedHeight{Record: b.Record, Source: b.Source, Witness: b.Witness}
				if err := row.stage(spool, &cur, cur.Published.BeaconSlot > parent); err != nil {
					t.Fatal(err)
				}
			}
			// Source authentication precedes admission of a peer's L2 input.
			// Use an UPDATE plan for the request even when H5 was INHERIT.
			b, err := remote.node.ExportBundle(tc.through + 1)
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(b.Record)
			if err != nil {
				t.Fatal(err)
			}
			b.Source, err = os.ReadFile(filepath.Join(history, tc.fork))
			if err != nil {
				t.Fatal(err)
			}
			r.Open.PublicationPlan[0] ^= 1
			_, _, err = s.node.History().AdvanceArchiveCursor(ctx, cur, r, b)
			saved := restartAfterHalt(t, s, before, "", s.confirmArchiveFailure(err))
			var pair struct{ Prior, Incoming l1source.History }
			if err := json.Unmarshal(saved, &pair); err != nil {
				t.Fatal(err)
			}
			a, err := l1source.Authenticate(s.image.SourceAuthority(), pair.Prior.Evidence)
			if err != nil {
				t.Fatal(err)
			}
			bEnd, err := l1source.Authenticate(s.image.SourceAuthority(), pair.Incoming.Evidence)
			if err != nil || a.BeaconSlot != bEnd.BeaconSlot || a.Finality == bEnd.Finality || a.Execution != bEnd.Execution {
				t.Fatal("lost the conflicting endpoints", err)
			}
		})
	}
	installedSibling, err := os.ReadFile(filepath.Join(history, "2.conflict.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path        string
		installed   uint64
		missingPage bool
	}{
		{path: "download"},
		{path: "audit", installed: 5},
		{path: "rotation", installed: 5},
		{path: "audit", installed: 2},
		{path: "bad record", installed: 2},
		{path: "missing proof", installed: 2},
		{path: "rotation", installed: 2},
		{path: "audit", installed: 2, missingPage: true},
		{path: "rotation", installed: 2, missingPage: true},
	} {
		name := tc.path
		if tc.installed == 2 {
			name += " CL candidate"
		}
		if tc.missingPage {
			name += " missing page"
		}
		t.Run(name, func(t *testing.T) {
			var pageRequested atomic.Bool
			server := remote.host.ServeHistoryParts(func(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
				if tc.missingPage && h == 2 && part > 0 {
					pageRequested.Store(true)
					return storage.ReplayBundle{}, storage.WitnessIndex{}, p2p.ErrMissingWitness
				}
				b, idx, err := remote.node.ExportReplayPart(h, part)
				if h == 2 && len(b.Source) > 0 {
					b.Source = foreign
					if tc.installed == 2 {
						b.Source = installedSibling
						switch tc.path {
						case "bad record":
							b.Record = []byte{1}
						case "missing proof":
							b.Record = nil
						}
					}
					if tc.missingPage && err == nil {
						b.Witness = make([]byte, storage.WitnessSegmentBytes+1)
						return b.TransportPart(part)
					}
				}
				return b, idx, err
			})
			server.ServeReplayRecords(func() p2p.CanonicalReplaySource { return remote.node.History().Records() })
			s := serviceAtGenesis(t, src, "")
			if tc.installed > 0 {
				if err := s.bootstrap(ctx, history, tc.installed); err != nil {
					t.Fatal(err)
				}
			}
			before := s.node.Head()
			route := reserveValidatorRoute(t, s, fixture)
			id := remote.host.ID()
			if err := s.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: remote.host.Addrs()}); err != nil {
				t.Fatal(err)
			}
			var cause error
			switch tc.path {
			case "download":
				cause = s.pullStep(ctx, id, before, false, func(ctx context.Context, step *historyStep) error {
					return s.syncEvidenceSuffix(ctx, step, 1, 2, nil, nil)
				})
			case "audit", "bad record", "missing proof":
				_, cause = s.replayArchive(ctx, id, s.node.GenesisArchiveCursor(), tc.installed)
			case "rotation":
				_, cause = s.recoverArchiveRange(ctx, id, chainsnapshot.Trust{}, false, before)
			}
			if tc.missingPage && !pageRequested.Load() {
				t.Fatal("failed to exercise a segmented Witness transfer")
			}
			raw := restartAfterHalt(t, s, before, route, cause)
			if tc.path == "download" {
				var pair struct{ Prior, Incoming l1source.History }
				if err := json.Unmarshal(raw, &pair); err != nil {
					t.Fatal(err)
				}
				a, err := pair.Prior.Successor(s.image.SourceAuthority(), s.image.Anchor())
				if err != nil || a.Finality != native.Evidence.Light.Data.Finalized.Beacon.Hash() {
					t.Fatal("prior evidence", err)
				}
				b, err := pair.Incoming.Successor(s.image.SourceAuthority(), s.image.Anchor())
				if err != nil || a.BeaconSlot != b.BeaconSlot || a.Finality == b.Finality || a.Execution != b.Execution {
					t.Fatal("incoming proof", err)
				}
			}
		})
	}
}

// Local collection has already verified the H2 observation from Genesis.
// The download reaches it via H1, which has not been installed locally.
func TestDownloadBeyondLocalPublication(t *testing.T) {
	fixture := t.TempDir()
	testarchive.Extract(t, "testdata/settlement-conflict.tar.gz", fixture)
	src, history := filepath.Join(fixture, "source"), filepath.Join(fixture, "history")
	ctx := t.Context()
	remote := serviceAtGenesis(t, src, HistoryArchive)
	if err := remote.bootstrap(ctx, history, 2); err != nil {
		t.Fatal(err)
	}
	first, err := jsonfile.Read[l1source.History](filepath.Join(history, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	local, err := jsonfile.Read[l1source.History](filepath.Join(history, "2.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	local.Beacon = append(append(local.Beacon, first.Evidence.Light.Data.Finalized.Beacon), first.Beacon...)
	local.Execution = append(append(local.Execution, first.Evidence.Header), first.Execution...)
	encoded, err := json.Marshal(local)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := os.ReadFile(filepath.Join(history, "2.conflict.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := remote.host.ServeHistoryParts(func(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
		b, idx, err := remote.node.ExportReplayPart(h, part)
		if h == 2 && len(b.Source) > 0 {
			b.Source = foreign
		}
		return b, idx, err
	})
	server.ServeReplayRecords(func() p2p.CanonicalReplaySource { return remote.node.History().Records() })
	for _, kind := range []string{"staged", "rolling"} {
		t.Run(kind, func(t *testing.T) {
			s := serviceAtGenesis(t, src, "")
			if kind == "staged" {
				if err := s.node.StageHistory(&local); err != nil {
					t.Fatal(err)
				}
			} else if err := s.node.OpenL1Archive(0).OfferWitness(s.image.Anchor(), encoded, s.image.AnchorRoot, time.Now()); err != nil {
				t.Fatal(err)
			}
			before := s.node.Head()
			route := reserveValidatorRoute(t, s, fixture)
			id := remote.host.ID()
			if err := s.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: remote.host.Addrs()}); err != nil {
				t.Fatal(err)
			}
			cause := s.pullStep(ctx, id, before, false, func(ctx context.Context, step *historyStep) error {
				return s.syncEvidenceSuffix(ctx, step, 1, 2, nil, nil)
			})
			raw := restartAfterHalt(t, s, before, route, cause)
			var pair struct{ Prior, Incoming l1source.History }
			if err := json.Unmarshal(raw, &pair); err != nil {
				t.Fatal(err)
			}
			auth := s.image.SourceAuthority()
			a, err := pair.Prior.Successor(auth, s.image.Anchor())
			if err != nil {
				t.Fatal(err)
			}
			parent, err := first.Successor(auth, s.image.Anchor())
			if err != nil {
				t.Fatal(err)
			}
			b, err := pair.Incoming.Successor(auth, parent)
			if err != nil || a.BeaconSlot != b.BeaconSlot || a.Finality == b.Finality {
				t.Fatal("lost conflicting endpoints", err)
			}
		})
	}
}

func TestHistoryOverlapAcrossStateRotation(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	fixture := t.TempDir()
	testarchive.Extract(t, "testdata/settlement-conflict.tar.gz", fixture)
	history := filepath.Join(fixture, "history")
	s := serviceAtGenesis(t, filepath.Join(fixture, "source"), "")
	check(s.bootstrap(ctx, history, 5))
	before := s.node.Head()
	route, err := publication.ReadRoute(filepath.Join(fixture, "route.json"), s.image)
	check(err)
	index, err := jsonfile.Read[publication.Index](filepath.Join(fixture, "publication-evidence-next", "publications.json"))
	check(err)
	_, target, err := index.VerifyTarget(s.image.SourceAuthority(), route)
	check(err)
	f := protocol.FinalizedRange{Head: target.BlockAnchor, ProofConfigHash: target.ProofConfigHash, BatchCommitment: target.BatchCommitment, ID: index.AcceptedID, RegisteredID: index.RegisteredID, HistoryVersion: index.Registration.HistoryVersion, Outbox: &target.Outbox}
	check(s.node.PublishSettlement(protocol.SettlementFacts{Network: s.image.NetworkInstanceID(), Genesis: s.image.Commitments.GenesisBlockID, Instance: route.Instance, Finalized: &f.Head, FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}))
	trust := chainsnapshot.Trust{Route: route.AcceptedRoute, RegisteredID: index.RegisteredID, AcceptedID: index.AcceptedID, HistoryVersion: index.Registration.HistoryVersion}
	metrics, err := telemetry.New(ctx, telemetry.Config{}, "observer", io.Discard)
	check(err)
	defer metrics.Close()
	overlap := func() {
		t.Helper()
		// Only the height bounds are used to check supplied native History.
		batch := publication.Batch{Manifest: da.BatchManifest{StartHeight: 1, EndHeight: 4}}
		if gap := settled.CheckOverlap(metrics.Context(ctx), s.node, history, batch); gap != nil {
			t.Error(gap)
		}
		if count := testutil.ToFloat64(metrics.LedgerHeights.WithLabelValues()); count != 0 {
			t.Errorf("checking installed UPDATEs executed %.0f ledger transitions", count)
		}
	}
	overlap()
	job, err := s.node.History().PrepareStateRotation(ctx, trust, index.Registration, index.Target)
	check(err)
	defer func() { _ = job.Close() }()
	s.mu.Lock()
	cleanup, err := s.node.PublishStateRotation(ctx, job)
	s.mu.Unlock()
	check(err)
	check(cleanup())
	if s.node.Records().FirstRecord() != 1 || s.node.History().StateAnchor().H != 5 {
		t.Fatal("unexpected retained boundaries")
	}
	overlap()
	r, err := s.node.Records().InstalledReplay(2)
	check(err)
	sibling, err := jsonfile.Read[l1source.History](filepath.Join(history, "2.conflict.json"))
	check(err)
	restartAfterHalt(t, s, before, "", s.node.CheckReplayHistory(ctx, &sibling, &r))
}

func TestRejectedMountedHistory(t *testing.T) {
	ctx := t.Context()
	fixture := t.TempDir()
	testarchive.Extract(t, "testdata/settlement-conflict.tar.gz", fixture)
	source, history := filepath.Join(fixture, "source"), filepath.Join(fixture, "history")
	live, stage := serviceAtGenesis(t, source, ""), serviceAtGenesis(t, source, "")
	if err := live.bootstrap(ctx, history, 5); err != nil {
		t.Fatal(err)
	}
	if err := stage.bootstrap(ctx, history, 1); err != nil {
		t.Fatal(err)
	}
	before := live.node.Head()
	route := reserveValidatorRoute(t, live, fixture)
	record, err := live.node.Records().InstalledReplay(2)
	if err != nil {
		t.Fatal(err)
	}
	// Replaying a mount reaches H2 without the live node's CL-only
	// observation. Forward the rejected opening through the restore gap.
	check := func(data []byte) error {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "2.history.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
		cause := settled.StageHistory(stage.node, dir, &record)
		if cause == nil || stage.node.Halted() || stage.node.Head().H != 1 {
			t.Fatal("expected isolated rejection", cause)
		}
		return live.confirmArchiveFailure(&settled.Gap{Height: 2, Cause: cause})
	}
	if err := check([]byte("{}")); err == nil || live.node.Halted() || !live.host.AllowReserve(route, nil) {
		t.Fatal("malformed opening changed the live node", err)
	}
	sibling, err := os.ReadFile(filepath.Join(history, "2.conflict.json"))
	if err != nil {
		t.Fatal(err)
	}
	raw := restartAfterHalt(t, live, before, route, check(sibling))
	if !bytes.Contains(raw, []byte("Prior")) || !bytes.Contains(raw, []byte("Incoming")) {
		t.Fatal("missing authenticated pair")
	}
}

func TestMountedUpdateConflict(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	testarchive.Extract(t, "testdata/mounted-update.tar.gz", root)
	live := serviceAtGenesis(t, filepath.Join(root, "source"), "")
	history := filepath.Join(root, "history")
	check(live.bootstrap(ctx, history, 7))
	before := live.node.Head()
	routeFile := filepath.Join(root, "route.json")
	route, err := publication.ReadRoute(routeFile, live.image)
	check(err)
	evidence := filepath.Join(root, "finality")
	index, err := jsonfile.Read[publication.Index](filepath.Join(evidence, "publications.json"))
	check(err)
	id := index.Ranges[1].Accept.Topics[1]
	pubs, err := publication.VerifyFinalized(ctx, live.image, routeFile, evidence, before.H, id, publication.FinalizedPrefix)
	check(err)
	if len(pubs) != 2 {
		t.Fatal("expected the H1 and H7 endpoints")
	}
	for i, name := range []string{"first", "enabled"} {
		b := pubs[i].Batches[0]
		m, err := b.Manifest.ABIEncode()
		check(err)
		manifest := filepath.Join(root, dastore.ManifestKey(b.Manifest.NetworkInstanceID, b.BatchID))
		blob := filepath.Join(root, dastore.BlobKey(b.Manifest.NetworkInstanceID, b.BatchID, 0))
		check(os.MkdirAll(filepath.Dir(blob), 0700))
		check(os.WriteFile(manifest, m, 0600))
		check(os.Rename(filepath.Join(root, name+".blobs"), blob))
	}
	a := pubs[1].Accepted
	f := protocol.FinalizedRange{ID: id, Head: a.BlockAnchor, Outbox: &a.Outbox, RegisteredID: index.RegisteredID, HistoryVersion: index.Registration.HistoryVersion, ProofConfigHash: a.ProofConfigHash, BatchCommitment: a.BatchCommitment}
	check(live.node.PublishSettlement(protocol.SettlementFacts{Network: live.image.NetworkInstanceID(), Genesis: live.image.Commitments.GenesisBlockID, Instance: route.Instance, Finalized: &f.Head, FinalizedID: id, FinalizedRecords: []protocol.FinalizedRange{f}}))
	live.retention.SettlementRoute = routeFile
	live.retention.SignatureHistory = 0
	live.retention.SignatureArchives = []da.RecoveryArchive{{Root: root, FailureDomain: "east"}, {Root: t.TempDir(), FailureDomain: "west"}}
	// Both endpoints and the original UPDATE must pass before changing
	// just the H2 opening on the first mount.
	if _, err := recoveryarchive.Verify(ctx, live.image, routeFile, root, f, live.node); err != nil {
		t.Fatal(err)
	}
	registered := reserveValidatorRoute(t, live, root)
	original, err := os.ReadFile(filepath.Join(history, "2.history.json"))
	check(err)
	sibling, err := os.ReadFile(filepath.Join(history, "2.conflict.json"))
	check(err)
	run := func(data []byte) error {
		t.Helper()
		check(os.WriteFile(filepath.Join(history, "2.history.json"), data, 0600))
		changed, err := live.maintainSignatures(ctx, true)
		var gap *settled.Gap
		if changed || !errors.As(err, &gap) || gap.Height != 2 {
			t.Fatalf("expected H2 rejection without reclamation, changed=%t err=%v", changed, err)
		}
		return err
	}
	if err := run([]byte("{}")); errors.Is(err, consensus.ErrSafetyHalt) || live.node.Halted() || live.node.Head() != before || !live.host.AllowReserve(registered, nil) {
		t.Fatal("malformed opening changed live state", err)
	}
	raw := restartAfterHalt(t, live, before, registered, run(sibling))
	var pair struct{ Prior, Incoming l1source.History }
	check(json.Unmarshal(raw, &pair))
	for _, item := range []struct {
		saved l1source.History
		want  []byte
	}{{pair.Prior, original}, {pair.Incoming, sibling}} {
		var want l1source.History
		check(json.Unmarshal(item.want, &want))
		if !reflect.DeepEqual(item.saved, want) {
			t.Fatal("missing original or conflicting UPDATE")
		}
	}
}
