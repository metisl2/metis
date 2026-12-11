package l1sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/storage"
)

func RepairHistory(archive *l1source.Archive, dir string) error {
	base, err := jsonfile.Read[l1source.Evidence](filepath.Join(dir, "evidence.json"))
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	histories := make([]l1source.History, 0, len(entries))
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".history.json") {
			continue
		}
		history, err := jsonfile.Read[l1source.History](filepath.Join(dir, entry.Name()))
		if err != nil {
			return err
		}
		histories = append(histories, history)
	}
	return archive.RepairCoverage(base, histories)
}

func OfferHistory(archive *l1source.Archive, auth l1source.Authority, network, path string) error {
	if _, _, err := archive.Tip(); err != nil {
		return err
	}
	evidence, err := jsonfile.Read[l1source.Evidence](filepath.Join(network, "evidence.json"))
	if err != nil {
		return err
	}
	parent, err := l1source.Authenticate(auth, evidence)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-selected history witness.
	if err != nil {
		return err
	}
	if len(raw) > storage.ReplaySourceLimit {
		return l1source.ErrHistoryTooLarge
	}
	identify := func(a l1source.Anchor) (common.Hash, error) { return genesis.AnchorRoot(a, auth) }
	return archive.OfferWitness(parent, raw, identify, time.Now())
}

func ExportHistory(ctx context.Context, writer io.Writer, archive *l1source.Archive, auth l1source.Authority, target string, minimum int) error {
	count := 0
	var output string
	var err error
	if target != "" {
		if _, err := os.Stat(target); err == nil || !errors.Is(err, os.ErrNotExist) {
			return errors.Join(err, errors.New("export destination must not exist"))
		}
		output, err = os.MkdirTemp(filepath.Dir(target), ".l1-export-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(output) }()
	}
	tip, err := archive.Visit(func(h l1source.History) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		count++
		if output == "" {
			return nil
		}
		raw, err := json.Marshal(h)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(output, fmt.Sprintf("%06d.history.json", count)), raw, 0600)
	})
	if err != nil {
		return err
	}
	if minimum != 0 && count < minimum {
		return errors.New("archive shorter than requested count")
	}
	if output != "" {
		if err := publishExport(output, target, archive, auth); err != nil {
			return err
		}
	}
	return json.NewEncoder(writer).Encode(tip)
}

func publishExport(output, target string, archive *l1source.Archive, auth l1source.Authority) error {
	base, err := archive.Checkpoint()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(base)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(output, "evidence.json"), raw, 0600); err != nil {
		return err
	}
	config, err := json.Marshal(auth)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(output, "authority.json"), config, 0600); err != nil {
		return err
	}
	return os.Rename(output, target)
}

// ImportHistory verifies each supplied interval and appends it in order.
func ImportHistory(ctx context.Context, archive *l1source.Archive, network string, seed bool, paths []string) error {
	if seed {
		evidence, err := jsonfile.Read[l1source.Evidence](filepath.Join(network, "evidence.json"))
		if err != nil {
			return err
		}
		if err := archive.Seed(evidence, time.Now()); err != nil {
			return err
		}
	}
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		history, err := jsonfile.Read[l1source.History](path)
		if err != nil {
			return err
		}
		if err := archive.Import(history, time.Now()); err != nil {
			return err
		}
	}
	return nil
}

// WithHistoryArchive owns the Pebble lock for one offline Archive operation.
// A node's CL store additionally binds the operation to its Metis Genesis.
func WithHistoryArchive(dir string, image *genesis.Image, readOnly, create bool, use func(*l1source.Archive, l1source.Authority) error) (err error) {
	if create {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	} else {
		if _, err := os.Stat(dir); err != nil {
			return err
		}
	}
	db, err := pebble.New(dir, 16, 16, "", readOnly)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if isNode, err := db.Has([]byte(storage.GenesisCommitmentsKey)); err != nil {
		return err
	} else if isNode {
		if err := image.VerifyConsensusIdentity(db); err != nil {
			return err
		}
	}
	auth := image.SourceAuthority()
	archive := l1source.NewArchive(db, auth)
	return use(archive, auth)
}
