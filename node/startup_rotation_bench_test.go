//go:build metis_dev_recovery && (darwin || linux)

package node

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
)

// BenchmarkStartupRotation uses the two Accepted intervals and the first
// snapshot from the settlement fixture. Compare actual sidecar release
// with original signatures and a separate offline Accepted recovery.
// Use -benchtime=1x -count=N for independent open measurements.
func BenchmarkStartupRotation(b *testing.B) {
	root := os.Getenv("METIS_RETENTION_FIXTURE")
	if root == "" {
		b.Skip("requires settlement fixture with snapshot/")
	}
	check := func(err error) {
		b.Helper()
		if err != nil {
			b.Fatal(err)
		}
	}
	b.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(root, "recovery-approval.json"))
	history := filepath.Join(root, "history")
	img := testgenesis.ApprovedFrom(b, filepath.Join(root, "source"))
	head, err := jsonfile.Read[protocol.Head](filepath.Join(history, "head.json"))
	check(err)
	tip, err := jsonfile.Read[struct{ AcceptedID common.Hash }](filepath.Join(root, "next.accepted.json"))
	check(err)
	pubs, err := publication.VerifyFinalized(b.Context(), img, filepath.Join(root, "route.json"), filepath.Join(root, "publication-evidence-next"), head.H, tip.AcceptedID, publication.ExactEndpoint)
	check(err)
	if len(pubs) != 2 || !pubs[0].AllowsUnsigned() || !pubs[1].AllowsUnsigned() {
		b.Fatal("expected two approved settlements")
	}
	proof, err := publication.Prefix(img, pubs)
	check(err)
	for _, anchor := range pubs {
		for _, tc := range []struct {
			name    string
			release int
			offline bool
		}{{"signed", 0, false}, {"releaseFirst", 1, false}, {"releaseAll", 2, false}, {"offline", 0, true}, {"signatureProof", 0, false}} {
			var unsigned, offline uint64
			if tc.release > 0 {
				unsigned = pubs[tc.release-1].Accepted.H
			}
			if tc.offline {
				unsigned, offline = head.H, head.H
			}
			if tc.name == "signatureProof" {
				unsigned = head.H
			}
			name := fmt.Sprintf("head=%d/anchor=%d/%s/unsigned=%d", head.H, anchor.Accepted.H, tc.name, unsigned)
			b.Run(name, func(b *testing.B) {
				dir := b.TempDir()
				n := installed(b, dir, img)
				defer func() {
					if n != nil {
						if err := n.Close(); err != nil {
							b.Error(err)
						}
					}
				}()
				if tc.name == "signatureProof" {
					src := installed(b, b.TempDir(), img)
					if err := src.ReplayDirectory(b.Context(), history, head.H, nil); err != nil {
						b.Fatal(err)
					}
					v, a, load := installedTestRange(b, src, 1, head.H)
					err := n.InstallSignatureRange(b.Context(), v, &a, load)
					if err != nil {
						b.Fatal(err)
					}
					if err = src.Close(); err != nil {
						b.Fatal(err)
					}
				}
				for h := uint64(1); h <= offline; h++ {
					raw, err := os.ReadFile(filepath.Join(history, fmt.Sprintf("%d.ssz", h)))
					if err != nil {
						b.Fatal(err)
					}
					record, err := protocol.DecodeRecord(raw)
					if err != nil {
						b.Fatal(err)
					}
					r, err := record.ReplayInputs()
					if err != nil {
						b.Fatal(err)
					}
					if err := n.ApplyAcceptedReplay(b.Context(), &r); err != nil {
						b.Fatal(err)
					}
				}
				if tc.offline {
					if err := n.BindRecovery(b.Context(), proof, tip.AcceptedID); err != nil {
						b.Fatal(err)
					}
				}
				if err := n.ReplayDirectory(b.Context(), history, head.H, nil); err != nil {
					b.Fatal(err)
				}
				rotateStartupFixture(b, n, root, proof, anchor, tc.release)
				closeNode := func(b *testing.B) {
					if err := n.Close(); err != nil {
						b.Fatal(err)
					}
					n = nil
				}
				openNode := func(b *testing.B) {
					var err error
					n, err = OpenNodeContext(b.Context(), dir, img)
					if err != nil {
						b.Fatal(err)
					}
					if n.Halted() || n.Head() != head || n.StateAnchor().H != anchor.Accepted.H {
						b.Fatal("incorrect startup checkpoint, head or recovery coverage")
					}
				}
				closeNode(b)
				openNode(b)
				if n.Recovered(head.H, tip.AcceptedID) != tc.offline {
					b.Fatal("incorrect recovery coverage")
				}
				b.Run("snapshotBase", func(b *testing.B) {
					measureStartup(b, n.cl, 0, func(b *testing.B) {
						// Restore the checkpoint into a fresh cursor without
						// moving the target pinned by the other stages.
						backend := *n.installedBackend
						backend.base = nil
						var candidate Node
						candidate.installedBackend = &backend
						if err := candidate.restoreSnapshotBase(); err != nil || candidate.Head() != n.StateAnchor() {
							b.Fatalf("restore snapshot base: %v", err)
						}
					})
				})
				b.Run("reopenRecovery", func(b *testing.B) {
					measureStartup(b, n.cl, offline, func(b *testing.B) {
						if err := n.reopenRecovery(b.Context(), head); err != nil {
							b.Fatal(err)
						}
					})
				})
				b.Run("prefix", func(b *testing.B) {
					measureStartup(b, n.cl, anchor.Accepted.H, func(b *testing.B) {
						w := n.History().working(nil, new(replayCursor))
						w.restoring = &n.recovery
						checkStartupPrefix(b, n.cl, w, 0, anchor.Accepted.H, min(unsigned, anchor.Accepted.H), true)
					})
				})
				if suffix := head.H - anchor.Accepted.H; suffix != 0 {
					b.Run("replaySuffix", func(b *testing.B) {
						measureStartup(b, n.cl, suffix, func(b *testing.B) {
							work, err := n.History().replayedNode(b.Context(), anchor.Accepted.H)
							if err != nil {
								b.Fatal(err)
							}
							work.restoring = &n.recovery
							if err := work.replayTo(b.Context(), head.H, nil); err != nil || work.head != head {
								b.Fatalf("replay head mismatch: %v", err)
							}
						})
					})
				}
				closeNode(b)
				b.Run("stream", func(b *testing.B) {
					inputs := transitionInputs(b, history, head.H)
					lengths := []uint64{head.H}
					if anchor.Accepted.H == head.H && tc.name == "releaseAll" {
						// Stop inside the first interval, at its end and just across it.
						lengths = []uint64{1, 2, 3, head.H}
					}
					for _, length := range lengths {
						b.Run(fmt.Sprintf("heights=%d", length), func(b *testing.B) {
							for _, stage := range []string{"first", "repeat", "openAndExport"} {
								b.Run(stage, func(b *testing.B) {
									if b.N != 1 {
										b.Skip("use -benchtime=1x")
									}
									defer closeNode(b)
									if stage == "openAndExport" {
										measureStartup(b, nil, length, func(b *testing.B) {
											openNode(b)
											writeTransitionStream(b, n.History(), inputs[:length])
										})
										b.ReportMetric(float64(n.cl.Metrics().BlockCache.Misses), "cl-misses/op")
										return
									}
									openNode(b)
									if stage == "repeat" {
										// Warm every evidence interval, then start a new stream
										// at the original parent in the same open generation.
										writeTransitionStream(b, n.History(), inputs[:length])
									}
									measureStartup(b, n.cl, length, func(b *testing.B) {
										writeTransitionStream(b, n.History(), inputs[:length])
									})
								})
							}
						})
					}
				})
				b.Run("history", func(b *testing.B) {
					b.Run("export", func(b *testing.B) {
						if b.N != 1 {
							b.Skip("use -benchtime=1x")
						}
						inputs := transitionInputs(b, history, head.H)
						openNode(b)
						defer closeNode(b)
						view := n.History()
						measureStartup(b, n.cl, head.H, func(b *testing.B) {
							for i := range inputs {
								if err := view.WriteTransition(b.Context(), io.Discard, &inputs[i]); err != nil {
									b.Fatal(err)
								}
							}
						})
					})
					read := func(h uint64) error {
						r, err := n.History().Records().InstalledReplay(h)
						if err == nil && r.Header.Height != h {
							return fmt.Errorf("requested H%d got H%d", h, r.Header.Height)
						}
						return err
					}
					for _, stage := range []string{"first", "repeat", "sequential", "concurrent"} {
						b.Run(stage, func(b *testing.B) {
							if b.N != 1 {
								b.Skip("use -benchtime=1x")
							}
							// Go repeats the leaf, not its parent, with -count.
							openNode(b)
							defer closeNode(b)
							if stage == "repeat" {
								if err := read(1); err != nil {
									b.Fatal(err)
								}
							}
							measureStartup(b, n.cl, 0, func(b *testing.B) {
								switch stage {
								case "concurrent":
									var wg sync.WaitGroup
									for range 100 {
										wg.Go(func() {
											if err := read(1); err != nil {
												b.Error(err)
											}
										})
									}
									wg.Wait()
								case "sequential":
									for h := uint64(1); h <= head.H; h++ {
										if err := read(h); err != nil {
											b.Fatal(err)
										}
									}
								default:
									if err := read(1); err != nil {
										b.Fatal(err)
									}
								}
							})
						})
					}
				})
				b.Run("open", func(b *testing.B) {
					b.Cleanup(func() {
						if n != nil {
							closeNode(b)
						}
					})
					measureStartup(b, nil, 0, func(b *testing.B) {
						if n != nil {
							b.StopTimer()
							closeNode(b)
							b.StartTimer()
						}
						openNode(b)
					})
					b.ReportMetric(float64(n.cl.Metrics().BlockCache.Misses), "cl-misses/op")
				})
			})
		}
	}
}

