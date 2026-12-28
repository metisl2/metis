package node

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestPinnedReplaySourceHandoff(t *testing.T) {
	dir := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, dir)
	data := t.TempDir()
	n := installed(t, data, image)
	if err := n.ReplayDirectory(t.Context(), dir, 2, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "3.ssz"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	open := r.Open
	parent, target := n.source.parentRoot, open.PublicationPlan
	archive := n.OpenL1Archive(0)
	if has, err := archive.HasWitness(parent, target); err != nil || has || parent == target {
		t.Fatal("expected H2 proof only in Replay", err)
	}
	if err := n.pinL1Source(open); err != nil {
		t.Fatal(err)
	}
	if err := n.pinValidatorSource(open.Context()); err != nil {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(data, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	archive = n.OpenL1Archive(0)
	before := n.Head()
	var validator, auction bool
	if err := archive.ReconcilePins(before.H, func(h, attempt uint64) (bool, error) {
		if h != open.Height {
			t.Fatal("wrong pin height", h)
		}
		validator = validator || attempt == 0
		auction = auction || attempt == open.Attempt
		return true, nil
	}); err != nil || !validator || !auction {
		t.Fatal("missing durable reservations after restart", validator, auction, err)
	}
	// Expire every unpinned candidate, excluding the fallback of another
	// parent. The journal's protected copy must be independently usable.
	later := time.Now().Add(time.Hour)
	if err := archive.Prune(later, time.Second, before.H, image.GenesisAnchorRoot()); err != nil {
		t.Fatal(err)
	}
	witness, ok, err := archive.Witness(parent, target)
	if !ok || err != nil {
		t.Fatal("active pin lost during rolling expiry", err)
	}
	var proof l1source.History
	if err := json.Unmarshal(witness, &proof); err != nil {
		t.Fatal(err)
	}
	candidate, err := proof.Successor(image.SourceAuthority(), n.source.parent)
	if err != nil {
		t.Fatal(err)
	}
	if root, err := image.UpdateRoot(open.Context(), candidate); err != nil || root != target {
		t.Fatal("reserved candidate differs from signed plan", err)
	}
	if err := n.ReplayDirectory(t.Context(), dir, 4, nil); err != nil {
		t.Fatal(err)
	}
	if err := archive.Prune(later, time.Second, n.Head().H, n.source.parentRoot); err != nil {
		t.Fatal(err)
	}
	if has, err := archive.HasWitness(parent, target); err != nil || has {
		t.Fatal("completed signing reservation prevented rolling expiry", err)
	}
	if has, err := n.HasNativeSource(2); err != nil || !has {
		t.Fatal("rolling expiry erased Replay", err)
	}
}

func TestHistoryReleaseDuties(t *testing.T) {
	dir := archivedSourceDirectory(t)
	n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, dir))
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), dir, 3, nil); err != nil {
		t.Fatal(err)
	}
	if err := n.checkHistoryDuties(1, 2); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{storage.PendingExecutionRootKey, storage.PendingRecordKey, rangeIntentKey, rangeProgressKey} {
		if err := n.cl.Put([]byte(key), []byte{1}); err != nil {
			t.Fatal(err)
		}
		if err := n.checkHistoryDuties(1, 2); err == nil {
			t.Fatal("installation failed to protect histories", key)
		}
		if err := n.cl.Delete([]byte(key)); err != nil {
			t.Fatal(err)
		}
	}
	n.observed = &protocol.SignedHeader{}
	if err := n.checkHistoryDuties(1, 2); err == nil {
		t.Fatal("active signed header did not hold historical candidate")
	}
	n.observed = nil
	owner := common.Hash{7}
	if err := n.PinSignatureRange(owner, 2, 3); err != nil {
		t.Fatal(err)
	}
	if err := n.checkHistoryDuties(1, 2); err == nil {
		t.Fatal("proof job lost material")
	}
	if err := n.checkHistoryDuties(1, 1); err != nil {
		t.Fatal("unrelated pin blocks all history", err)
	}
	if err := n.ReleaseSignaturePin(owner); err != nil {
		t.Fatal(err)
	}
	if err := n.checkHistoryDuties(1, 2); err != nil {
		t.Fatal(err)
	}
}

