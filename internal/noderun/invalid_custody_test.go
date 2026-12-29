package noderun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/internal/replay"
	"github.com/metisl2/metis/internal/testsettlement"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// This gate owns every writable directory. The original two Accepted ranges
// are read only. The alternate H2-H4 task straddles their shared boundary.
func TestInvalidCandidateRelease(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires two finalized ranges")
	}
	checkCandidateRelease(t, fixture, 2, 3, 4, 2, 5, 0)
}

func TestInvalidCandidateReleaseWindow(t *testing.T) {
	fixture := os.Getenv("METIS_CUSTODY_WINDOW")
	if fixture == "" {
		t.Skip("requires the custody settlement gate")
	}
	checkCandidateRelease(t, fixture, 98, 99, 102, 100, 200, da.DefaultSignatureHistory)
}

func checkCandidateRelease(t *testing.T, fixture string, start, invalid, end, split, final, window uint64) {
	t.Helper()
	head := final
	if window != 0 {
		head += window - 1
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	root := t.TempDir()
	route, network := filepath.Join(fixture, "route.json"), filepath.Join(fixture, "source")
	local := serviceAtGenesis(t, network, HistoryArchive)
	check(local.bootstrap(ctx, filepath.Join(fixture, "history"), head))
	tail, err := jsonfile.Read[publication.Settlement](filepath.Join(fixture, "next.verified-publication.json"))
	check(err)
	sets, err := publication.VerifyFinalized(ctx, local.image, route, filepath.Join(fixture, "publication-evidence-next"), final, tail.AcceptedID, publication.ExactEndpoint)
	check(err)
	instance, facts := testsettlement.ArchiveFacts(t, fixture, sets)
	pair := testsettlement.ArchivePair(t, fixture, sets)
	write := func(path string, x any) {
		data, err := json.Marshal(x)
		check(err)
		check(os.WriteFile(path, data, 0600))
	}
	mounts, config := filepath.Join(root, "mounts.json"), filepath.Join(root, "peers.json")
	write(mounts, pair)
	check(local.node.PublishSettlement(protocol.SettlementFacts{Network: local.image.NetworkInstanceID(), Genesis: local.image.Commitments.GenesisBlockID, Instance: instance, Finalized: &tail.Accepted.BlockAnchor, FinalizedID: tail.AcceptedID, FinalizedRecords: facts}))
	target, err := jsonfile.Read[checkpoint.AcceptedRoute](route)
	check(err)
	auth := local.image.SourceAuthority()
	dest := da.SettlementTarget{ChainID: auth.Chain.ChainID.String(), GenesisHash: auth.Genesis, Address: target.Address, Instance: instance}
	archive := filepath.Join(root, "prepared")
	a, err := da.OpenArchive(archive, false)
	check(err)
	view := local.node.History()
	parent, err := view.Records().InstalledHeadAt(start - 1)
	check(err)
	p, err := a.Collect(ctx, parent, dest, local.image.Schedule, da.CollectionPolicy{Opening: view.PublishedOpening, Anchor: view.PublicationAnchor, Through: end, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) { return view.Records().InstalledRecord(h) })
	check(err)
	if p.Manifest.StartHeight != start || p.Manifest.EndHeight != end {
		t.Fatal("alternate partition", p.Manifest)
	}
	signature, err := a.PreparedInput(p.ID, invalid, da.SignatureInput)
	check(err)
	check(a.Close())
	original, err := view.Records().InstalledNativeReplay(invalid)
	check(err)
	local.retention.SignatureArchives, local.retention.SettlementRoute = pair, route
	local.retention.SignatureHistory = window
	if len(facts) != 2 || facts[0].Head.H != split || split < start || split >= end || facts[1].Head.H != final {
		t.Fatal("wrong settlement split")
	}
	for _, f := range facts {
		if f.Head.H == final && window != 0 {
			changed, err := local.maintainSignatures(ctx, true)
			check(err)
			progress, err := local.node.SignatureProgress()
			check(err)
			if changed || progress.Through != facts[0].Head.H {
				t.Fatal("signature window released too early", progress)
			}
			t.Logf("H%d retained signature watermark H%d", head, progress.Through)
			head++
			check(local.bootstrap(ctx, filepath.Join(fixture, "history"), head))
		}
		changed, err := local.maintainSignatures(ctx, true)
		check(err)
		progress, err := local.node.SignatureProgress()
		if err != nil || !changed || progress.Through != f.Head.H {
			t.Fatal("signature retirement", progress, err)
		}
	}
	t.Logf("local H%d signature watermark H%d, Prepared H%d-H%d", local.node.Head().H, final, start, end)
	check(local.node.Close())
	check(local.host.Close())
	peerNode := func(full bool) *service {
		dir := t.TempDir()
		if full {
			check(os.CopyFS(dir, os.DirFS(local.dataDir)))
		}
		s := serviceAtDataDir(t, dir, network, HistoryArchive)
		s.handlers(ctx, true)
		if !full {
			check(s.bootstrap(ctx, filepath.Join(fixture, "history"), invalid-1))
		} else if _, err := s.node.Records().InstalledRecord(invalid); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
			t.Fatal("source signatures were not retired", err)
		}
		return s
	}
	left, right, short := peerNode(true), peerNode(true), peerNode(false)
	_, err = EnsurePeerIdentity(local.dataDir)
	check(err)
	addr := func(s *service) string { return s.host.Addrs()[0].String() + "/p2p/" + s.host.ID().String() }
	seeds := []string{addr(left), addr(short), addr(right)}
	cfg := MemberFile{Role: GatewayRole, Public: true, Seeds: seeds}
	configure := func(x, y *service) {
		cfg.Archives = []string{x.host.ID().String(), y.host.ID().String()}
		write(config, cfg)
	}
	shortfall := fmt.Sprintf("native Archive %s advertised H%d below requested H%d", short.host.ID(), invalid-1, invalid)
	bin := filepath.Join(root, "metis-da")
	run := func(program string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, program, args...)
		cmd.Dir = "../.."
		return cmd.CombinedOutput()
	}
	if out, err := run("go", "build", "-tags", "metis_dev_recovery", "-o", bin, "./cmd/metis-da"); err != nil {
		t.Fatalf("build %v %s", err, out)
	}
	release := func(window string, reasons ...string) {
		t.Helper()
		out, err := run(bin, "inputs", "release", p.ID.Hex(), "--network", network, "--datadir", local.dataDir, "--archive", archive, "--node-config", config, "--route", route, "--recovery-archives", mounts, "--history.signatures", window)
		released := len(reasons) == 0
		if (err == nil) != released {
			t.Fatalf("release expected errors %q, got %v %s", reasons, err, out)
		}
		if err != nil {
			t.Logf("blocked %s", out)
			status := fmt.Sprintf("archive retains invalid candidates from H%d, %d logical bytes", invalid, len(original.AppendOriginal(nil)))
			for _, reason := range append(reasons, status) {
				if !strings.Contains(string(out), reason) {
					t.Fatalf("release missing %q in %s", reason, out)
				}
			}
		}
		inspect, err := da.OpenArchive(archive, false)
		check(err)
		defer func() { check(inspect.Close()) }()
		for kind, want := range map[da.ProverInputKind][]byte{da.SignatureInput: signature, da.InvalidCandidateInput: original.AppendOriginal(nil)} {
			data, err := inspect.PreparedInput(p.ID, invalid, kind)
			if released {
				if !errors.Is(err, da.ErrPreparedInputReleased) {
					t.Fatal("resurrected", kind, err)
				}
			} else if err != nil || len(data) == 0 || !bytes.Equal(data, want) {
				t.Fatal("lost custody", kind, err)
			}
		}
		_, err = inspect.Blob(p.ID, 0)
		check(err)
	}
	if window == 0 {
		// Tear only the published private object. The reference and the
		// signature are still pinned. Only the CLI may repair the object.
		db, err := pebble.New(archive, 16, 16, "", false)
		check(err)
		key := append([]byte{'o'}, crypto.Keccak256([]byte{byte(da.InvalidCandidateInput)}, original.AppendOriginal(nil))...)
		before, err := db.Get(key)
		check(err)
		if !bytes.Equal(before, original.AppendOriginal(nil)) {
			t.Fatal("wrong frozen object")
		}
		check(db.Put(key, []byte("torn")))
		check(db.Close())
		repair := func(peer *service, reason string) {
			t.Helper()
			output, err := run(bin, "inputs", "repair", p.ID.Hex(), "--height", strconv.FormatUint(invalid, 10), "--archive", archive, "--network", network, "--datadir", local.dataDir, "--node-config", config, "--archive-peer", peer.host.ID().String())
			if (err == nil) != (reason == "") || !strings.Contains(string(output), reason) {
				t.Fatalf("repair %s expected %q, got %v %s", peer.host.ID(), reason, err, output)
			}
			reopened, err := da.OpenArchive(archive, true)
			check(err)
			data, readErr := reopened.PreparedInput(p.ID, invalid, da.InvalidCandidateInput)
			if reason == "" {
				check(readErr)
				if !bytes.Equal(data, before) {
					t.Fatal("wrong repaired object")
				}
			} else if readErr == nil {
				t.Fatal("exposed broken input")
			}
			got, err := reopened.PreparedInput(p.ID, invalid, da.SignatureInput)
			check(err)
			if !bytes.Equal(got, signature) {
				t.Fatal("repair changed the frozen signature")
			}
			check(reopened.Close())
			t.Logf("repair %s: %s", peer.host.ID(), output)
		}
		configure(left, short)
		repair(short, shortfall)
		repair(right, "unauthorized Archive PeerID")
		// The same complete peer now has authorization but no fixed seed.
		cfg.Seeds = seeds[:2]
		configure(left, right)
		repair(right, "missing fixed Archive seed for "+right.host.ID().String())
		cfg.Seeds = seeds
		configure(left, right)
		repair(right, "")
	}
	cfg.Role = ObserverRole
	configure(left, right)
	release(strconv.FormatUint(head-end+1, 10), "prepared batch outside local signature release window")
	retention := strconv.FormatUint(max(window, 1), 10)
	prev := sets[0].Batches[0]
	file := filepath.Join(pair[1].Root, dastore.BlobKey(prev.Manifest.NetworkInstanceID, prev.BatchID, 0))
	missing, err := os.ReadFile(file)
	check(err)
	check(os.Remove(file))
	release(retention, "archive b: replay stopped at H1", prev.BatchID.Hex(), "blob 0", file, "no such file or directory")
	check(os.WriteFile(file, missing, 0600))
	configure(left, left)
	release(retention, fmt.Sprintf("invalid or duplicate archive identity %q", left.host.ID().String()))
	configure(left, short)
	release(retention, shortfall, fmt.Sprintf("Archive %s missing or mismatched invalid candidate at H%d", short.host.ID(), invalid))
	configure(left, right)
	release(retention)
	release(retention)
	n, err := node.OpenNodeContext(ctx, local.dataDir, local.image)
	check(err)
	defer func() { check(n.Close()) }()
	_, err = recoveryarchive.VerifyPair(ctx, local.image, route, pair, facts[len(facts)-1], n.History(), n.HaltFromRecovery)
	check(err)
	readers, closePeers, err := OpenArchivePeers(ctx, n, local.dataDir, config, "")
	check(err)
	defer func() { check(closePeers()) }()
	if len(readers) != 2 {
		t.Fatal("archive count")
	}
	for id, read := range readers {
		got, err := read(ctx, original.Public())
		check(err)
		if !got.Equal(original) {
			t.Fatal("missing original", id)
		}
		t.Logf("DA a,b H%d-H%d across H%d/H%d Accepted, H%d after release from %s: %d original bytes", start, end, facts[0].Head.H, final, invalid, id, len(got.AppendOriginal(nil)))
	}
}

