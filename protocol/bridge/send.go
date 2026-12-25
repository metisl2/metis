package bridge

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

type Quote struct {
	SourceDomain           common.Hash
	FeeVersion             uint64
	Fee, RequiredValue     *big.Int
	ApprovalToken, Spender common.Address
	Enabled, Paused        bool
}

type Route struct {
	Underlying, Representation common.Address
	Kind, Decimals             uint8
	Generation                 uint32
	Directions                 uint8
}

const (
	AssetETH uint8 = iota + 1
	AssetMETIS
	AssetStandard
	AssetLegacy
)

// BothDirections is the immutable registration mask of every historical ERC20.
const BothDirections = 1<<EthereumToMetis | 1<<MetisToEthereum

func RouteCall(c common.Hash) []byte {
	raw, _ := encodeDelivery("route", abi.Arguments{word}, c)
	return raw
}

func DecodeRoute(raw []byte, direction uint8) (Route, error) {
	fields, err := unpack(abi.Arguments{addr, addr, kindArg, kindArg, {Type: abiType("uint32")}, kindArg}, raw)
	if err != nil {
		return Route{}, err
	}
	r := Route{fields[0].(common.Address), fields[1].(common.Address), fields[2].(uint8), fields[3].(uint8), fields[4].(uint32), fields[5].(uint8)}
	if direction > MetisToEthereum || r.Directions > BothDirections || r.Directions&(1<<direction) == 0 ||
		(r.Kind == AssetLegacy && r.Directions != BothDirections) ||
		r.Kind < AssetETH || r.Kind > AssetLegacy || r.Generation == 0 ||
		(r.Underlying == (common.Address{})) != (r.Kind == AssetETH) || r.Representation == (common.Address{}) ||
		(r.Kind <= AssetMETIS && r.Decimals != 18) {
		return Route{}, errors.New("invalid asset route or direction")
	}
	return r, nil
}

func (g GenericCall) QuoteCall() ([]byte, error) {
	if g.TargetGas == 0 || g.Target == (common.Address{}) {
		return nil, errors.New("invalid generic call")
	}
	return encodeDelivery("quoteGeneric", abi.Arguments{nonceArg, amountArg}, g.TargetGas, new(big.Int).SetUint64(uint64(len(g.Data))))
}

func (a AssetTransfer) QuoteCall() ([]byte, error) {
	if a.MappingCommitment == (common.Hash{}) || a.Amount == nil || a.Amount.Sign() <= 0 || a.Amount.BitLen() > 256 || a.Recipient == (common.Address{}) || a.RefundRecipient == (common.Address{}) {
		return nil, errors.New("invalid asset transfer")
	}
	return encodeDelivery("quoteAsset", assetArgs, a)
}

func DecodeQuote(raw []byte, d SourceDomain, asset bool) (Quote, error) {
	flag := abi.Argument{Type: abiType("bool")}
	args := abi.Arguments{word, nonceArg, amountArg, flag, flag}
	if asset {
		args = abi.Arguments{word, nonceArg, amountArg, amountArg, addr, addr, kindArg, flag}
	}
	v, err := unpack(args, raw)
	if err != nil {
		return Quote{}, err
	}
	domain, err := d.Hash()
	if err != nil || common.Hash(v[0].([32]byte)) != domain || v[1].(uint64) == 0 {
		return Quote{}, errors.New("wrong source or missing fee version")
	}
	q := Quote{SourceDomain: domain, FeeVersion: v[1].(uint64), Fee: v[2].(*big.Int), Paused: v[len(v)-1].(bool)}
	if asset {
		q.RequiredValue, q.ApprovalToken, q.Spender = v[3].(*big.Int), v[4].(common.Address), v[5].(common.Address)
		if v[6].(uint8) > 3 {
			return Quote{}, errors.New("invalid send status")
		}
		q.Enabled = v[6].(uint8) == 1
	} else {
		q.RequiredValue, q.Enabled = new(big.Int).Set(q.Fee), v[3].(bool)
	}
	return q, nil
}

func (q Quote) ValidateAsset(a AssetTransfer, r Route, direction uint8, escrow, outbox common.Address) error {
	token, spender := r.Underlying, escrow
	if direction == MetisToEthereum {
		token, spender = r.Representation, outbox
	}
	required := new(big.Int).Set(q.Fee)
	if direction == EthereumToMetis && r.Kind == AssetETH || direction == MetisToEthereum && r.Kind == AssetMETIS {
		token, spender = common.Address{}, common.Address{}
		required.Add(required, a.Amount)
	}
	if token != q.ApprovalToken || spender != q.Spender || required.Cmp(q.RequiredValue) != 0 {
		return errors.New("quote differs from registered principal, approval or service fee")
	}
	return nil
}

func (g GenericCall) Send(q Quote) ([]byte, error) {
	return encodeDelivery("sendGeneric", abi.Arguments{addr, rawBytes, nonceArg, word, nonceArg}, g.Target, g.Data, g.TargetGas, q.SourceDomain, q.FeeVersion)
}
func (a AssetTransfer) Send(q Quote) ([]byte, error) {
	return encodeDelivery("sendAsset", abi.Arguments{assetArgs[0], word, nonceArg}, a, q.SourceDomain, q.FeeVersion)
}

func AllowanceCall(owner, spender common.Address) []byte {
	data, _ := encodeDelivery("allowance", abi.Arguments{addr, addr}, owner, spender)
	return data
}
func ApproveCall(spender common.Address, amount *big.Int) ([]byte, error) {
	return encodeDelivery("approve", abi.Arguments{addr, amountArg}, spender, amount)
}

func (g GenericCall) Envelope(sender common.Address) (Envelope, error) {
	if sender == (common.Address{}) || g.Target == (common.Address{}) || g.TargetGas == 0 {
		return Envelope{}, errors.New("invalid generic envelope")
	}
	payload, err := callArgs.Pack(g.Target, g.Data, g.TargetGas)
	return Envelope{sender, GenericCallKind, payload}, err
}
func (a AssetTransfer) Envelope(sender common.Address) (Envelope, error) {
	if sender == (common.Address{}) || a.MappingCommitment == (common.Hash{}) || a.Amount == nil || a.Amount.Sign() <= 0 || a.Amount.BitLen() > 256 || a.Recipient == (common.Address{}) || a.RefundRecipient == (common.Address{}) {
		return Envelope{}, errors.New("invalid asset envelope")
	}
	payload, err := assetArgs.Pack(a)
	return Envelope{sender, AssetTransferKind, payload}, err
}
