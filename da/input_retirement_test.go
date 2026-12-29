package da

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

func TestPreparedRetirementRequiresMatchingSidecar(t *testing.T) {
	raw, heads := mixedRecords(t)
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	installed := func(h uint64) (protocol.NativeReplay, error) {
		r, err := protocol.DecodeRecord(raw[h])
		if err != nil {
			return protocol.NativeReplay{}, err
		}
		return r.NativeReplay()
	}
	for _, tc := range []struct {
		name  string
		kind  ProverInputKind
		short bool
	}{
		{"other height", SignatureInput, false},
		{"replay", ReplayInput, false},
		{"signer keys", SignerKeysInput, false},
		{"signature count", SignatureInput, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			owner := SettlementTarget{Instance: common.Hash{1}}
			policy := CollectionPolicy{Opening: testda.PublishedOpening, Through: 2, MaxWait: time.Minute}
			p, err := a.Collect(t.Context(), heads[0], owner, v1Schedule, policy, load)
			if err != nil {
				t.Fatal(err)
			}
			// An independent Batch still needs all three H2 objects.
			tail, err := a.Collect(t.Context(), heads[1], SettlementTarget{Instance: common.Hash{2}}, v1Schedule, policy, load)
			if err != nil {
				t.Fatal(err)
			}
			coverage := fixtureCoverage(p.Manifest)
			key := proverInputRef(p.ID, 1, SignatureInput)
			original, err := a.db.Get(key)
			if err != nil {
				t.Fatal(err)
			}
			var other []byte
			if tc.short {
				data, err := a.PreparedInput(p.ID, 1, SignatureInput)
				if err != nil {
					t.Fatal(err)
				}
				other = putTestInput(t, a, SignatureInput, shortSignatureSidecar(t, data))
			} else {
				other, err = a.db.Get(proverInputRef(p.ID, 2, tc.kind))
			}
			if err != nil || bytes.Equal(original, other) {
				t.Fatal("need distinct objects", err)
			}
			if err := a.db.Put(key, other); err != nil {
				t.Fatal(err)
			}
			if err := releaseFixture(a, t.Context(), p.ID, owner, coverage, installed); !errors.Is(err, errUnusableArtifact) {
				t.Error("retirement accepted a mismatched signature reference", err)
			}
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			a = reopened
			for _, kind := range []ProverInputKind{ReplayInput, SignerKeysInput, SignatureInput} {
				if _, err := a.PreparedInput(tail.ID, 2, kind); err != nil {
					t.Error("independent Batch lost H2 object", kind, err)
				}
			}
			if err := a.db.Put(key, original); err != nil {
				t.Fatal(err)
			}
			if _, err := a.PreparedInput(p.ID, 1, SignatureInput); err != nil {
				t.Fatal("failed retirement lost custody", err)
			}
			if err := releaseFixture(a, t.Context(), p.ID, owner, coverage, installed); err != nil {
				t.Fatal("retire after restoring original reference", err)
			}
			if ok, err := a.db.Has(objectKey('o', common.Hash(original))); err != nil || ok {
				t.Fatal("unshared H1 signature retained", err)
			}
			if _, err := a.PreparedInput(tail.ID, 2, SignatureInput); err != nil {
				t.Fatal("shared H2 signature lost", err)
			}
		})
	}
}

func fixtureCoverage(m BatchManifest) RecoveryCoverage {
	stable := func(common.Hash) error { return nil }
	return RecoveryCoverage{manifests: SettledManifests{m}, accepted: common.Hash{7}, domains: [2]string{"a", "b"}, checks: [2]func(common.Hash) error{stable, stable}}
}

func releaseFixture(a *Archive, ctx context.Context, id common.Hash, target SettlementTarget, coverage RecoveryCoverage, installed InstalledNativeReader) error {
	return a.ReleasePreparedInputs(ctx, id, target, installed, func(p Prepared, compare ComparePrepared) (RecoveryCoverage, error) {
		for _, domain := range coverage.domains {
			if err := compare(domain, p.Parent, func(h uint64) (protocol.PublicReplay, error) { f, err := installed(h); return f.Public(), err }); err != nil {
				return RecoveryCoverage{}, err
			}
		}
		return coverage, nil
	}, nil)
}

