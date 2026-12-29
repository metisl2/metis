package replay

import (
	"context"
	"errors"
	"os"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/replay/settled"
	"github.com/metisl2/metis/protocol"
)

func Safe(ctx context.Context, image *genesis.Image, history string, settlements []publication.Settlement, sources BlobSources) (_ protocol.Head, err error) {
	// There is no destination, replay cursor or node to publish from this view.
	dir, err := os.MkdirTemp("", "metis-safe-replay-*")
	if err != nil {
		return protocol.Head{}, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	stage, err := newReplayWorkspace(ctx, dir, image, false, "")
	if err != nil {
		return protocol.Head{}, err
	}
	defer func() { err = errors.Join(err, stage.close()) }()
	for _, settlement := range settlements {
		if _, gap := settled.Restore(ctx, image, stage.node, history, "", settlement, nil, sources.reader(ctx, image.SourceAuthority())); gap != nil {
			return protocol.Head{}, gap
		}
	}
	return stage.node.Head(), nil
}
