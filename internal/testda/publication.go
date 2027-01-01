package testda

import (
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
)

// GenesisPublished verifies the fixture's own L1 starting point. The capacity
// archives use different deployments, all with a single inherited publication.
func GenesisPublished(t testing.TB, dir string) common.Hash {
	t.Helper()
	authority, err := jsonfile.Read[l1source.Authority](filepath.Join(dir, "authority.json"))
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := jsonfile.Read[l1source.Evidence](filepath.Join(dir, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := l1source.Authenticate(authority, evidence)
	if err != nil {
		t.Fatal(err)
	}
	root, err := genesis.AnchorRoot(a, authority)
	if err != nil {
		t.Fatal(err)
	}
	return root
}