type failedInputCompaction struct {
	ethdb.KeyValueStore
	err error
}

func (db failedInputCompaction) Compact([]byte, []byte) error { return db.err }

// Exercise the storage boundary independently of peer selection, L1
// authentication and pruning windows. Both h3 and h5 require originals.
func TestPreparedInvalidCustody(t *testing.T) {
	raw, heads := mixedRecords(t)
	dir := t.TempDir()
	a, err := OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if a != nil {
			_ = a.Close()
		}
	}()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	full := make(map[uint64]protocol.NativeReplay)
	for h := uint64(1); h <= 5; h++ {
		r, err := protocol.DecodeRecord(raw[h])
		check(err)
		full[h], err = r.NativeReplay()
		check(err)
	}
	installed := func(h uint64) (protocol.NativeReplay, error) { return full[h], nil }
	collect := func(owner SettlementTarget, end uint64) Prepared {
		p, err := a.Collect(ctx, heads[0], owner, v1Schedule, CollectionPolicy{Opening: testda.PublishedOpening, Through: end, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
		check(err)
		return p
	}
	first, second, third := SettlementTarget{ChainID: "1"}, SettlementTarget{ChainID: "2"}, SettlementTarget{ChainID: "3"}
	p := collect(first, 5)
	if collect(second, 5).ID != p.ID {
		t.Fatal("owner changed batch")
	}
	shorter := collect(third, 3)
	pending := func(first uint64, size int) {
		t.Helper()
		from, n, err := a.PendingCandidates(ctx)
		if err != nil || from != first || n != uint64(size) {
			t.Fatalf("pending originals from H%d, %d bytes: %v", from, n, err)
		}
	}
	pending(3, len(full[3].AppendOriginal(nil))+len(full[5].AppendOriginal(nil)))
	coverage := fixtureCoverage(p.Manifest)
	coverage.domains = [2]string{"east", "west"}
	var served []byte
	release := func(batch Prepared, owner SettlementTarget, mode string) error {
		t.Helper()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		compared, read := map[string][]uint64{}, map[string][]uint64{}
		audit := func(p Prepared, compare ComparePrepared) (RecoveryCoverage, error) {
			for _, domain := range coverage.domains {
				if err := compare(domain, p.Parent, func(h uint64) (protocol.PublicReplay, error) {
					compared[domain] = append(compared[domain], h)
					f, err := installed(h)
					r := f.Public()
					if h == 3 && domain == "east" {
						switch mode {
						case "omit":
							return r, errors.New("missing height")
						case "alter":
							r = full[5].Public()
						}
					}
					return r, err
				}); err != nil {
					return RecoveryCoverage{}, err
				}
			}
			return coverage, nil
		}
		open := func(context.Context) (map[string]NativeReader, func() error, error) {
			peers := map[string]NativeReader{}
			for _, id := range []string{"left", "right"} {
				peers[id] = func(_ context.Context, r protocol.PublicReplay) (*protocol.NativeReplay, error) {
					h := r.Header().Height
					read[id] = append(read[id], h)
					f := full[h]
					if id == "left" {
						switch mode {
						case "offline":
							return nil, context.DeadlineExceeded
						case "bit":
							bad := f.AppendOriginal(nil)
							bad[0] ^= 1
							wrong, e := r.OpenNative(bad)
							return &wrong, e
						case "public":
							return nil, protocol.ErrMissingCandidate
						case "split":
							if h == 5 {
								return nil, protocol.ErrMissingCandidate
							}
						}
					} else if mode == "split" && h == 3 {
						return nil, protocol.ErrMissingCandidate
					}
					return &f, nil
				}
			}
			return peers, func() error {
				if mode == "read" {
					// The writer owns the audit. A concurrent private read must
					// finish before the handoff lock closes access to new readers.
					done := make(chan error, 1)
					go func() {
						data, err := a.PreparedInput(batch.ID, 3, InvalidCandidateInput)
						served = data
						done <- err
					}()
					return <-done
				}
				if mode == "reference" {
					ref, err := a.db.Get(proverInputRef(batch.ID, 5, InvalidCandidateInput))
					if err != nil {
						return err
					}
					return a.db.Put(proverInputRef(batch.ID, 3, InvalidCandidateInput), ref)
				}
				return nil
			}, nil
		}
		lastReads := 0
		local := func(h uint64) (protocol.NativeReplay, error) {
			if h == batch.Manifest.EndHeight {
				lastReads++
				// Two DA comparisons, then the last read under the write lock.
				if mode == "cancel" && lastReads == 3 {
					cancel()
				}
			}
			return installed(h)
		}
		err := a.ReleasePreparedInputs(ctx, batch.ID, owner, local, audit, open)
		if err == nil && batch.ID == p.ID {
			for _, d := range coverage.domains {
				if !slices.Equal(compared[d], []uint64{1, 2, 3, 4, 5}) {
					t.Fatal("incomplete comparison", compared)
				}
			}
			for _, id := range []string{"left", "right"} {
				if !slices.Equal(read[id], []uint64{3, 5}) {
					t.Fatal("incomplete native retrieval", read)
				}
			}
		}
		return err
	}
	pin := common.Hash{11}
	check(a.SetPreparedWitnessPin(p.ID, pin, true))
	if err := release(p, first, ""); err == nil {
		t.Fatal("released a pinned candidate")
	}
	check(a.SetPreparedWitnessPin(p.ID, pin, false))
	if err := release(p, first, "cancel"); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled final read closed an owner", err)
	}
	owners, err := a.inputOwners(p.ID)
	check(err)
	if !owners[first.Key()] || !owners[second.Key()] {
		t.Fatal("lost owner on cancellation")
	}
	check(release(p, first, ""))
	key := proverInputRef(p.ID, 3, InvalidCandidateInput)
	ref, err := a.db.Get(key)
	check(err)
	if err := release(p, second, "reference"); err == nil {
		t.Fatal("released after a pin changed at peer close")
	}
	check(a.db.Put(key, ref))
	for _, mode := range []string{"omit", "alter", "offline", "bit", "public", "split"} {
		if err := release(p, second, mode); err == nil {
			t.Fatal("released after", mode)
		}
		for _, h := range []uint64{3, 5} {
			got, err := a.PreparedInput(p.ID, h, InvalidCandidateInput)
			if err != nil || !bytes.Equal(got, full[h].AppendOriginal(nil)) {
				t.Fatal(mode, h, err)
			}
		}
	}
	check(release(p, second, "read"))
	if !bytes.Equal(served, full[3].AppendOriginal(nil)) {
		t.Fatal("concurrent private read lost the original")
	}
	pending(3, len(full[3].AppendOriginal(nil)))
	if _, err := a.PreparedInput(p.ID, 3, InvalidCandidateInput); !errors.Is(err, ErrPreparedInputReleased) {
		t.Fatal(err)
	}
	got, err := a.PreparedInput(shorter.ID, 3, InvalidCandidateInput)
	if err != nil || !bytes.Equal(got, full[3].AppendOriginal(nil)) {
		t.Fatal("lost shared original", err)
	}
	stop := errors.New("compaction interrupted")
	a.db = failedInputCompaction{a.db, stop}
	if err := release(shorter, third, ""); !errors.Is(err, stop) {
		t.Fatal("did not reach compaction", err)
	}
	check(a.Close())
	a, err = OpenArchive(dir, false)
	check(err)
	// Retirement was durable before physical compaction. A retry cannot
	// depend on local evidence which has already been removed.
	check(a.ReleasePreparedInputs(ctx, shorter.ID, third, nil, nil, nil))
	if _, err := a.PreparedInput(shorter.ID, 3, InvalidCandidateInput); !errors.Is(err, ErrPreparedInputReleased) {
		t.Fatal("interrupted compaction revived the task", err)
	}
	if ok, err := a.db.Has(objectKey('o', common.Hash(ref))); err != nil || ok {
		t.Fatal("last owner retained the object", err)
	}
	pending(0, 0)
	check(a.Close())
	a = nil
	if err := RepairInvalidCandidate(ctx, dir, p.ID, 3, nil); !errors.Is(err, ErrPreparedInputReleased) {
		t.Fatal("retired repair", err)
	}
}
