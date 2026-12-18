package publication

import (
	"context"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/protocol/bridge"
)

// FrozenEvidence is the checked, immutable byte set about to be exposed.
type FrozenEvidence struct {
	Snapshot indexer.Snapshot
	Root     bridge.RootIdentity
	Proof    bridge.RootProof
	Record   []byte
}

// RouteCheck authenticates the exact record and its Outbox under the caller's
// authority. Only native historical evidence can authorize permanent discovery.
type RouteCheck func(context.Context, FrozenEvidence) error
