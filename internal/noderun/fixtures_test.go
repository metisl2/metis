package noderun

import (
	"context"
	"path/filepath"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/storage"
)

func replayFixture(ctx context.Context, s *service, b storage.SignedReplay, a p2p.PublicationArrival) error {
	return s.withWriter(func(w chainWriter) error { _, err := w.replay(ctx, b, nil, a); return err })
}

const (
	testRoot             = "../.."
	testGenesis          = testRoot + "/spec/genesis"
	testVectors          = testRoot + "/spec/testvectors"
	developmentArtifacts = testRoot + "/contracts/out"
)

func openNode(dir, sourceDir string) (*liveChain, *genesis.Image, error) {
	return openNodeWithMaterials(context.Background(), dir, sourceDir, developmentArtifacts)
}
func openNodeWithMaterials(ctx context.Context, dir, sourceDir, artifacts string) (*liveChain, *genesis.Image, error) {
	img, err := genesis.BuildInstalled(sourceDir, artifacts)
	if err != nil {
		return nil, nil, err
	}
	n, err := openNodeImage(ctx, dir, img)
	return n, img, err
}

// The process fixtures override P2P handlers after reading the topology written by devnet init.
func fixtureMember(dir, source string, role Role) (*runtimeConfig, error) {
	saved, err := jsonfile.Read[MemberFile](filepath.Join(dir, "network.json"))
	if err != nil {
		return nil, err
	}
	// The devnet scripts launch this binary from the repository root.
	saved.Network, saved.Artifacts = source, "contracts/out"
	return resolveRuntime(MemberConfig{
		Config: saved.Config, Role: role, Public: saved.Public, Gateways: saved.Gateways, OperatorIndex: saved.Index,
		FinalizedHistory: []string{filepath.Join(source, "1.history.json"), filepath.Join(source, "2.history.json")},
	})
}