func TestReplayEndpointBinding(t *testing.T) {
	dir := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, dir)
	path := t.TempDir()
	n := installed(t, path, image)
	if err := n.ReplayDirectory(t.Context(), dir, 5, nil); err != nil {
		t.Fatal(err)
	}
	b := n.source.parent
	if first, err := storage.CheckReplayEndpoint(n.cl, b.BeaconSlot, 4); err != nil || first != 2 {
		t.Fatal("expected H2-H4 to share the H2 endpoint", first, err)
	}
	// A retry under a later authentication version can commit a different
	// Plan for exactly the same Beacon and execution facts.
	next := *image
	start := n.Head().Time
	next.Schedule = upgradeSchedule(t, image.Execution.Timestamp, start+1, start+2)
	retry := b
	retry.AuthenticationVersion = common.Hash(next.Schedule.Rules(3).AuthenticationVersion)
	if root, err := next.AnchorRoot(retry); err != nil || root == n.source.parentRoot {
		t.Fatal("expected independent authentication versions", err)
	}
	if err := checkReplayEndpoint(&next, n.cl, retry, 6); err != nil {
		t.Fatal("rejected equivalent endpoint", err)
	}
	// H1 is committed and earlier than H2, but belongs to another slot.
	key := binary.BigEndian.AppendUint64([]byte("l1-replay-endpoint/"), b.BeaconSlot)
	if err := n.cl.Put(key, binary.BigEndian.AppendUint64(nil, 1)); err != nil {
		t.Fatal(err)
	}
	rows := n.cl.NewBatch()
	_, err := n.historyUses(t.Context(), n.fork(), rows, nil, HistoryProgress{}, HistoryArchiveReceipt{StartHeight: 1, EndHeight: 5})
	rows.Close()
	if err == nil || errors.Is(err, l1source.ErrFinalityConflict) || n.Halted() {
		t.Fatal("misdirected locator did not block local reclamation", err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	if reopened, err := OpenNodeContext(t.Context(), path, image); err == nil {
		_ = reopened.Close()
		t.Fatal("reopened with the H1 locator for H2")
	} else if errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("locator damage treated as authenticated finality conflict", err)
	}
}

