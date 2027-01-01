package publication

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

func TestRegistrationWaitCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c RegistrationCache
		image := new(genesis.Image)
		if _, err := c.registration(t.Context(), image, Route{}, Index{}); err == nil || c.last.Load() != nil {
			t.Fatal("retained invalid registration")
		}
		c.gate <- struct{}{}
		defer func() { <-c.gate }()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := c.registration(ctx, image, Route{}, Index{})
			done <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal("registration wait ignored cancellation", err)
		}
	})
}

func TestRegistrationCache(t *testing.T) {
	root := os.Getenv("METIS_RETENTION_FIXTURE")
	if root == "" {
		t.Skip("requires the two-range settlement fixture")
	}
	image, err := genesis.BuildApproved(filepath.Join(root, "source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	trust, err := jsonfile.Read[struct{ RegisteredID common.Hash }](filepath.Join(root, "snapshot", "trust.json"))
	if err != nil {
		t.Fatal(err)
	}
	groups, err := VerifyFinalizedHistory(t.Context(), image, filepath.Join(root, "route.json"), filepath.Join(root, "publication-evidence-next"))
	if err != nil || len(groups) != 2 {
		t.Fatal("expected two finalized ranges", err)
	}
	proof, err := Prefix(image, groups)
	if err != nil {
		t.Fatal(err)
	}
	load := func(s Settlement) (*NativeOpening, protocol.FinalizedRange) {
		t.Helper()
		i, err := ReadNativeOpening(filepath.Join(root, "accepted-finality"), s.AcceptedID, trust.RegisteredID)
		if err != nil {
			t.Fatal(err)
		}
		a := s.Accepted
		return &NativeOpening{Route: proof.Route(), Index: i}, protocol.FinalizedRange{
			ID: s.AcceptedID, RegisteredID: trust.RegisteredID, HistoryVersion: i.Registration.HistoryVersion,
			Head: a.BlockAnchor, Outbox: &a.Outbox, BatchCommitment: a.BatchCommitment, ProofConfigHash: a.ProofConfigHash,
		}
	}
	first, firstRecord := load(groups[0])
	second, secondRecord := load(groups[1])
	var c RegistrationCache
	check := func(o *NativeOpening, f protocol.FinalizedRange) error {
		_, err := c.CheckRecord(t.Context(), o, image, proof.Route().Instance, f)
		return err
	}
	// Open the same checkpoint concurrently on a cold cache.
	results := make(chan error, 8)
	for range cap(results) {
		go func() { results <- check(first, firstRecord) }()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	entry := c.last.Load()
	if entry == nil {
		t.Fatal("verified registration was not retained")
	}
	if err := check(second, secondRecord); err != nil || c.last.Load() != entry {
		t.Fatal("second Accepted record did not share its authenticated registration", err)
	}
	// Mutate the caller's own original evidence after a successful use.
	first.Index.Finality.Light.Data.Aggregate.Signature[0] ^= 1
	if err := check(first, firstRecord); err == nil {
		t.Fatal("accepted changed finality signature")
	}
	for name, change := range map[string]func(*NativeOpening, *protocol.FinalizedRange){
		"registry":     func(o *NativeOpening, _ *protocol.FinalizedRange) { o.Index.Registry.Proxy.AccountProof[0][0] ^= 1 },
		"registration": func(o *NativeOpening, _ *protocol.FinalizedRange) { o.Index.Registration.Slot++ },
		"deployment":   func(o *NativeOpening, _ *protocol.FinalizedRange) { o.Route.FromBlock = math.MaxUint64 },
		"accepted":     func(o *NativeOpening, _ *protocol.FinalizedRange) { o.Index.Target.Height++ },
		"outbox":       func(_ *NativeOpening, f *protocol.FinalizedRange) { f.Outbox.Count++ },
	} {
		t.Run(name, func(t *testing.T) {
			o, f := load(groups[1])
			change(o, &f)
			if err := check(o, f); err == nil {
				t.Fatal("accepted changed evidence or target")
			}
		})
	}
	t.Run("authority", func(t *testing.T) {
		lc := image.SourceAuthority().LightClient
		lc.Checkpoint[0] ^= 1
		defer func() { lc.Checkpoint[0] ^= 1 }()
		if err := check(second, secondRecord); err == nil {
			t.Fatal("reused a registration under a different trusted checkpoint")
		}
	})
	if err := check(second, secondRecord); err != nil || c.last.Load() != entry {
		t.Fatal("failed verification changed the retained opening", err)
	}
}
