package dapublisher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/txmanager"
)

var errRegistrationMissing = errors.New("compact publication requires canonical registration")

// A peer's provisional registration alone cannot support a new compact
// signature. The account has already reconciled through head. Missing
// historical evidence leaves the full publication path available.
func (a *account) compactEvidence(ctx context.Context, nonce uint64, head *types.Header, mask *big.Int) bool {
	// A confirmed local full call is sufficient even when the provider
	// cannot serve historical state. Keep the two proof sources independent.
	if nonce > 0 && a.lowerFullPublication(ctx, nonce, head, mask) {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, a.manager.Policy.RPCTimeout)
	defer cancel()
	final, err := a.client.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil || final.Number.Cmp(head.Number) > 0 || final.Number.Uint64() < a.view.FromBlock ||
		a.checkCanonical(ctx, final.Number.Uint64(), final.Hash()) != nil || a.view.verifyTarget(ctx, a.client, final.Hash()) != nil {
		return false
	}
	coverage, err := a.bitmap(ctx, a.task, final)
	return err == nil && coverage.Sign() != 0
}

func (a *account) lowerFullPublication(ctx context.Context, nonce uint64, head *types.Header, mask *big.Int) bool {
	ctx, cancel := context.WithTimeout(ctx, a.manager.Policy.RPCTimeout)
	defer cancel()
	// Check only positions in this Batch, independent of how long this
	// sender has been publishing or which position registered it.
	for i := range a.task.BatchHashes {
		if mask.Bit(i) == 0 {
			continue
		}
		member, e := a.member(uint32(i))
		if e != nil || member.Nonce == nil || *member.Nonce >= nonce {
			continue
		}
		r, e := a.manager.Record(*member.Nonce)
		if e != nil || !member.matches(r.Intent.Publication) || r.Intent.Publication.Offset != member.Index {
			continue
		}
		if a.confirmFull(ctx, head, member, r) {
			return true
		}
	}
	return false
}

func (a *account) confirmFull(ctx context.Context, head *types.Header, o *publicationObservation, r txmanager.Record) bool {
	inc := r.Included
	if inc == nil || inc.External || inc.Status != types.ReceiptStatusSuccessful || inc.Height > head.Number.Uint64() {
		return false
	}
	contract, err := registryABI()
	if err != nil {
		return false
	}
	for _, version := range r.Versions {
		if version.Hash != inc.Hash {
			continue
		}
		var tx types.Transaction
		if tx.UnmarshalBinary(version.Raw) != nil || tx.Hash() != inc.Hash || tx.Nonce() != *o.Nonce || tx.To() == nil || *tx.To() != o.Target.Address || tx.ChainId().Cmp(a.Domain.ChainID) != 0 || !bytes.HasPrefix(tx.Data(), contract.Methods[publishDAMethod].ID) {
			return false
		}
		sender, err := types.Sender(types.LatestSignerForChainID(a.Domain.ChainID), &tx)
		if err != nil || sender != a.Domain.Sender {
			return false
		}
		if _, err = o.frozenPublication(&tx); err != nil {
			return false
		}
		receipt, err := canonicalReceipt(ctx, a.client, inc.Hash)
		if err != nil || receipt == nil || receipt.BlockHash != inc.Block || receipt.BlockNumber.Uint64() != inc.Height {
			return false
		}
		pos := frozenPosition{o.Target.Address, o.BatchID, o.Index, o.VersionedHash}
		ok, err := pos.localReceipt(contract.Events["DAPublished"], receipt, blobRange{o.Index, blobCount(tx.BlobHashes())})
		return ok && err == nil
	}
	return false
}

// A compact nonce whose registration disappeared cannot be repaired by a
// higher nonce from the same account. Keep watching the original liability.
func (a *account) checkRegistration(ctx context.Context, next uint64, r txmanager.Record) error {
	tx, err := r.Versions[len(r.Versions)-1].Request()
	if err != nil {
		return err
	}
	o := a.task
	if isCompact(tx) {
		mask, err := a.bitmap(ctx, o, a.view.Head)
		if err != nil {
			return err
		}
		if mask.Sign() == 0 {
			if *o.Nonce != next {
				o.RegistrationMissingSince = time.Time{}
				return fmt.Errorf("%w: resolve nonce %d before compact nonce %d", txmanager.ErrBusy, next, *o.Nonce)
			}
			if o.RegistrationMissingSince.IsZero() {
				o.RegistrationMissingSince = time.Now().UTC()
			}
			return fmt.Errorf("%w: Batch %s target %s nonce %d waiting %s", errRegistrationMissing, o.BatchID, o.Target.Key(), *o.Nonce, time.Since(o.RegistrationMissingSince))
		}
	}
	o.RegistrationMissingSince = time.Time{}
	return nil
}
