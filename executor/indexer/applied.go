package indexer

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/protocol/bridge"
)

var appliedTopic = crypto.Keccak256Hash([]byte("RootAuthenticated(uint64,bytes32,bytes32)"))

const missingPrefix = "e2m/missing/"

type MissingProof struct {
	Digest, Root, Transaction, Block common.Hash
	Count                            uint64
}

func appliedKey(digest common.Hash) []byte { return append([]byte("e2m/first/"), digest[:]...) }
func missingKey(digest common.Hash) []byte { return append([]byte(missingPrefix), digest[:]...) }

// Verified receipts establish the first digest. A proxy or contract wallet
// may hide the call bytes. Keep an independently repairable obligation even
// when the transaction input does not directly contain the Dispatcher call.
func indexAppliedProofs(batch *pebble.Batch, header *types.Header, txs types.Transactions, receipts types.Receipts, dispatcher common.Address) error {
	if len(txs) != len(receipts) {
		return errors.New("receipt and transaction counts differ")
	}
	for i, r := range receipts {
		tx := txs[i] // #nosec G602 -- checked against receipt count above.
		var proofs map[common.Hash][]byte
		for _, l := range r.Logs {
			if l.Address != dispatcher || len(l.Topics) == 0 || l.Topics[0] != appliedTopic {
				continue
			}
			if r.Status != types.ReceiptStatusSuccessful || len(l.Topics) != 3 || len(l.Data) != 32 || !l.Topics[1].Big().IsUint64() || l.Topics[1] == (common.Hash{}) || l.Topics[2] == (common.Hash{}) || common.Hash(l.Data) == (common.Hash{}) {
				return errors.New("invalid first Applied proof event")
			}
			if proofs == nil {
				proofs = directProofs(tx, dispatcher)
			}
			digest := common.Hash(l.Data)
			if proof, ok := proofs[digest]; ok {
				if err := batch.Set(appliedKey(digest), proof, nil); err != nil {
					return err
				}
				continue
			}
			missing := MissingProof{digest, l.Topics[2], tx.Hash(), header.Hash(), binary.BigEndian.Uint64(l.Topics[1][24:])}
			raw, err := json.Marshal(missing)
			if err != nil {
				return err
			}
			if err := batch.Set(missingKey(digest), raw, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func directProofs(tx *types.Transaction, dispatcher common.Address) map[common.Hash][]byte {
	proofs := make(map[common.Hash][]byte)
	if tx.To() == nil || *tx.To() != dispatcher {
		return proofs
	}
	for _, part := range bridge.AuthenticationRanges(tx.Data()) {
		if len(part.RootProof) != 0 {
			proofs[crypto.Keccak256Hash(part.RootProof)] = part.RootProof
		}
	}
	return proofs
}

func (x *Index) AppliedProof(digest common.Hash) ([]byte, error) {
	raw, err := x.get(appliedKey(digest))
	if err == nil && crypto.Keccak256Hash(raw) != digest {
		return nil, errors.New("stored first Applied proof digest mismatch")
	}
	return raw, err
}

func (x *Index) MissingAppliedProofs(limit int) ([]MissingProof, error) {
	if limit <= 0 {
		return nil, errors.New("positive proof page size required")
	}
	prefix := []byte(missingPrefix)
	it, err := x.db.NewIter(&pebble.IterOptions{LowerBound: prefix})
	if err != nil {
		return nil, err
	}
	defer func() { _ = it.Close() }()
	out := []MissingProof{}
	for it.First(); it.Valid() && bytes.HasPrefix(it.Key(), prefix) && len(out) < limit; it.Next() {
		var next MissingProof
		if err := json.Unmarshal(it.Value(), &next); err != nil {
			return nil, err
		}
		out = append(out, next)
	}
	return out, it.Error()
}

func (x *Index) RestoreAppliedProof(digest common.Hash, raw []byte) error {
	if len(raw) == 0 || crypto.Keccak256Hash(raw) != digest {
		return errors.New("first Applied proof digest mismatch")
	}
	if _, err := x.get(missingKey(digest)); err != nil {
		return err
	}
	b := x.db.NewBatch()
	defer func() { _ = b.Close() }()
	if err := b.Set(appliedKey(digest), raw, nil); err != nil {
		return err
	}
	if err := b.Delete(missingKey(digest), nil); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}
