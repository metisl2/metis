package da

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

func TestPreparedInvalidCandidateRepair(t *testing.T) {
	raw, heads := mixedRecords(t)
	signed, err := protocol.DecodeRecord(raw[3])
	if err != nil {
		t.Fatal(err)
	}
	full, err := signed.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	public, err := full.Public().MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"pending", "published", "pending lost reference", "published lost reference"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			a, err := OpenArchive(dir, false)
			check(err)
			pending := mode == "pending" || mode == "pending lost reference"
			refLost := mode != "pending" && mode != "published"
			stop := errors.New("interrupt at intent sync")
			if pending {
				a.db = failPreparedSync{a.db, []byte(sealingKey), stop}
			}
			p, err := a.Collect(t.Context(), heads[0], SettlementTarget{}, v1Schedule, CollectionPolicy{Opening: testda.PublishedOpening, Through: 3, MaxWait: time.Minute}, func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
			if pending {
				if !errors.Is(err, stop) {
					t.Fatal("did not reach intent", err)
				}
				data, err := a.db.Get([]byte(sealingKey))
				check(err)
				var intent pendingFreeze
				check(json.Unmarshal(data, &intent))
				p = intent.Prepared
			} else {
				check(err)
			}
			ref := proverInputRef(p.ID, 3, InvalidCandidateInput)
			frozen, err := a.db.Get(ref)
			check(err)
			sig, err := a.db.Get(proverInputRef(p.ID, 3, SignatureInput))
			check(err)
			if refLost {
				check(a.db.Delete(ref))
			} else {
				check(a.db.Put(objectKey('o', common.Hash(frozen)), []byte("torn")))
			}
			check(a.Close())
			if pending {
				if broken, err := OpenArchive(dir, false); err == nil {
					check(broken.Close())
					t.Fatal("published broken intent")
				} else if !strings.Contains(err.Error(), p.ID.Hex()) || !strings.Contains(err.Error(), "H3 invalid-candidate") {
					t.Fatalf("pending repair must identify the unpublished batch, height and part: %v", err)
				}
				reader, err := OpenArchive(dir, true)
				check(err)
				page, err := reader.List(0)
				check(err)
				temp, err := reader.db.Get(recordKey(3))
				check(err)
				if len(page.IDs) != 0 || !bytes.Equal(temp, raw[3]) {
					t.Fatal("lost private staging or exposed task")
				}
				check(reader.Close())
			} else {
				reader, err := OpenArchive(dir, true)
				check(err)
				if _, err = reader.PreparedInput(p.ID, 3, InvalidCandidateInput); !errors.Is(err, errUnusableArtifact) {
					t.Fatal("damaged pin", err)
				}
				check(reader.Close())
				for _, bad := range []string{"public", "wrong bytes", "wrong header"} {
					err = RepairInvalidCandidate(t.Context(), dir, p.ID, 3, func(_ context.Context, r protocol.PublicReplay) (*protocol.NativeReplay, error) {
						if bad == "public" {
							return nil, protocol.ErrMissingCandidate
						}
						wrong := *signed
						if bad == "wrong bytes" {
							wrong.OriginalInput = bytes.Clone(signed.OriginalInput)
							wrong.OriginalInput[0] ^= 1
						} else {
							wrong.Header.Height++
						}
						altered, err := wrong.NativeReplay()
						if err != nil {
							return nil, err
						}
						return &altered, nil
					})
					if err == nil {
						t.Fatal(bad)
					}
				}
			}
			for _, h := range []uint64{1, 2, 4} {
				if err := RepairInvalidCandidate(t.Context(), dir, p.ID, h, nil); err == nil {
					t.Fatal("height", h)
				}
			}
			if err := RepairInvalidCandidate(t.Context(), dir, common.Hash{9}, 3, nil); err == nil {
				t.Fatal("wrong batch")
			}
			called := false
			err = RepairInvalidCandidate(t.Context(), dir, p.ID, 3, func(_ context.Context, r protocol.PublicReplay) (*protocol.NativeReplay, error) {
				called = true
				if r.Kind() != protocol.InvalidPayload || !r.Equal(full.Public()) {
					t.Fatal("not frozen public identity")
				}
				return &full, nil
			})
			if refLost {
				if err == nil || called {
					t.Fatal("unreferenced candidate repaired", err)
				}
				return
			}
			check(err)
			if called == pending {
				t.Fatal("unexpected repair source")
			}
			for range 2 {
				reopened, err := OpenArchive(dir, false)
				check(err)
				got, err := reopened.Get(p.ID)
				check(err)
				page, err := reopened.List(0)
				check(err)
				if p.PreparedAt.IsZero() {
					if got.PreparedAt.Before(p.FinalizationStartedAt) || got.FinalizationDuration != got.PreparedAt.Sub(p.FinalizationStartedAt) {
						t.Fatal("invalid resumed publication time")
					}
					p.PreparedAt, p.FinalizationDuration = got.PreparedAt, got.FinalizationDuration
				}
				if !reflect.DeepEqual(got, p) || len(page.IDs) != 1 || page.IDs[0] != p.ID {
					t.Fatal("changed task or duplicate publication")
				}
				for kind, want := range map[ProverInputKind][]byte{ReplayInput: public, InvalidCandidateInput: signed.OriginalInput} {
					data, err := reopened.PreparedInput(p.ID, 3, kind)
					check(err)
					if !bytes.Equal(data, want) {
						t.Fatal("incorrect private/public separation", kind)
					}
				}
				for kind, want := range map[ProverInputKind][]byte{SignatureInput: sig, InvalidCandidateInput: frozen} {
					got, err := reopened.db.Get(proverInputRef(p.ID, 3, kind))
					check(err)
					if !bytes.Equal(got, want) {
						t.Fatal("changed pin", kind)
					}
				}
				check(reopened.Close())
			}
		})
	}
}
