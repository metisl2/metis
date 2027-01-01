package publication

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
)

// RegistrationCache holds one successful opening per installation. Concurrent
// misses share a cancellable gate. Hits never wait for a different proof.
// The zero value is ready for use. A nil cache always checks the proof.
type RegistrationCache struct {
	last atomic.Pointer[verifiedRegistration]
	once sync.Once
	gate chan struct{}
}

type registrationInputs struct {
	Route        settlementview.Identity
	RegisteredID common.Hash
	Registration checkpoint.Registration
	Authority    l1source.Authority
	RegistryEvidence
}

type verifiedRegistration struct {
	image  *genesis.Image
	inputs registrationInputs
	anchor checkpoint.Anchor
}

func (c *RegistrationCache) registration(ctx context.Context, image *genesis.Image, r Route, index Index) (checkpoint.Anchor, error) {
	auth := image.SourceAuthority()
	if c == nil {
		_, anchor, err := index.verifyRegistration(auth, r)
		return anchor, err
	}
	// approveRoute derives the checkpoint rules from this same authority.
	inputs := registrationInputs{
		Route: r.Identity, RegisteredID: index.RegisteredID, Registration: index.Registration,
		Authority: auth, RegistryEvidence: RegistryEvidence{index.Finality, index.Registry},
	}
	match := func() *verifiedRegistration {
		if last := c.last.Load(); last != nil && last.image == image && reflect.DeepEqual(last.inputs, inputs) {
			return last
		}
		return nil
	}
	if last := match(); last != nil {
		return last.anchor, ctx.Err()
	}
	c.once.Do(func() { c.gate = make(chan struct{}, 1) })
	select {
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	case <-ctx.Done():
		return checkpoint.Anchor{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return checkpoint.Anchor{}, err
	}
	if last := match(); last != nil {
		return last.anchor, ctx.Err()
	}
	_, anchor, err := index.verifyRegistration(auth, r)
	if err != nil {
		return checkpoint.Anchor{}, err
	}
	if err := ctx.Err(); err != nil {
		return checkpoint.Anchor{}, err
	}
	// Use JSON only for a private deep copy. If encoding normalizes or
	// omits a typed field, or the proof is large, skip retention.
	const maxCachedProofBytes = 1 << 20
	entry := &verifiedRegistration{image: image, anchor: anchor}
	if raw, err := json.Marshal(inputs); err == nil && len(raw) <= maxCachedProofBytes &&
		json.Unmarshal(raw, &entry.inputs) == nil && reflect.DeepEqual(entry.inputs, inputs) && ctx.Err() == nil {
		c.last.Store(entry)
	}
	return anchor, ctx.Err()
}
