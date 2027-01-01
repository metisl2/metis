package l1sync

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
)

// CollectRegistry opens the registry proxy and registration at one authenticated execution state.
// A mined transaction alone never completes this operation.
func CollectRegistry(parent context.Context, path, dir string, image *genesis.Image, id common.Hash, wait time.Duration) error {
	r, err := publication.ReadRoute(path, image)
	if err != nil {
		return err
	}
	endpoints, err := jsonfile.Read[struct{ Beacon, Execution string }](path)
	if err != nil {
		return err
	}
	ref := l1source.Reference{BeaconURL: endpoints.Beacon, ExecutionURL: endpoints.Execution}
	ctx, cancel := context.WithTimeout(parent, wait)
	defer cancel()
	el, err := ref.OpenExecution(ctx)
	if err != nil {
		return err
	}
	defer el.Close()
	for {
		h, a, err := ref.FinalizedEvidence(ctx, image.SourceAuthority())
		if err != nil && !errors.Is(err, l1source.ErrReferencePending) {
			return err
		}
		if err == nil && a.Number >= r.FromBlock {
			found, err := collectRegistration(ctx, el, r, a, h.Evidence, id, filepath.Join(dir, id.Hex()+".registry.json"))
			if err != nil || found {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), l1source.ErrReferencePending)
		case <-time.After(2 * time.Second):
		}
	}
}

// FinalizedAccepted pairs the independently verified endpoint with the image
// that authorized its deployment and history. Only retain the evidence on disk.
type FinalizedAccepted struct {
	image  *genesis.Image
	record checkpoint.VerifiedAccepted
}

func (f FinalizedAccepted) Record() checkpoint.VerifiedAccepted { return f.record }
func (f FinalizedAccepted) Image() *genesis.Image               { return f.image }

// NativeAccepted authenticates a retained endpoint without relying on RPC,
// a wallet submission, an installed L2 tip or a task status.
func NativeAccepted(path, dir string, image *genesis.Image, id, cp common.Hash) (FinalizedAccepted, error) {
	var empty FinalizedAccepted
	r, err := publication.ReadRoute(path, image)
	if err != nil {
		return empty, err
	}
	index, err := publication.ReadNativeOpening(dir, id, cp)
	if err != nil {
		return empty, err
	}
	_, target, err := index.VerifyTarget(image.SourceAuthority(), r)
	if err != nil {
		return empty, err
	}
	return FinalizedAccepted{image, target}, nil
}

func collectRegistration(ctx context.Context, el *ethclient.Client, r publication.Route, a l1source.Anchor, evidence l1source.Evidence, id common.Hash, dest string) (bool, error) {
	p, err := publication.RegistryProof(ctx, el.Client(), a.Execution, r.RegistryRoute, checkpoint.RegistrationSlot(id))
	if err != nil {
		return false, err
	}
	version, err := r.CheckpointVersion(a.State, id, p)
	if err != nil || version == 0 {
		return false, err
	}
	if err := r.VerifyRegistry(ctx, el, a.Execution); err != nil {
		return false, err
	}
	return true, storeRegistration(dest, publication.RegistryEvidence{Finality: evidence, Registry: p})
}

func storeRegistration(dest string, proof publication.RegistryEvidence) error {
	raw, err := json.Marshal(proof)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".registry-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(raw)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dest)
}
