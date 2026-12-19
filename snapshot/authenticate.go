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
	h := accepted.Head
	if err := s.VerifyHeader(image, h); err != nil {
		return nil, err
	}
	h.Time = s.Header.Time
	source := sourceCursor{image.Anchor(), image.GenesisAnchorRoot(), image.GenesisAnchorRoot()}
	var sources []VerifiedSource
	prev := source.parent
	for i := range s.Sources {
		child, err := s.Sources[i].History.Successor(image.SourceAuthority(), source.parent)
		if err != nil {
			return nil, err
		}
		childRoot := s.Sources[i].Root
		child, err = image.ResolveOrigin(child, childRoot)
		if err != nil {
			return nil, err
		}
		sources = append(sources, VerifiedSource{childRoot, child})
		prev, source.parent = source.parent, child
		source.parentRoot = childRoot
	}
	native, err := s.NativeState(image, source.parentRoot, h.ConsensusRoot, accepted.Outbox)
	if err != nil {
		return nil, err
	}
	db, err := chain.StateAt(h.ExecutionRoot, nil, 0)
	if err != nil {
		return nil, err
	}
	block := header(h.ExecutionHash, h.E)
	if block == nil || block.Hash() != h.ExecutionHash || block.Root != h.ExecutionRoot || block.Time > s.Header.ExecutionTime || protocol.CommitResult(s.Header.Kind) == protocol.Normal && block.Time != s.Header.ExecutionTime {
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
	switch {
	case bytes.Equal(projection, image.ParentProjection(source.parent)):
		source.applied = source.parentRoot
	case bytes.Equal(projection, image.ParentProjection(prev)):
		source.applied, err = image.AnchorRoot(prev)
	default:
		return nil, errors.New("snapshot L1Origin projection mismatch")
	}
	if err != nil {
		return nil, err
	}
	storageRoot := db.GetStorageRoot(origin)
	if err = db.Error(); err != nil {
		return nil, err
	}
	return &VerifiedState{h, native, source.parent, source.parentRoot, source.applied, storageRoot, sources}, nil
}

type sourceCursor struct {
	parent              l1source.Anchor
	parentRoot, applied common.Hash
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
func (s *Snapshot) ExecutionBody(h protocol.Head, genesisHeight uint64) (*types.Body, error) {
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