// Rotate a private generation using the deployment's checkpoint proof.
// As in TestFinalizedStateRotation, supply the corresponding observer view.
func rotateStartupFixture(b testing.TB, n *Node, root string, proof *publication.Evidence, anchor publication.Settlement, release int) {
	b.Helper()
	base, err := jsonfile.Read[chainsnapshot.Base](filepath.Join(root, "snapshot", "snapshot.json"))
	if err != nil {
		b.Fatal(err)
	}
	trust, err := jsonfile.Read[chainsnapshot.Trust](filepath.Join(root, "snapshot", "trust.json"))
	if err != nil {
		b.Fatal(err)
	}
	trust.AcceptedID = anchor.AcceptedID
	load := func(id common.Hash) (publication.Index, error) {
		return publication.ReadNativeOpening(filepath.Join(root, "accepted-finality"), id, trust.RegisteredID)
	}
	n.SetFinalitySource(func(f protocol.FinalizedRange) (*publication.NativeOpening, error) {
		index, err := load(f.ID)
		return &publication.NativeOpening{Route: proof.Route(), Index: index}, err
	})
	facts := protocol.SettlementFacts{Network: trust.Route.Network, Instance: trust.Route.Instance, Genesis: n.image.Commitments.GenesisBlockID,
		CanonicalView: common.Hash{1}, SafeView: common.Hash{2}}
	for _, id := range proof.IDs() {
		v, err := proof.Interval(n.image, id)
		if err != nil {
			b.Fatal(err)
		}
		a := v.Accepted
		f := protocol.FinalizedRange{ID: id, RegisteredID: trust.RegisteredID, HistoryVersion: trust.HistoryVersion, Head: a.BlockAnchor,
			Outbox: &a.Outbox, ProofConfigHash: a.ProofConfigHash, BatchCommitment: a.BatchCommitment}
		facts.FinalizedRecords = append(facts.FinalizedRecords, f)
		facts.Finalized, facts.FinalizedID = &f.Head, id
	}
	if err := n.PublishSettlement(facts); err != nil {
		b.Fatal(err)
	}
	// Only the duplicate archive reads are simulated. Both calls return
	// the manifests from the verified publication. Certificate installation,
	// release, checkpoint rotation and subsequent startup use native checks.
	for _, f := range facts.FinalizedRecords[:release] {
		v, err := proof.Interval(n.image, f.ID)
		if err != nil {
			b.Fatal(err)
		}
		pair := []da.RecoveryArchive{{FailureDomain: "east", Root: b.TempDir()}, {FailureDomain: "west", Root: b.TempDir()}}
		coverage, err := da.VerifyRecoveryPair(pair, f, func(da.RecoveryArchive) (da.SettledManifests, error) { return v.Manifests, nil })
		if err != nil {
			b.Fatal(err)
		}
		attach, err := n.PrepareFinalizedHistory(b.Context(), v.Manifests)
		if err != nil {
			b.Fatal(err)
		}
		if err := attach(); err != nil {
			b.Fatal(err)
		}
		if err := n.PruneSignatureBatch(b.Context(), coverage, 0); err != nil {
			b.Fatal(err)
		}
	}
	opening, err := load(trust.AcceptedID)
	if err != nil {
		b.Fatal(err)
	}
	job, err := n.History().PrepareStateRotation(b.Context(), trust, base.Registration, opening.Target)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := job.Close(); err != nil {
			b.Error(err)
		}
	}()
	n.runtime.coordinator.Lock()
	cleanup, err := n.PublishStateRotation(b.Context(), job)
	n.runtime.coordinator.Unlock()
	if err != nil {
		b.Fatal(err)
	}
	if err := cleanup(); err != nil {
		b.Fatal(err)
	}
}

// Decode independent signed inputs before timing local comparison, Witness,
// publication and execution openings, and JSON encoding to a discard sink.
func transitionInputs(b testing.TB, history string, through uint64) []protocol.ReplayRecord {
	b.Helper()
	inputs := make([]protocol.ReplayRecord, through)
	for i := range inputs {
		data, err := os.ReadFile(filepath.Join(history, fmt.Sprintf("%d.ssz", i+1)))
		if err != nil {
			b.Fatal(err)
		}
		signed, err := protocol.DecodeRecord(data)
		if err != nil {
			b.Fatal(err)
		}
		inputs[i], err = signed.ReplayInputs()
		if err != nil {
			b.Fatal(err)
		}
	}
	return inputs
}

func writeTransitionStream(b *testing.B, view *History, inputs []protocol.ReplayRecord) {
	b.Helper()
	stream := view.TransitionStream()
	for i := range inputs {
		if _, err := stream.WriteTransition(b.Context(), io.Discard, &inputs[i]); err != nil {
			b.Fatal(err)
		}
	}
}