func TestHistoricalPenaltyApproval(t *testing.T) {
	work := os.Getenv("METIS_PENALTY_PROGRAMS")
	if work == "" {
		t.Skip("requires the penalty-programs deployment")
	}
	ctx := t.Context()
	s := serviceAtGenesis(t, filepath.Join(work, "source"), HistoryArchive)
	target, err := jsonfile.Read[publication.Settlement](filepath.Join(work, "next.verified-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	ranges, err := publication.VerifyFinalized(ctx, s.image, filepath.Join(work, "route.json"), filepath.Join(work, "publication-evidence-next"), 5, target.AcceptedID, publication.ExactEndpoint)
	if err != nil || len(ranges) != 2 || ranges[0].Accepted.H != 3 || !ranges[0].NativeOnly() || ranges[1].NativeOnly() {
		t.Fatal("wrong program boundaries", err)
	}
	evidence, err := ranges[1].FinalizedEvidence()
	if err != nil {
		t.Fatal(err)
	}
	open := func(dir string) *node.Node {
		n, err := node.OpenNodeContext(ctx, filepath.Join(work, dir), s.image)
		if err != nil {
			t.Fatal(dir, err)
		}
		return n
	}
	verify := func(n *node.Node, firstPublic bool) {
		t.Helper()
		for _, h := range []uint64{3, 5} {
			r, err := n.Records().InstalledReplay(h)
			if _, ok := r.Native(); err != nil || ok == (firstPublic || h == 5) {
				t.Fatal("native coverage", h, err)
			}
		}
	}
	t.Run("signed and online overlap", func(t *testing.T) {
		checkPenaltyOverlap(t, work, s, ranges)
	})
	n := open("both")
	verify(n, true)
	t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(work, "history-approval.json"))
	if err = n.BindRecoveredRange(ctx, evidence, target.AcceptedID); err == nil || !strings.Contains(err.Error(), "approval changed at H3") {
		t.Fatal("withdrawn approval at commit", err)
	}
	if err = n.Close(); err != nil {
		t.Fatal(err)
	}
	if stale, err := node.OpenNodeContext(ctx, filepath.Join(work, "both"), s.image); err == nil {
		t.Fatal("reopened unauthorized H3", stale.Close())
	} else if !errors.Is(err, protocol.ErrMissingCandidate) {
		t.Fatal("wrong reopen failure", err)
	}
	native := open("rejudged")
	defer func() {
		if err := native.Close(); err != nil {
			t.Error(err)
		}
	}()
	verify(native, false)
}

// First restore the public penalty at H3, leaving H4/H5 available only in
// the native archive. Exercise both offline signed Batch and online proof
// installation on the same independently verified parent.
func checkPenaltyOverlap(t *testing.T, fixture string, control *service, ranges []publication.Settlement) {
	t.Helper()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	history := filepath.Join(fixture, "history")
	check(control.bootstrap(ctx, history, 5))
	dst := t.TempDir()
	_, err := replay.Signed(ctx, control.image, dst, history, history, 0, false, nil)
	check(err)
	open := func() *node.Node {
		t.Helper()
		n, err := node.OpenNodeContext(ctx, dst, control.image)
		check(err)
		return n
	}
	mount := testsettlement.ArchivePair(t, fixture, ranges)[0].Root
	check(os.CopyFS(filepath.Join(mount, "history"), os.DirFS(filepath.Join(fixture, "updates"))))
	n := open()
	_, err = recoveryarchive.RestoreSettlement(ctx, control.image, mount, n, ranges[0])
	check(err)
	parent := n.Head()
	installed, err := n.Records().InstalledReplay(3)
	check(err)
	if _, ok := installed.Native(); parent.H != 3 || ok {
		t.Fatal("missing installed public H3 penalty")
	}
	check(n.Close())

	batch, signed := t.TempDir(), t.TempDir()
	copyFile := func(src, dst string) {
		t.Helper()
		data, err := os.ReadFile(src)
		check(err)
		check(os.WriteFile(dst, data, 0600))
	}
	b := ranges[0].Batches[0]
	encoded, err := json.Marshal(b.Manifest)
	check(err)
	check(os.WriteFile(filepath.Join(batch, "manifest.json"), encoded, 0600))
	for i := range b.BlobVersionedHashes {
		source := filepath.Join(mount, dastore.BlobKey(b.Manifest.NetworkInstanceID, b.BatchID, i))
		copyFile(source, filepath.Join(batch, fmt.Sprintf("%d.blob", i)))
	}
	for h := uint64(1); h <= parent.H; h++ {
		name := fmt.Sprintf("%d.ssz", h)
		copyFile(filepath.Join(history, name), filepath.Join(signed, name))
	}
	var output bytes.Buffer
	resume := func() error {
		output.Reset()
		return replay.SignedBatch(ctx, &output, control.image, dst, history, signed, batch, true)
	}
	// The native predicate must consume the independently supplied witness.
	generation, err := storage.ReplayGeneration(dst)
	check(err)
	witness := filepath.Join(signed, "3.witness.rlp")
	check(os.WriteFile(witness, []byte{0xc0}, 0600))
	if err := resume(); !errors.Is(err, replay.ErrCandidate) || output.Len() != 0 {
		t.Fatal("invalid native witness reported a verified height", err, output.String())
	}
	still, err := storage.ReplayGeneration(dst)
	check(err)
	if still != generation {
		t.Fatal("failed signed overlap replaced installed generation")
	}
	// The original H.ssz-only Batch workflow can use the local parent ledger.
	check(os.Remove(witness))
	check(resume())
	copyFile(filepath.Join(history, "3.witness.rlp"), witness)
	check(resume())
	reports := json.NewDecoder(&output)
	for h := uint64(1); h <= parent.H; h++ {
		var got protocol.Head
		check(reports.Decode(&got))
		want, err := control.node.Records().InstalledHeadAt(h)
		check(err)
		if got != want {
			t.Fatal("wrong signed Batch head", h)
		}
	}
	n = open()
	defer func() { check(n.Close()) }()
	installed, err = n.Records().InstalledReplay(3)
	check(err)
	if _, ok := installed.Native(); ok || n.Head() != parent {
		t.Fatal("signed overlap changed the installed penalty")
	}

	j, err := da.InstalledSignatureJournal(ctx, 3, 5, 1, control.image.Schedule, control.node.Records())
	check(err)
	id := common.Hash{1}
	proof := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: id, VerifyingKeyID: id, FormatID: id, PublicValues: j.Bytes(), Proof: []byte{9}}
	load := func(h uint64) (node.EvidenceHeight, error) {
		r, err := control.node.Records().InstalledNativeReplay(h)
		if err != nil {
			return node.EvidenceHeight{}, err
		}
		b, err := control.node.ExportBundle(h)
		return node.EvidenceHeight{Record: r, Source: b.Source, Witness: b.Witness}, err
	}
	t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(fixture, "history-approval.json"))
	if err = n.InstallSignatureRange(ctx, historyFixtureVerifier{j}, &proof, load); !errors.Is(err, protocol.ErrMissingCandidate) || n.Head() != parent || n.Halted() {
		t.Fatal("revoked H3 penalty accepted with a signed native suffix", n.Head().H, err)
	}
	covered, err := n.History().SignatureEvidence(3)
	check(err)
	if covered != nil {
		t.Fatal("refused range published coverage")
	}
	t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(fixture, "both.json"))
	check(n.InstallSignatureRange(ctx, historyFixtureVerifier{j}, &proof, load))
	if n.Head() != control.node.Head() {
		t.Fatal("authorized native suffix head differs")
	}
	covered, err = n.History().SignatureEvidence(3)
	check(err)
	if covered == nil {
		t.Fatal("verified range did not publish coverage")
	}
}

