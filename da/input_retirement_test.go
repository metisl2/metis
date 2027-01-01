package da

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/protocol"
)

func allowPreparedRelease() error { return nil }

func TestPreparedRetirementRequiresMatchingSidecar(t *testing.T) {
	raw, heads := mixedRecords(t)
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	installed := func(h uint64) (protocol.ReplayRecord, error) {
		r, err := protocol.DecodeRecord(raw[h])
		if err != nil {
			return protocol.ReplayRecord{}, err
		}
		return r.ReplayInputs()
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
			policy := CollectionPolicy{Through: 2, MaxWait: time.Minute}
			p, err := a.Collect(t.Context(), heads[0], owner, v1Schedule, policy, load)
			if err != nil {
				t.Fatal(err)
			}
			// An independent Batch still needs all three H2 objects.
			tail, err := a.Collect(t.Context(), heads[1], SettlementTarget{Instance: common.Hash{2}}, v1Schedule, policy, load)
			if err != nil {
				t.Fatal(err)
			}
			coverage := RecoveryCoverage{manifests: SettledManifests{p.Manifest}, accepted: common.Hash{7}, domains: [2]string{"a", "b"}}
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
			if err := a.ReleasePreparedSignatures(t.Context(), p.ID, owner, coverage, installed, allowPreparedRelease); !errors.Is(err, errUnusableArtifact) {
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
			if err := a.ReleasePreparedSignatures(t.Context(), p.ID, owner, coverage, installed, allowPreparedRelease); err != nil {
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

func TestPreparedKeyRevealWitnesses(t *testing.T) {
	history := testarchive.Records(t, "../spec/testvectors/requests/TestRejectedKeyRevealReplay.json")
	raw := history[1]
	r, err := protocol.DecodeRecord(raw)
	if err != nil || r.Header.Height != 2 || len(r.KeyRevealWitnesses) != 2 {
		t.Fatal("expected two KeyReveal obligations at H2", err)
	}
	replay, err := r.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	a, err := OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	target := SettlementTarget{}
	load := func(context.Context, uint64) ([]byte, error) { return raw, nil }
	collect := func() (Prepared, error) {
		return a.Collect(t.Context(), r.Open.Parent, target, v1Schedule, CollectionPolicy{Through: 2, MaxWait: time.Minute}, load)
	}
	p, err := collect()
	if err != nil {
		t.Fatal(err)
	}
	data, err := a.PreparedInput(p.ID, 2, SignatureInput)
	if err != nil {
		t.Fatal(err)
	}
	var s protocol.SignatureSidecar
	if err := protocol.UnmarshalSSZ(&s, data); err != nil || len(s.Signatures) != 2 || len(s.KeyRevealWitnesses) != 2 {
		t.Fatal("expected both roles and both witnesses", err)
	}
	ref := proverInputRef(p.ID, 2, SignatureInput)
	original, err := a.db.Get(ref)
	if err != nil {
		t.Fatal(err)
	}
	coverage := RecoveryCoverage{manifests: SettledManifests{p.Manifest}, accepted: common.Hash{7}, domains: [2]string{"a", "b"}}
	installed := func(uint64) (protocol.ReplayRecord, error) { return replay, nil }
	for _, n := range []int{1, 3} {
		// Keep the RecordHash and both role signatures. Rebind by content to
		// isolate the count check from the object address check.
		changed := s
		changed.KeyRevealWitnesses = append(s.KeyRevealWitnesses, s.KeyRevealWitnesses[0])[:n]
		bad, err := protocol.MarshalSSZ(&changed)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.db.Put(ref, putTestInput(t, a, SignatureInput, bad)); err != nil {
			t.Fatal(err)
		}
		if _, err := a.PreparedInput(p.ID, 2, SignatureInput); !errors.Is(err, errUnusableArtifact) {
			t.Errorf("served %d PoPs: %v", n, err)
		}
		if err := a.verifyFrozen(p, v1Schedule); !errors.Is(err, errUnusableArtifact) {
			t.Errorf("verified %d PoPs: %v", n, err)
		}
		if err := a.SetPreparedWitnessPin(p.ID, common.Hash{1}, true); !errors.Is(err, errUnusableArtifact) {
			t.Fatalf("pinned %d PoPs: %v", n, err)
		}
		if _, err := collect(); !errors.Is(err, errUnusableArtifact) || a.handoffErr != nil {
			t.Errorf("reused or staged a repair with %d PoPs: %v", n, err)
		}
		if err := a.ReleasePreparedSignatures(t.Context(), p.ID, target, coverage, installed, allowPreparedRelease); !errors.Is(err, errUnusableArtifact) {
			t.Fatalf("retired %d PoPs: %v", n, err)
		}
	}
	if err := a.db.Put(ref, original); err != nil {
		t.Fatal(err)
	}
	if err := a.ReleasePreparedSignatures(t.Context(), p.ID, target, coverage, installed, nil); err == nil {
		t.Fatal("Prepared retirement requires current approval")
	}
	// Revoke permission during the read, after any preflight has passed.
	withdrawn := errors.New("Prepared authority withdrawn")
	approved := true
	read := func(h uint64) (protocol.ReplayRecord, error) {
		approved = false
		return installed(h)
	}
	authorize := func() error {
		if !approved {
			return withdrawn
		}
		return nil
	}
	if err := a.ReleasePreparedSignatures(t.Context(), p.ID, target, coverage, read, authorize); !errors.Is(err, withdrawn) {
		t.Fatal("Prepared retirement ignored withdrawn authorization", err)
	}
	if got, err := a.PreparedInput(p.ID, 2, SignatureInput); err != nil || !bytes.Equal(got, data) {
		t.Fatal("failed retirement changed the witness", err)
	}
	if err := a.ReleasePreparedSignatures(t.Context(), p.ID, target, coverage, installed, allowPreparedRelease); err != nil {
		t.Fatal("retire restored witnesses", err)
	}

	// Non-NORMAL results have no dictionary entry to enforce the count.
	// Reject an extra PoP before a freeze can strand the archive.
	fault, err := protocol.DecodeRecord(history[2])
	if err != nil || protocol.CommitResult(fault.Header.Kind) != protocol.InvalidPayload || len(fault.KeyRevealWitnesses) != 0 {
		t.Fatal("expected INVALID_PAYLOAD without PoPs at H3", err)
	}
	fault.KeyRevealWitnesses = s.KeyRevealWitnesses[:1]
	bad, err := protocol.MarshalSSZ(fault)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.Collect(t.Context(), fault.Open.Parent, target, v1Schedule, CollectionPolicy{Through: 3, MaxWait: time.Minute}, func(context.Context, uint64) ([]byte, error) { return bad, nil })
	if err == nil || err.Error() != "incorrect key reveal witness count" {
		t.Fatal("admitted the wrong number of witnesses for INVALID_PAYLOAD", err)
	}
	if pending, err := a.pendingCollection(); err != nil || !pending.First.IsZero() || a.handoffErr != nil {
		t.Fatal("bad source left durable work", err)
	}
}
