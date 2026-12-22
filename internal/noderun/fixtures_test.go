package noderun

import (
	"context"
	"path/filepath"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	metisnode "github.com/metisl2/metis/node"
)

const developmentArtifacts = "contracts/out"

func openNode(dir, sourceDir string) (*metisnode.Node, *genesis.Image, error) {
	return openNodeWithMaterials(context.Background(), dir, sourceDir, developmentArtifacts)
}
func openNodeWithMaterials(ctx context.Context, dir, sourceDir, artifacts string) (*metisnode.Node, *genesis.Image, error) {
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
	saved.Network, saved.Artifacts = source, developmentArtifacts
	return resolveRuntime(MemberConfig{
		Config: saved.Config, Role: role, Public: saved.Public, Gateways: saved.Gateways, OperatorIndex: saved.Index,
		FinalizedHistory: []string{filepath.Join(source, "1.history.json"), filepath.Join(source, "2.history.json")},
	})
}