func TestOverlappingRetryCoverage(t *testing.T) {
	read := func(dir, file string) *l1source.History {
		t.Helper()
		proof, err := jsonfile.Read[l1source.History](filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		return &proof
	}
	// Each ancestry descends from its own endpoint. Include the earlier
	// endpoints when connecting a farther candidate directly to Genesis.
	fromGenesis := func(chain []*l1source.History) *l1source.History {
		proof := *chain[len(chain)-1]
		for i := len(chain) - 2; i >= 0; i-- {
			prev := chain[i]
			proof.Execution = append(proof.Execution, prev.Evidence.Header)
			proof.Execution = append(proof.Execution, prev.Execution...)
			proof.Beacon = append(proof.Beacon, prev.Evidence.Light.Data.Finalized.Beacon)
			proof.Beacon = append(proof.Beacon, prev.Beacon...)
		}
		return &proof
	}
	dir := archivedSourceDirectory(t)
	first, second := read(dir, "1.history.json"), read(dir, "2.history.json")
	short := []*l1source.History{first, second}
	both := fromGenesis(short)
	extra := t.TempDir()
	testarchive.Extract(t, "testdata/overlapping-history.tar.gz", extra)
	long := []*l1source.History{read(extra, "000001.history.json"), read(extra, "000002.history.json"), read(extra, "000003.history.json")}
	for _, tc := range []struct {
		name, dir         string
		chain, proofs     []*l1source.History
		retain            uint64
		upgrade, publishA bool
	}{
		{"later candidate", dir, short, []*l1source.History{first, both}, 2, false, false},
		{"earlier candidate", dir, short, []*l1source.History{both, first}, 1, false, false},
		{"earlier than NORMAL", dir, short, []*l1source.History{both, first}, 1, false, true},
		{"new authentication", dir, short, []*l1source.History{first, first}, 2, true, false},
		{"new parent", dir, short, []*l1source.History{both, first, second}, 3, false, true},
		// G -> C, G -> A (NORMAL), A -> B. Only H1 is restored.
		{"old parent", extra, long, []*l1source.History{fromGenesis(long), long[0], long[1]}, 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := testgenesis.ApprovedFrom(t, tc.dir)
			start := img.Execution.Timestamp
			if tc.upgrade {
				img.Schedule = upgradeSchedule(t, start, start+50, start+100)
			}
			tip := img.Anchor()
			facts := l1source.ArchivedFacts{tip.Finality: tip}
			for _, proof := range tc.chain {
				next, err := proof.Successor(img.SourceAuthority(), tip)
				if err != nil {
					t.Fatal(err)
				}
				facts[next.Finality] = next
				tip = next
			}
			openTime := start + 1
			if len(tc.chain) == 3 {
				openTime = max(openTime, tip.Time+1)
			}
			v := signerWithSource(t, t.TempDir(), 1, true, img.Schedule)
			s1 := signerWithSource(t, t.TempDir(), 2, false, img.Schedule)
			s2 := signerWithSource(t, t.TempDir(), 3, false, img.Schedule)
			defer func() { _ = v.Close(); _ = s1.Close(); _ = s2.Close() }()
			fixtureFor(v).source, fixtureFor(s1).source, fixtureFor(s2).source = facts, facts, facts
			n := installed(t, t.TempDir(), img)
			defer func() { _ = n.Close() }()
			var previous *History
			for i, proof := range tc.proofs {
				if i == 1 && proof.Evidence.Light.Data.Finalized.Beacon.Slot < tc.proofs[0].Evidence.Light.Data.Finalized.Beacon.Slot {
					// A peer knows a later signed candidate, but has only A
					// as its own forward observation for the next auction.
					bundle, err := n.ExportSignedReplay(1)
					if err != nil {
						t.Fatal(err)
					}
					if err := n.Close(); err != nil {
						t.Fatal(err)
					}
					n = installed(t, t.TempDir(), img)
					if _, err = n.ReplaySigned(t.Context(), bundle, nil, nil, nil, nil); err != nil {
						t.Fatal(err)
					}
				}
				if err := n.StageHistory(proof); err != nil {
					t.Fatal(err)
				}
				if i == 1 {
					previous = n.History()
				}
				clock := testClock(openTime + uint64(i)*100)
				offer := consensus.Offer{Signer: s1, Input: protocol.Quote{BidGwei: 1}}
				if i == 1 {
					offer.Index, offer.Signer = 1, s2
				}
				kind := protocol.NoReveal
				if i == 1 && tc.publishA {
					kind = protocol.Normal
				} else {
					offer.Deliver = func(ctx context.Context, sel protocol.SignedSelection, d protocol.DeliveryRecovery) (consensus.Delivery, error) {
						deadline := sel.Selection.RevealDeadline
						if d.Notice != nil {
							deadline = d.Notice.Notice.RevealDeadline
						}
						return consensus.Delivery{WindowClosed: true}, clock.WaitUntil(ctx, deadline)
					}
				}
				raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}})
				if err != nil {
					t.Fatal(err)
				}
				r, err := protocol.DecodeRecord(raw)
				if err != nil || r.Header.Kind != uint8(kind) {
					t.Fatal("unexpected signed result", err)
				}
				endpoint := facts[proof.Evidence.Light.Data.Finalized.Beacon.Hash()]
				if want, err := img.UpdateRoot(r.Open.Context(), endpoint); err != nil || r.Open.PublicationPlan != want {
					t.Fatal("signed retry differs from the intended UPDATE", err)
				}
				if err := n.Import(t.Context(), raw); err != nil {
					t.Fatal(err)
				}
			}
			path, index := tc.chain[0], 0
			if len(tc.proofs) == 3 {
				path = tc.chain[1]
				if len(tc.chain) == 2 {
					index = 2
				}
			}
			if index >= len(path.Beacon) || index >= len(path.Execution) {
				t.Fatal("missing authenticated interior endpoint")
			}
			child := l1source.Anchor{BeaconSlot: path.Beacon[index].Slot, Finality: path.Beacon[index].Hash(), Number: path.Execution[index].Number.Uint64(), Execution: path.Execution[index].Hash()}
			checkRetryInterval(t, n, child, tc.proofs, tc.retain)
			if len(tc.chain) == 3 {
				checkDamagedRetryBound(t, n, path.Evidence.Light.Data.Finalized.Beacon.Slot, child)
			}
			if tc.retain > 1 {
				reader := previous.working(&previous.installedState, nil)
				if ok, err := reader.publishedCoverage(child); ok || err != nil {
					t.Fatal("H1 reader used a later native source", err)
				}
			}
		})
	}
}

