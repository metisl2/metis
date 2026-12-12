package executorrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/l1source/checkpoint"
)

var (
	verifyFinalityMethod     = abimethod.New("verify(bytes,bytes)")
	outboxMethod             = abimethod.New("outbox()")
	outboxCodeHashMethod     = abimethod.New("outboxCodeHash()")
	readAcceptedRecordMethod = abimethod.New("readAcceptedRecord(uint64)")
	finalityMethod           = abimethod.New("finality()")
	settlementMethod         = abimethod.New("settlement()")
	verifierMethod           = abimethod.New("verifier()")
	historyRegistryMethod    = abimethod.New("historyRegistry()")
)

type publicationRoute struct {
	Beacon, Execution                    string
	Registry, Finality, FinalityVerifier common.Address
}

type contractView struct {
	client *rpc.Client
	hash   common.Hash
}

func (v contractView) call(ctx context.Context, to common.Address, method abimethod.Method, args []byte) ([]byte, error) {
	data := append(method.ID[:], args...)
	var raw hexutil.Bytes
	input := struct {
		To    common.Address `json:"to"`
		Input hexutil.Bytes  `json:"input"`
	}{to, data}
	err := v.client.CallContext(ctx, &raw, "eth_call", input, rpc.BlockNumberOrHashWithHash(v.hash, true))
	if err != nil {
		return nil, fmt.Errorf("%s at %s: %w", method.Signature, to, err)
	}
	return raw, nil
}

var verifierArgs = func() abi.Arguments {
	raw, err := abi.NewType("bytes", "", nil)
	if err != nil {
		panic(err)
	}
	return abi.Arguments{{Type: raw}, {Type: raw}}
}()

func (v contractView) verifyFinality(ctx context.Context, verifier common.Address, route checkpoint.AcceptedRoute, a publication.Authentication) error {
	expected := bytes.Join([][]byte{route.Network[:], common.LeftPadBytes(route.Address[:], common.HashLength),
		route.Instance[:], route.SettlementProfile[:], a.Checkpoint[:], a.Accepted[:]}, nil)
	if !bytes.Equal(a.PublicValues, expected) {
		return errors.New("accepted finality public values differ from approved route")
	}
	input, err := verifierArgs.Pack(a.PublicValues, a.Proof)
	if err != nil {
		return err
	}
	result, err := v.call(ctx, verifier, verifyFinalityMethod, input)
	if err != nil {
		return err
	}
	if !bytes.Equal(result, common.LeftPadBytes([]byte{1}, common.HashLength)) {
		return errors.New("exact frozen proof not usable at settlement route")
	}
	return nil
}

func (v contractView) outbox(ctx context.Context, dispatcher common.Address) (common.Address, common.Hash, error) {
	raw, err := v.call(ctx, dispatcher, outboxMethod, nil)
	if err != nil {
		return common.Address{}, common.Hash{}, err
	}
	addr := common.BytesToAddress(raw)
	if addr == (common.Address{}) || !bytes.Equal(raw, common.LeftPadBytes(addr[:], common.HashLength)) {
		return common.Address{}, common.Hash{}, errors.New("invalid route Outbox address")
	}
	raw, err = v.call(ctx, dispatcher, outboxCodeHashMethod, nil)
	if err != nil {
		return common.Address{}, common.Hash{}, err
	}
	if len(raw) != common.HashLength || common.Hash(raw) == (common.Hash{}) {
		return common.Address{}, common.Hash{}, errors.New("invalid route Outbox code hash")
	}
	return addr, common.Hash(raw), nil
}
