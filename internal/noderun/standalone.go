package noderun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/gofrs/flock"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/storage"
)

const observerSetupDir = ".observer-setup"

type Observer struct {
	*runtimeConfig
	Image *genesis.Image
	lock  *flock.Flock
}

func (o *Observer) Close() error { return o.lock.Close() }

// PrepareObserver holds the directory for a standalone run or offline import.
func PrepareObserver(dir string, requested *Config, importingSnapshot bool) (*Observer, error) {
	o, fresh, err := resolveObserver(dir, requested, importingSnapshot)
	if err != nil {
		return nil, err
	}
	if fresh {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	lock := flock.New(filepath.Join(dir, storage.ObserverLockFile))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, fmt.Errorf("standalone node directory %q is already in use", dir)
	}
	if fresh {
		err = prepareObserverFiles(dir, o.Config, o.Image, !importingSnapshot)
	} else if _, err = networkKey(dir, false); err != nil {
		err = fmt.Errorf("read existing P2P identity %q: %w", filepath.Join(dir, peerKeyFile), err)
	} else {
		err = os.RemoveAll(filepath.Join(dir, observerSetupDir))
	}
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	o.lock = lock
	return o, nil
}

func resolveObserver(dir string, requested *Config, importingSnapshot bool) (*Observer, bool, error) {
	cfg, fresh, err := observerConfig(dir, requested)
	if err != nil {
		return nil, false, err
	}
	runtime, err := resolveRuntime(MemberConfig{Config: cfg, Public: true, Role: ObserverRole})
	if err != nil {
		return nil, false, err
	}
	image, err := genesis.BuildInstalled(cfg.Network, cfg.Artifacts)
	if err != nil {
		return nil, false, err
	}
	migration := image.Commitments.MigrationManifestHash != (common.Hash{})
	if fresh && migration && !importingSnapshot {
		if _, err := os.Stat(filepath.Join(dir, "genesis")); err != nil {
			return nil, false, fmt.Errorf("install verified migration Genesis offline before startup: %w", err)
		}
	}
	return &Observer{runtimeConfig: runtime, Image: image}, fresh, nil
}

func ReadObserverConfig(dir string) (Config, error) {
	path := filepath.Join(dir, "network.json")
	cfg, err := ReadConfig(path, Config{RPC: DefaultRPCConfig()})
	if err != nil {
		return Config{}, fmt.Errorf("read node configuration %q: %w", path, err)
	}
	return cfg, nil
}

func observerConfig(dir string, requested *Config) (Config, bool, error) {
	cfg, err := ReadObserverConfig(dir)
	fresh := errors.Is(err, os.ErrNotExist)
	switch {
	case fresh && requested == nil:
		return Config{}, false, fmt.Errorf("node configuration missing from %q; supply --config or node startup flags: %w", dir, err)
	case fresh:
		cfg = *requested
	case err != nil:
		return Config{}, false, err
	}
	if cfg.History.Mode == "" {
		cfg.History.Mode = HistoryFull
	}
	if err := cfg.resolvePaths(); err != nil {
		return Config{}, false, err
	}
	if !fresh && requested != nil {
		repeated := *requested
		if repeated.History.Mode == "" {
			repeated.History.Mode = HistoryFull
		}
		if err := repeated.resolvePaths(); err != nil {
			return Config{}, false, err
		}
		cfg.RPC = repeated.RPC
		// network.json omits empty optional lists, so they reload as nil.
		for _, c := range []*Config{&cfg, &repeated} {
			if len(c.Sequencer.BidUpdatesGwei) == 0 {
				c.Sequencer.BidUpdatesGwei = nil
			}
			if len(c.History.SignatureArchives) == 0 {
				c.History.SignatureArchives = nil
			}
		}
		if !reflect.DeepEqual(cfg, repeated) {
			return Config{}, false, errors.New("startup configuration differs from saved network.json; edit the saved configuration explicitly")
		}
	}

	return cfg, fresh, nil
}

func prepareObserverFiles(dir string, cfg Config, image *genesis.Image, allowInstalledGenesis bool) error {
	if err := checkObserverDirectory(dir, image, allowInstalledGenesis); err != nil {
		return err
	}

	staging := filepath.Join(dir, observerSetupDir)
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	if err := os.Mkdir(staging, 0700); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if _, err := networkKey(dir, false); errors.Is(err, os.ErrNotExist) {
		if _, err := networkKey(staging, true); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(staging, peerKeyFile), filepath.Join(dir, peerKeyFile)); err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("read existing P2P identity %q: %w", filepath.Join(dir, peerKeyFile), err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmpConfig := filepath.Join(staging, "network.json")
	if err := os.WriteFile(tmpConfig, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmpConfig, filepath.Join(dir, "network.json"))
}

// Claim an empty directory, resume staged setup, or adopt an offline-installed Genesis.
func checkObserverDirectory(dir string, image *genesis.Image, allowInstalledGenesis bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var generation string
	if allowInstalledGenesis {
		generation, err = storage.ReplayGeneration(dir)
		if err != nil {
			return err
		}
	}
	for _, entry := range entries {
		switch entry.Name() {
		case storage.ObserverLockFile, peerKeyFile, observerSetupDir:
			continue
		case storage.ReplayConflictFile:
			return consensus.ErrSafetyHalt
		case "genesis":
			if allowInstalledGenesis {
				if generation == "" {
					err = image.Verify(dir)
				} else {
					err = image.VerifyBase(dir)
				}
				if err != nil {
					return fmt.Errorf("verify preinstalled Genesis: %w", err)
				}
				continue
			}
		}
		if generation != "" && entry.IsDir() && strings.HasPrefix(entry.Name(), storage.ReplayGenerationPrefix) {
			continue
		}
		return fmt.Errorf("cannot initialize node directory %q: found %s", dir, entry.Name())
	}

	return nil
}

func RunObserver(ctx context.Context, dir string, requested *Config, obs telemetry.Config) error {
	o, err := PrepareObserver(dir, requested, false)
	if err != nil {
		return err
	}
	defer func() { _ = o.Close() }()
	return run(ctx, dir, o.runtimeConfig, obs, o.Image)
}