func checkDamagedRetryBound(t *testing.T, n *Node, slot uint64, child l1source.Anchor) {
	t.Helper()
	// B's own locator is H3. Only the earlier G -> C at H1 covers
	// this point. A bound at H2 is in range but misses that proof.
	key := binary.BigEndian.AppendUint64([]byte("l1-replay-endpoint/"), slot)
	raw, err := n.cl.Get(key)
	if err != nil || len(raw) != 16 || binary.BigEndian.Uint64(raw) != 3 || binary.BigEndian.Uint64(raw[8:]) != 1 {
		t.Fatal("expected overlapping H1 and H3 locators", raw, err)
	}
	for _, damaged := range [][]byte{raw[:8], binary.BigEndian.AppendUint64(bytes.Clone(raw[:8]), 2)} {
		if err := n.cl.Put(key, damaged); err != nil {
			t.Fatal(err)
		}
		if _, err := storage.CheckReplayEndpoint(n.cl, slot, 3); err == nil || errors.Is(err, l1source.ErrFinalityConflict) {
			t.Errorf("invalid bound %x passed the installed history check: %v", damaged, err)
		}
		if ok, err := n.PublishedL1Coverage(child); ok || err == nil || errors.Is(err, l1source.ErrFinalityConflict) || errors.Is(err, consensus.ErrSafetyHalt) || n.Halted() {
			t.Errorf("damaged bound %x did not produce a local coverage error: %v, %v", damaged, ok, err)
		}
	}
	if err := n.cl.Put(key, raw); err != nil {
		t.Fatal(err)
	}
	if ok, err := n.PublishedL1Coverage(child); !ok || err != nil {
		t.Fatal("repair did not restore H1 coverage", err)
	}
}

