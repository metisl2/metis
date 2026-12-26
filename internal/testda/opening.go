package testda

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

var openings = sync.OnceValues(func() (map[common.Hash]genesis.PublishedOpening, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	for filepath.Dir(dir) != dir {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return jsonfile.Read[map[common.Hash]genesis.PublishedOpening](filepath.Join(dir, "spec/testvectors/da/published-openings.json"))
		}
		dir = filepath.Dir(dir)
	}
	return nil, fmt.Errorf("test outside Metis module")
})

// PublishedOpening selects the independently checked native proof by parent CL root.
func PublishedOpening(_ context.Context, parent protocol.Head) (genesis.PublishedOpening, error) {
	values, err := openings()
	if err != nil {
		return genesis.PublishedOpening{}, err
	}
	o, ok := values[parent.ConsensusRoot]
	if !ok {
		return o, fmt.Errorf("missing test opening for H%d %s", parent.H, parent.ConsensusRoot)
	}
	return o, nil
}
