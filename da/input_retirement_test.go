package da

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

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
			if err := a.ReleasePreparedSignatures(t.Context(), p.ID, owner, coverage, installed); !errors.Is(err, errUnusableArtifact) {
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
			if err := a.ReleasePreparedSignatures(t.Context(), p.ID, owner, coverage, installed); err != nil {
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