func checkRetryInterval(t *testing.T, n *Node, child l1source.Anchor, proofs []*l1source.History, retain uint64) {
	t.Helper()
	if ok, err := n.PublishedL1Coverage(child); err != nil || !ok {
		t.Fatal("missing original coverage", ok, err)
	}
	r, err := n.Records().InstalledPublicReplay(retain)
	if err != nil {
		t.Fatal(err)
	}
	root, err := n.PublicationRoot(r.Body().BuildContext().Parent)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := n.working().sourceAnchor(root)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := proofs[retain-1].CheckCoveredEndpoint(parent, child); err != nil || !ok {
		t.Fatal("retained proof does not cover endpoint", err)
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	uses, err := n.historyUses(t.Context(), n.fork(), rows, nil, HistoryProgress{}, HistoryArchiveReceipt{StartHeight: 1, EndHeight: n.Head().H, Preserved: true})
	if err != nil || len(uses) != len(proofs) || uses[0].Plan == uses[1].Plan {
		t.Fatal("missing distinct installed UPDATEs", uses, err)
	}
	if _, err := storage.ReleaseSourceHistory(t.Context(), n.cl, rows, uses, n.source.parentRoot, false); err != nil {
		t.Fatal(err)
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	if ok, err := n.PublishedL1Coverage(child); ok || err != nil {
		t.Fatal("claimed missing interval", err)
	}
	if err := n.RestoreHistoryCoverage(retain, proofs[retain-1]); err != nil {
		t.Fatal(err)
	}
	for _, u := range uses {
		if ok, err := n.HasNativeSource(u.Height); ok != (u.Height == retain) || err != nil {
			t.Fatal("wrong direct source ownership", u.Height, err)
		}
	}
	if ok, err := n.PublishedL1Coverage(child); err != nil || !ok {
		t.Fatal("restored retry lost ancestry", err)
	}
	child.Finality[0] ^= 1
	if _, err := n.PublishedL1Coverage(child); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("restored retry missed contradiction", err)
	}
	if _, err := storage.PublishedSource(n.cl, child.BeaconSlot); !errors.Is(err, storage.ErrPublishedSourceMissing) {
		t.Fatal("retry created a publication", err)
	}
}

func TestReleasedReplayCoverage(t *testing.T) {
	dir := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, dir)
	n := installed(t, t.TempDir(), image)
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), dir, 5, nil); err != nil {
		t.Fatal(err)
	}
	first, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := first.Successor(image.SourceAuthority(), image.Anchor())
	if err != nil || a.BeaconSlot != 40 || n.source.parent.BeaconSlot != 48 {
		t.Fatal("unexpected publication vector", err)
	}
	interior := l1source.Anchor{BeaconSlot: first.Beacon[0].Slot, Finality: first.Beacon[0].Hash(), Number: first.Execution[0].Number.Uint64(), Execution: first.Execution[0].Hash()}
	conflict := interior
	conflict.Execution[0] ^= 1
	rows := n.cl.NewBatch()
	defer rows.Close()
	uses, err := n.historyUses(t.Context(), n.fork(), rows, nil, HistoryProgress{}, HistoryArchiveReceipt{StartHeight: 1, EndHeight: 5, Preserved: true})
	if err != nil || len(uses) != 4 {
		t.Fatal("original UPDATE facts", uses, err)
	}
	// Exercise just the physical release and lookup boundary. The separate
	// settlement tests own the authorization and restart checks.
	result, err := storage.ReleaseSourceHistory(t.Context(), n.cl, rows, uses, n.source.parentRoot, false)
	if err != nil || result.Released != 2 || result.Bytes == 0 || result.Retained != 0 {
		t.Fatal("wrong physical release", result, err)
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []l1source.Anchor{image.Anchor(), a, n.source.parent} {
		if ok, err := n.PublishedL1Coverage(endpoint); err != nil || !ok {
			t.Fatal("released history hid a known endpoint", endpoint.BeaconSlot, err)
		}
		endpoint.Finality[0] ^= 1
		if _, err := n.PublishedL1Coverage(endpoint); !errors.Is(err, l1source.ErrFinalityConflict) {
			t.Fatal("known contradiction became unconfirmed", err)
		}
	}
	for _, endpoint := range []l1source.Anchor{interior, conflict} {
		if ok, err := n.PublishedL1Coverage(endpoint); err != nil || ok {
			t.Fatal("gap implied ancestry or conflict", ok, err)
		}
	}
	if err := n.RestoreHistoryCoverage(1, &first); err != nil {
		t.Fatal(err)
	}
	if ok, err := n.PublishedL1Coverage(interior); err != nil || !ok {
		t.Fatal("repaired interval did not cover its ancestor", err)
	}
	if _, err := n.PublishedL1Coverage(conflict); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("repaired interval missed a contradiction", err)
	}
	stored, err := storage.ReadArchiveSource(n.cl, 1)
	if err != nil || len(stored) == 0 {
		t.Fatal(err)
	}
	var recovered l1source.History
	if err := json.Unmarshal(stored, &recovered); err != nil || !bytes.Equal(recovered.Evidence.Header.Hash().Bytes(), a.Execution[:]) {
		t.Fatal("repaired the wrong interval", err)
	}
	// Restoring G -> A has no bearing on the old gap between A and B.
	second, err := jsonfile.Read[l1source.History](filepath.Join(dir, "4.history.json"))
	if err != nil || len(second.Beacon) < 3 || len(second.Execution) < 3 || second.Beacon[2].Slot != 44 {
		t.Fatal("missing Slot 44 vector", err)
	}
	at44 := l1source.Anchor{BeaconSlot: 44, Finality: second.Beacon[2].Hash(), Number: second.Execution[2].Number.Uint64(), Execution: second.Execution[2].Hash()}
	other := at44
	other.Finality[0] ^= 1
	for _, child := range []l1source.Anchor{at44, other} {
		if ok, err := n.PublishedL1Coverage(child); err != nil || ok {
			t.Fatal("missing A -> B interval claimed Slot 44", ok, err)
		}
	}
	if err := n.RestoreHistoryCoverage(4, &second); err != nil {
		t.Fatal(err)
	}
	if ok, err := n.PublishedL1Coverage(at44); err != nil || !ok {
		t.Fatal("A -> B failed to authenticate Slot 44", err)
	}
	if _, err := n.PublishedL1Coverage(other); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("A -> B accepted conflicting Slot 44", err)
	}
	for h := uint64(2); h <= 3; h++ {
		if ok, err := n.HasNativeSource(h); err != nil || ok {
			t.Fatal("restored unrequested CL-only Source", h, err)
		}
	}
	// Conversely an independently restored CL-only retry proves the same
	// ancestry without recreating the published locator or the NORMAL link.
	rows.Reset()
	if _, err = storage.ReleaseSourceHistory(t.Context(), n.cl, rows, uses[3:], n.source.parentRoot, false); err != nil {
		t.Fatal(err)
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	if err := n.RestoreHistoryCoverage(3, &second); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.PublishedSource(n.cl, 44); !errors.Is(err, storage.ErrPublishedSourceMissing) {
		t.Fatal("CL-only proof was indexed as a publication", err)
	}
	if ok, err := n.HasNativeSource(4); err != nil || ok {
		t.Fatal("CL-only proof restored the NORMAL link", err)
	}
	if ok, err := n.PublishedL1Coverage(at44); err != nil || !ok {
		t.Fatal("CL-only A -> B failed to authenticate Slot 44", err)
	}
	if _, err := n.PublishedL1Coverage(other); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("CL-only A -> B accepted conflicting Slot 44", err)
	}
	key, raw, err := storage.ReadReferencedSource(n.cl, 3)
	if err != nil || len(raw) == 0 {
		t.Fatal("missing restored retry", err)
	}
	interval := storage.SourceInterval{Parent: uses[2].Parent, Plan: uses[2].Plan, Slot: 48, History: raw}
	for _, before := range []l1source.Anchor{interior, conflict} {
		if ok, err := n.working().intervalCoverage(before, interval); ok || err != nil {
			t.Fatal("A -> B decided an older G -> A observation", err)
		}
	}
	if err := n.cl.Put(key, stored); err != nil {
		t.Fatal(err)
	}
	if ok, err := n.PublishedL1Coverage(at44); ok || err == nil || errors.Is(err, l1source.ErrFinalityConflict) || n.Halted() {
		t.Fatal("wrong-parent local interval established a contradiction", err)
	}
	if ok, err := n.PublishedL1Coverage(n.source.parent); !ok || err != nil {
		t.Fatal("damaged retry hid an independently authenticated endpoint", err)
	}
}

