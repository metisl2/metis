package txmanager

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	"github.com/metisl2/metis/protocol"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const UnboundedDA = "UNBOUNDED_BY_SIGNED_TX"
const NoDA = "NO_ADDITIONAL_DA_FEE"

type DAQuote struct {
	EstimatedOpenTime                               uint64
	ProductionSource                                string
	Coinbase                                        common.Address
	Parent                                          common.Hash
	ProtocolVersion                                 protocol.ProtocolVersion
	ExecutionTime                                   uint64
	Units, PriceWei                                 uint64
	EstimateWei, ReserveWei, EstimatedNetworkFeeWei *big.Int
}

type Reservation struct {
	BlobGas                                         uint64
	MaxBlobFeeWei                                   *big.Int `json:",omitempty"`
	ValueWei, MaxExecutionFeeWei, OperatingTotalWei *big.Int
	DAExposure                                      string
	DA                                              *DAQuote `json:",omitempty"`
}

func reservation(tx *types.Transaction, q *DAQuote) (*Reservation, error) {
	exec := new(big.Int).Mul(tx.GasFeeCap(), new(big.Int).SetUint64(tx.Gas()))
	r := &Reservation{ValueWei: tx.Value(), MaxExecutionFeeWei: exec, OperatingTotalWei: new(big.Int).Add(tx.Value(), exec), DAExposure: NoDA}
	if tx.Type() == types.BlobTxType {
		r.BlobGas = tx.BlobGas()
		r.MaxBlobFeeWei = new(big.Int).Mul(tx.BlobGasFeeCap(), new(big.Int).SetUint64(r.BlobGas))
		r.OperatingTotalWei.Add(r.OperatingTotalWei, r.MaxBlobFeeWei)
	}
	if q != nil {
		estimated := new(big.Int).Mul(new(big.Int).SetUint64(q.Units), new(big.Int).SetUint64(q.PriceWei))
		if q.Parent == (common.Hash{}) || q.ProtocolVersion == 0 || q.ExecutionTime == 0 || q.EstimateWei == nil || q.EstimateWei.Cmp(estimated) != 0 || q.ReserveWei == nil || q.ReserveWei.Cmp(estimated) < 0 {
			return nil, errors.New("invalid DA fee reservation")
		}
		if q.EstimatedNetworkFeeWei == nil || q.EstimatedNetworkFeeWei.Cmp(estimated) < 0 || q.EstimatedNetworkFeeWei.Cmp(new(big.Int).Add(exec, estimated)) > 0 {
			return nil, errors.New("invalid estimated total network fee")
		}
		r.DAExposure = UnboundedDA
		r.DA = q
		r.OperatingTotalWei.Add(r.OperatingTotalWei, q.ReserveWei)
	}
	return r, nil
}

// PendingExposure uses the greatest total among competing versions of one
// nonce. Unreturned signing requests count even if they have no known tx hash.
type PendingExposure struct {
	OperatingTotalWei, MaxSignedFieldsWei *big.Int
	UnboundedDA                           bool
	UnknownSignatures                     uint64
}

func (r Record) PendingExposure() PendingExposure {
	out := PendingExposure{OperatingTotalWei: new(big.Int), MaxSignedFieldsWei: new(big.Int)}
	if r.Included != nil {
		return out
	}
	for _, v := range r.Versions {
		unknown := v.SigningAttempts
		if len(v.Raw) != 0 && unknown > 0 {
			unknown--
		}
		if len(v.Raw) == 0 && unknown == 0 {
			unknown = 1
		}
		out.UnknownSignatures += unknown
		risk := v.Reservation
		hard := new(big.Int).Add(risk.ValueWei, risk.MaxExecutionFeeWei)
		if risk.MaxBlobFeeWei != nil {
			hard.Add(hard, risk.MaxBlobFeeWei)
		}
		if out.MaxSignedFieldsWei.Cmp(hard) < 0 {
			out.MaxSignedFieldsWei.Set(hard)
		}
		if out.OperatingTotalWei.Cmp(risk.OperatingTotalWei) < 0 {
			out.OperatingTotalWei.Set(risk.OperatingTotalWei)
		}
		out.UnboundedDA = out.UnboundedDA || risk.DAExposure == UnboundedDA
	}
	return out
}

type DAReceiptReader interface {
	DACharge(context.Context, common.Hash, common.Hash, *big.Int) (*big.Int, error)
}

func (m *Manager) chargeInclusion(ctx context.Context, v Version, i *Inclusion) error {
	if v.Reservation.DA == nil {
		return nil
	}
	c, ok := m.chain.(DAReceiptReader)
	if !ok {
		return errors.New("canonical DA fee reader required for Metis inclusion")
	}
	actual, err := c.DACharge(ctx, i.Hash, i.Block, i.ExecutionFee)
	if err != nil {
		return err
	}
	if actual == nil || actual.Sign() < 0 {
		return errors.New("invalid actual DA charge")
	}
	i.ActualDAWei = actual
	i.DAOverReserveWei = new(big.Int).Sub(actual, v.Reservation.DA.ReserveWei)
	if i.DAOverReserveWei.Sign() < 0 {
		i.DAOverReserveWei.SetUint64(0)
	}
	return nil
}

func overageKey(id common.Hash) []byte { return append([]byte("da-overrun/"), id[:]...) }
func (m *Manager) checkSpending(id common.Hash) error {
	prefix := overageKey(id)
	it, err := m.db.NewIter(&pebble.IterOptions{LowerBound: prefix})
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	if it.First() && bytes.HasPrefix(it.Key(), prefix) {
		return fmt.Errorf("DA reserve exceeded at nonce %d: new spending authorization required", binary.BigEndian.Uint64(it.Key()[len(prefix):]))
	}
	return it.Error()
}

// AccountExposure sums unresolved nonce liabilities in the reconciled journal.
// Reorgs may reopen several nonces; only one version of each nonce can land.
func (m *Manager) AccountExposure() (PendingExposure, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := PendingExposure{OperatingTotalWei: new(big.Int), MaxSignedFieldsWei: new(big.Int)}
	next, err := m.nextNonce()
	if err != nil {
		return out, err
	}
	err = m.eachPending(next, func(_ uint64, r Record) {
		risk := r.PendingExposure()
		out.UnboundedDA = out.UnboundedDA || risk.UnboundedDA
		out.UnknownSignatures += risk.UnknownSignatures
		out.MaxSignedFieldsWei.Add(out.MaxSignedFieldsWei, risk.MaxSignedFieldsWei)
		out.OperatingTotalWei.Add(out.OperatingTotalWei, risk.OperatingTotalWei)
	})
	return out, err
}

func (m *Manager) eachPending(next uint64, visit func(uint64, Record)) error {
	it, err := m.db.NewIter(&pebble.IterOptions{LowerBound: nonceKey(next), UpperBound: []byte(nonceRecordEnd)})
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	for it.First(); it.Valid(); it.Next() {
		if len(it.Key()) != len(nonceRecordPrefix)+8 {
			return errors.New("invalid nonce record key")
		}
		nonce := binary.BigEndian.Uint64(it.Key()[len(nonceRecordPrefix):])
		r, err := decodeRecord(nonce, it.Value())
		if err != nil {
			return err
		}
		if r.Included == nil {
			visit(nonce, r)
		}
	}
	return it.Error()
}
