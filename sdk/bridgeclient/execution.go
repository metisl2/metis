package bridgeclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/metisl2/metis/internal/settlementview"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol/bridge"
)

// ExecutionView pins all candidates in a discovery attempt to one CL/EL view.
type ExecutionView struct {
	image      *genesis.Image
	cut        settlementview.View
	el         *ethclient.Client
	dispatcher common.Address
}

type Transaction struct {
	To        common.Address
	Data      hexutil.Bytes
	BlockHash common.Hash
}

func (v *ExecutionView) Close() { v.el.Close() }

func (v *ExecutionView) call(ctx context.Context, to common.Address, data []byte) ([]byte, error) {
	var result hexutil.Bytes
	at := rpc.BlockNumberOrHashWithHash(v.cut.ExecutionHead.Hash(), true)
	err := v.el.Client().CallContext(ctx, &result, "eth_call", map[string]any{"to": to, "data": hexutil.Bytes(data)}, at)
	return result, err
}

// OpenExecutionView checks the approved deployment before consulting cache values.
// Close the view after building a plan. Reopen it for a new signing attempt.
func OpenExecutionView(ctx context.Context, image *genesis.Image, route string) (*ExecutionView, error) {
	_, ok := image.RegistryRoute()
	if !ok {
		return nil, errors.New("no approved bridge")
	}
	cut, err := settlementview.Read(ctx, route, image)
	if err != nil {
		return nil, err
	}
	el, err := ethclient.DialContext(ctx, cut.Execution)
	if err != nil {
		return nil, err
	}
	receiver, _ := image.RefundDispatchers()
	v := &ExecutionView{image, cut, el, receiver.Account}
	if err := cut.VerifyDispatcher(ctx, el, image, cut.ExecutionHead.Hash()); err != nil {
		el.Close()
		return nil, err
	}
	return v, nil
}

// PrepareReference verifies an exact caller-selected immutable reference.
// The CLI uses this path. PrepareExecution can combine references and simulate the whole call.
func (v *ExecutionView) PrepareReference(ctx context.Context, client *http.Client, origin *url.URL, domain bridge.SourceDomain, ref common.Hash, nonce, width uint64, budget int64) (Proof, Transaction, error) {
	p, err := BuildRange(ctx, client, origin, domain, ref, nonce, width, budget)
	if err != nil {
		return Proof{}, Transaction{}, err
	}
	if err = v.image.CheckOutboxIdentity(p.Identity); err != nil {
		return Proof{}, Transaction{}, err
	}
	opening, err := v.opening(ctx, client, origin, p)
	if err != nil {
		return Proof{}, Transaction{}, err
	}
	data, err := batchCalldata([]selection{{Proof: p, auth: rootAuthentication{opening: opening}}}, ExecutionOptions{})
	if err != nil {
		return Proof{}, Transaction{}, err
	}
	tx, err := v.transaction(ctx, data)
	if err != nil {
		return Proof{}, Transaction{}, err
	}
	return p, tx, nil
}

func (v *ExecutionView) transaction(ctx context.Context, data []byte) (Transaction, error) {
	if err := v.cut.Canonical(ctx, v.el); err != nil {
		return Transaction{}, err
	}
	return Transaction{To: v.dispatcher, Data: data, BlockHash: v.cut.ExecutionHead.Hash()}, nil
}

// The range is already bound to the approved Outbox by CheckOutboxIdentity
// or by discovery under the exact source descriptor and tree ID.
func (v *ExecutionView) opening(ctx context.Context, client *http.Client, origin *url.URL, p Proof) (bridge.RootProof, error) {
	var proof bridge.RootProof
	err := p.Identity.Validate()
	if err != nil {
		return proof, err
	}
	cache, err := v.call(ctx, v.dispatcher, bridge.RootAuthenticationCall(p.Identity.RootGlobalCount, p.Identity.Root))
	if err != nil {
		return proof, err
	}
	authenticated, _, err := bridge.DecodeRootAuthentication(cache)
	if err != nil {
		return proof, err
	}
	if !authenticated {
		if origin == nil {
			return proof, errors.New("uncached root requires a static evidence mirror")
		}
		raw, err := readObject(ctx, client, origin, fmt.Sprintf("v1/root-evidence/%s.bin", p.Evidence), 1<<20)
		if err != nil {
			return proof, err
		}
		if crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ROOT_EVIDENCE_V1")), crypto.Keccak256(raw)) != p.Evidence {
			return proof, errors.New("RootEvidence identity mismatch")
		}
		var record []byte
		record, proof, err = bridge.DecodeRootEvidence(raw)
		if err != nil {
			return proof, err
		}
		post, id, err := v.cut.Record(ctx, v.el, proof.Height)
		if err != nil {
			return proof, err
		}
		if id != proof.AcceptedID {
			return proof, errors.New("accepted endpoint replaced")
		}
		if (post.Outbox.Count == p.Identity.RootGlobalCount) != (len(proof.OutboxAccount) == 0) {
			return proof, errors.New("wrong proof shape for accepted checkpoint")
		}

		if !bytes.Equal(record, post.RecordABI()) {
			return proof, errors.New("accepted record differs from Settlement")
		}
		opening := bridge.OutboxOpening{Account: proof.OutboxAccount, Count: proof.Tree.Count, Root: proof.Tree.Root}
		if err = v.image.VerifyAcceptedRoot(post, p.Identity, opening); err != nil {
			return proof, err
		}
	}
	return proof, nil
}
