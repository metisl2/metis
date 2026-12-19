// metis-executor indexes the verified node's installed M→E Outbox.
package executorrun

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
)

func WaitForEthereum(ctx context.Context, out io.Writer, x *indexer.Index, image *genesis.Image, ref l1source.Reference, through uint64) error {
	for {
		s, err := x.SyncEthereum(ctx, image, ref)
		if err == nil && s.Number >= through {
			return json.NewEncoder(out).Encode(s)
		}
		if err != nil && !errors.Is(err, l1source.ErrReferencePending) {
			return err
		}
		// A sub-quorum response or an earlier finalized head may be replaced at the next slot.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(image.SourceAuthority().SlotSeconds) * time.Second): // #nosec G115 -- Genesis validates slot duration before indexing.
		}
	}

}