// StopHistoryPruneAt is exported only to the external recovery test that
// imports both the node and its independent archive verifier.
func (n *Node) StopHistoryPruneAt(stage string, code int) {
	n.afterSync = func(boundary string) {
		if boundary == stage {
			os.Exit(code)
		}
	}
}

func TestHistoryReleaseRepairAndAudit(t *testing.T) {
	dir := archivedSourceDirectory(t)
	n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, dir))
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), dir, 3, nil); err != nil {
		t.Fatal(err)
	}
	r, err := n.Records().InstalledPublicReplay(2)
	if err != nil {
		t.Fatal(err)
	}
	plan := r.Body().BuildContext().PublicationPlan
	key := storage.SourceInputKey(plan)
	input, err := n.cl.Get(key)
	if err != nil || len(input) != 252 || plan == n.source.parentRoot {
		t.Fatal("missing unpublished CL-only candidate", err)
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	open := func(raw []byte, preserve bool) error {
		rows.Reset()
		work := n.fork()
		work.recoveredAnchors = RecoveredAnchors{plan: raw}
		_, err := n.historyUse(t.Context(), work, rows, 2, preserve, false)
		return err
	}
	bad := bytes.Clone(input)
	bad[0] ^= 1
	if err := n.cl.Put(key, bad); err != nil {
		t.Fatal(err)
	}
	if err := open(input, false); err == nil {
		t.Fatal("local mismatch was silently replaced")
	}
	if err := n.cl.Delete(key); err != nil {
		t.Fatal(err)
	}
	if err := open(bad, false); err == nil {
		t.Fatal("unauthenticated candidate staged")
	}
	if err := open(input, true); err != nil {
		t.Fatal("native History check did not use staged preimage", err)
	}
	if err := open(input, false); err != nil {
		t.Fatal(err)
	}
	if found, err := n.cl.Has(key); err != nil || found {
		t.Fatal("repair escaped the staged batch", err)
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	if got, err := n.cl.Get(key); err != nil || !bytes.Equal(got, input) {
		t.Fatal("missing authenticated repair", err)
	}

	// Exercise persistence of interval deltas separately from the release
	// decision. The same interval may be audited before its final owner leaves.
	receipt := HistoryArchiveReceipt{StartHeight: 1, EndHeight: 2, Window: 1, AcceptedID: common.Hash{1}, BatchCommitment: common.Hash{2}, Domains: [2]string{"a", "b"}}
	for i, domain := range receipt.Domains {
		receipt.Archives[i] = VerifiedArchive{NativeDomain: domain, Cursor: n.CurrentArchiveCursor()}
	}
	for i, release := range []storage.SourceRelease{
		{Released: 1, Bytes: 120, Retained: 2, Deferred: []uint64{2}},
		{Retained: 1, Deferred: []uint64{2}},
		{Released: 1, Bytes: 80},
	} {
		p, err := n.HistoryProgress()
		if err != nil {
			t.Fatal(err)
		}
		rows.Reset()
		if err := n.recordHistoryRelease(rows, p, receipt, release); err != nil {
			t.Fatal(err)
		}
		if err := rows.Write(); err != nil {
			t.Fatal(err)
		}
		want, retained, size := uint64(1), uint64(2), uint64(120)
		if i == 2 {
			want, retained, size = 2, 1, 200
		}
		p, err = n.HistoryProgress()
		if err != nil || p.Released != want || p.Retained != retained || p.Bytes != size {
			t.Fatal("audit changed cumulative counters", i, p, err)
		}
		got, err := n.HistoryArchiveReceipt(p.BatchCommitment)
		if err != nil || got == nil || got.Released != want || got.Retained != retained || got.Bytes != size {
			t.Fatal("audit lost an earlier release", i, got, err)
		}
	}
	p, err := n.HistoryProgress()
	if err != nil {
		t.Fatal(err)
	}
	p.Archives[0].NativeDomain = "other"
	corrupt, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.cl.Put([]byte(historyPruneKey), corrupt); err != nil {
		t.Fatal(err)
	}
	if _, err := n.HistoryProgress(); err == nil {
		t.Fatal("archive progress overrode the confirmed relay sources")
	}
}

func TestNativeHistoryDefersEarlierCandidate(t *testing.T) {
	dir := archivedSourceDirectory(t)
	n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, dir))
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), dir, 5, nil); err != nil {
		t.Fatal(err)
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	// H1 left an active proposal. H2..H4 are the native-only A -> B
	// retries and must all survive, even if the previous proposal expires.
	prior := HistoryProgress{Genesis: n.image.Commitments.GenesisBlockID, Through: 1, Deferred: []uint64{1}, Released: 1, Bytes: 80}
	r := HistoryArchiveReceipt{StartHeight: 2, EndHeight: 4, Window: 1, AcceptedID: common.Hash{1}, BatchCommitment: common.Hash{2}, Preserved: true}
	uses, err := n.historyUses(t.Context(), n.fork(), rows, nil, prior, r)
	if err != nil || len(uses) != 3 || uses[0].Height != 2 {
		t.Fatal("native-only interval revisited an earlier proposal", uses, err)
	}
	out, err := storage.ReleaseSourceHistory(t.Context(), n.cl, rows, uses, n.source.parentRoot, true)
	if err != nil || out.Released != 0 || out.Bytes != 0 || out.Retained != 1 {
		t.Fatal("wrong native-only physical ownership", out, err)
	}
	if err := n.recordHistoryRelease(rows, prior, r, out); err != nil {
		t.Fatal(err)
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	p, err := n.HistoryProgress()
	if err != nil || p.Released != prior.Released || p.Bytes != prior.Bytes || !slices.Equal(p.Deferred, prior.Deferred) || !p.Preserved {
		t.Fatal("prior deferred proposal was dropped or charged to native-only history", p, err)
	}
	rows.Reset()
	if err := n.recordHistoryRelease(rows, p, r, storage.SourceRelease{}); err == nil {
		t.Fatal("repeat audit changed native-only receipt")
	}
	for h := uint64(2); h <= 4; h++ {
		if raw, err := storage.ReadArchiveSource(n.cl, h); err != nil || len(raw) == 0 {
			t.Fatal("lost native-only retry", h, err)
		}
	}
	receipt, err := n.HistoryArchiveReceipt(p.BatchCommitment)
	if err != nil || receipt == nil || receipt.Released != 0 || receipt.Bytes != 0 || receipt.Retained != 1 {
		t.Fatal("native-only receipt lost a shared retained proof", receipt, err)
	}
}
