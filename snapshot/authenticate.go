package snapshot

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

var latestOriginSelector = abimethod.Selector("latest()")

func (s *Base) Authenticate(image *genesis.Image, accepted checkpoint.VerifiedAccepted, chain execution.Chain, header func(common.Hash, uint64) *types.Header) (*VerifiedState, error) {
	sources, err := s.OpenSources(image)
	if err != nil {
		return nil, err
	}
	published, previous := sources.Tip(image)
	state, err := s.authenticate(image, accepted, chain, header, published, published, previous)
	if err != nil {
		return nil, err
	}
	state.Sources = sources
	return state, nil
}

// OpenSources authenticates the entire published chain independently of
// execution state, including an imported base whose old trie was reclaimed.
func (s *Base) OpenSources(image *genesis.Image) (VerifiedSources, error) {
	parent := image.Anchor()
	var sources VerifiedSources
	for i := range s.Sources {
		child, err := s.Sources[i].History.Successor(image.SourceAuthority(), parent)
		if err != nil {
			return nil, err
		}
		root := s.Sources[i].Root
		parent, err = image.ResolveOrigin(child, root)
		if err != nil {
			return nil, err
		}
		sources = append(sources, VerifiedSource{root, parent})
	}
	return sources, nil
}

// VerifiedSources contains the changes to Published in an external snapshot.
type VerifiedSources []VerifiedSource

// Tip returns the only two possible Applied values. A later NORMAL may have
// inherited the last publication without adding a new source transition.
func (sources VerifiedSources) Tip(image *genesis.Image) (published, previous VerifiedSource) {
	published = VerifiedSource{image.GenesisAnchorRoot(), image.Anchor()}
	previous = published
	for _, next := range sources {
		previous, published = published, next
	}
	return published, previous
}

// AuthenticateCheckpoint requires the exact Applied value from the last
// authenticated NORMAL. A local state generation is never a source archive.
func (s *Base) AuthenticateCheckpoint(image *genesis.Image, accepted checkpoint.VerifiedAccepted, chain execution.Chain, header func(common.Hash, uint64) *types.Header, published, applied VerifiedSource) (*VerifiedState, error) {
	if len(s.Sources) != 0 {
		return nil, errors.New("unexpected source archive in a state checkpoint")
	}
	return s.authenticate(image, accepted, chain, header, published, applied)
}

func (s *Base) authenticate(image *genesis.Image, accepted checkpoint.VerifiedAccepted, chain execution.Chain, header func(common.Hash, uint64) *types.Header, published VerifiedSource, allowed ...VerifiedSource) (*VerifiedState, error) {
	h, err := s.OpenHead(image, accepted.StateAnchor)
	if err != nil {
		return nil, err
	}
	native, err := s.NativeState(image, published.Root, h.ConsensusRoot, accepted.Outbox)
	if err != nil {
		return nil, err
	}
	db, err := chain.StateAt(h.ExecutionRoot, nil, 0)
	if err != nil {
		return nil, err
	}
	block := header(h.ExecutionHash, h.E)
	if block == nil || block.Number == nil || !block.Number.IsUint64() || block.Number.Uint64() != h.E || block.Hash() != h.ExecutionHash || block.Root != h.ExecutionRoot || block.Time > s.Header.ExecutionTime || protocol.CommitResult(s.Header.Kind) == protocol.Normal && block.Time != s.Header.ExecutionTime {
		return nil, errors.New("snapshot execution header unavailable")
	}
	if err = execution.AuditHub(db, image.FrozenExecution(), &native, h.H, block.Time); err != nil {
		return nil, err
	}
	if err := native.Execution.Validate(block.GasLimit); err != nil {
		return nil, err
	}
	origin := image.FrozenExecution().Origin
	projection, _, err := runtime.Call(origin, latestOriginSelector[:], &runtime.Config{ChainConfig: chain.Config(), State: db.Copy(), Time: block.Time, BlockNumber: block.Number})
	if err != nil {
		return nil, err
	}
	storageRoot := db.GetStorageRoot(origin)
	if err = db.Error(); err != nil {
		return nil, err
	}
	for _, applied := range allowed {
		if bytes.Equal(projection, image.ParentProjection(applied.Anchor)) {
			return &VerifiedState{h, native, published.Anchor, published.Root, applied.Root, storageRoot, nil}, nil
		}
	}
	return nil, errors.New("snapshot L1Origin projection mismatch")
}

type VerifiedSource struct {
	Root   common.Hash
	Anchor l1source.Anchor
}

type VerifiedState struct {
	Head                                  protocol.Head
	Native                                state.BidState
	Anchor                                l1source.Anchor
	Published, Applied, OriginStorageRoot common.Hash
	Sources                               []VerifiedSource
}

// ExecutionBody authenticates the BLOCKHASH ancestors and decodes the body
// committed by the finalized execution header.
func (s *Snapshot) ExecutionBody(h protocol.StateAnchor, genesisHeight uint64) (*types.Body, error) {
	if h.E < genesisHeight || uint64(len(s.Headers)) != min(uint64(blockHashWindow-1), h.E-genesisHeight)+1 {
		return nil, errors.New("snapshot BLOCKHASH window length mismatch")
	}
	hash := h.ExecutionHash
	for i, header := range s.Headers {
		if header == nil || header.MixDigest != (common.Hash{}) || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != h.E-uint64(i) || header.Hash() != hash || (i == 0 && header.Root != h.ExecutionRoot) {
			return nil, errors.New("snapshot execution ancestor mismatch")
		}
		hash = header.ParentHash
	}
	tip := s.Headers[0]
	var body types.Body
	if err := rlp.DecodeBytes(s.Body, &body); err != nil {
		return nil, err
	}
	if types.DeriveSha(types.Transactions(body.Transactions), trie.NewStackTrie(nil)) != tip.TxHash || len(body.Uncles) != 0 || tip.UncleHash != types.EmptyUncleHash || (body.Withdrawals == nil) != (tip.WithdrawalsHash == nil) || (tip.WithdrawalsHash != nil && types.DeriveSha(types.Withdrawals(body.Withdrawals), trie.NewStackTrie(nil)) != *tip.WithdrawalsHash) {
		return nil, errors.New("snapshot execution body mismatch")
	}
	return &body, nil
}