// H99 was installed without any private candidate, so its locally retained
// public transition cannot serve as a native execution witness.
func TestInvalidCandidateNativeWitness(t *testing.T) {
	fixture := os.Getenv("METIS_CUSTODY_WINDOW")
	if fixture == "" {
		t.Skip("requires the custody settlement gate")
	}
	dir := t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	check(os.CopyFS(dir, os.DirFS(filepath.Join(fixture, "da-recovered"))))
	s := serviceAtDataDir(t, dir, filepath.Join(fixture, "source"), HistoryArchive)
	history, err := os.OpenRoot(filepath.Join(fixture, "history"))
	check(err)
	defer func() { check(history.Close()) }()
	b, err := storage.ReadReplayBundle(history, 99)
	check(err)
	r, err := protocol.DecodeRecord(b.Record)
	check(err)
	f, err := r.NativeReplay()
	check(err)
	view := s.node.History()
	cursor, err := view.ArchiveCursorAt(ctx, 98)
	check(err)
	installed, err := s.node.Records().InstalledReplay(99)
	check(err)
	if _, ok := installed.Native(); ok || !installed.Public().Equal(f.Public()) {
		t.Fatal("expected a public local replay and a full native archive record")
	}
	want, err := s.node.Records().InstalledHeadAt(99)
	check(err)
	remote := b
	remote.Record = nil // The Archive retained F and the witness after signature pruning.
	checked, err := s.replayInstalledWitness(ctx, cursor, &f, remote, nil)
	check(err)
	if checked.Head != want {
		t.Fatal("native archive verification differs from the installed public H99")
	}
	if _, err := installed.RequireNative(); !errors.Is(err, protocol.ErrMissingCandidate) {
		t.Fatal("used the public penalty as a native archive record")
	}
	damaged := f.AppendOriginal(nil)
	damaged[0] ^= 1
	if _, err := installed.Public().OpenNative(damaged); err == nil {
		t.Fatal("accepted a different native candidate for H99")
	}
	if got, _, err := s.node.ExportReplayPart(99, 0); !errors.Is(err, protocol.ErrMissingCandidate) {
		check(err)
		_, verifyErr := view.CheckReplayBundle(ctx, cursor, &f, got)
		t.Errorf("served %d bytes from the public transition as a native witness, verifier returned %v", len(got.Witness), verifyErr)
	}
	head := s.node.Head()
	// Two independently collected, equally valid openings can have
	// different prefetch sets. Cross the segmented storage boundary.
	var w consensus.Witness
	check(rlp.DecodeBytes(b.Witness, &w))
	for i := range storage.WitnessSegmentBytes / params.MaxCodeSizeAmsterdam {
		w.EL.Codes[string(bytes.Repeat([]byte{byte(i)}, params.MaxCodeSizeAmsterdam))] = struct{}{}
	}
	large := b
	large.Witness, err = rlp.EncodeToBytes(&w)
	check(err)
	check(s.node.RestoreCandidate(ctx, 99, large))
	_, index, err := s.node.ExportReplayPart(99, 0)
	check(err)
	if index.Length != uint64(len(large.Witness)) {
		t.Fatal("missing segmented witness")
	}
	check(s.node.RestoreCandidate(ctx, 99, b))
	got, index, err := s.node.ExportReplayPart(99, 0)
	check(err)
	if index.Length != 0 {
		t.Fatal("obsolete segment index after restoring the smaller witness", index.Length)
	}
	if len(got.Record) != 0 || !bytes.Equal(got.Witness, b.Witness) || s.node.Head() != head {
		t.Fatal("restored witness, signature status or installed head changed")
	}
	next, err := s.node.History().CheckReplayBundle(ctx, cursor, &f, got)
	check(err)
	if next.Head != want {
		t.Fatal("witness did not recover H99")
	}
}
