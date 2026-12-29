package consensus

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
)

type reusedEnvelopes [][]byte

func (raw reusedEnvelopes) Select(protocol.Head, *types.Header, uint64) ([][]byte, error) {
	return raw, nil
}

func TestDraftDecodeReuse(t *testing.T) {
	signer := types.LatestSignerForChainID(big.NewInt(1))
	var raw reusedEnvelopes
	var expected [][]byte
	// Entries 1/3 and 4/6 form distinct failed account suffixes. The
	// earlier nonce from account 1 and both entries from account 3 survive.
	for i, id := range []byte{1, 1, 3, 1, 2, 3, 2} {
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{id}, 32))
		if err != nil {
			t.Fatal(err)
		}
		nonce := []uint64{0, 1, 0, 2, 0, 1, 1}[i]
		tx, err := types.SignNewTx(key, signer, &types.LegacyTx{Nonce: nonce, Data: []byte{byte(i)}})
		if err != nil {
			t.Fatal(err)
		}
		envelope, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, envelope)
		expected = append(expected, bytes.Clone(envelope))
	}
	reveals := []protocol.KeyRevealCommitment{{Sequence: 3}}
	d, err := selectDraft(raw, protocol.Head{}, nil, 4096, reveals, signer)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range raw {
		clear(b)
	}
	slots := d.entries
	check := func(indices ...int) {
		t.Helper()
		n, err := d.TransactionCount()
		if err != nil || n != len(indices) {
			t.Fatal(n, err)
		}
		input := d.input()
		if len(input.KeyReveals) != 1 || input.KeyReveals[0] != reveals[0] {
			t.Fatal("dropped reveal")
		}
		for i, j := range indices {
			if !bytes.Equal(input.Transactions[i], expected[j]) {
				t.Fatal("changed draft", i, j)
			}
		}
		for _, e := range slots[n:] {
			if e.raw != nil || e.tx != nil || e.hasSender || e.sender != (common.Address{}) {
				t.Fatal("retained removed entry")
			}
		}
	}
	check(0, 1, 2, 3, 4, 5, 6)
	first, err := d.DecodeTransaction(0)
	if err != nil {
		t.Fatal(err)
	}
	if slots[1].tx != nil || slots[6].tx != nil {
		t.Fatal("decoded suffix before trimming")
	}
	trim := func(i int) error {
		return d.trim(fmt.Errorf("admission: %w", &execution.TransactionError{Index: i, Err: errors.New("nonce")}))
	}
	if err := trim(1); err != nil {
		t.Fatal(err)
	}
	check(0, 2, 4, 5, 6)
	second, last := slots[1].tx, slots[3].tx
	if first != slots[0].tx || second == nil || last == nil || !slots[3].hasSender {
		t.Fatal("lost draft cache")
	}
	if err := trim(2); err != nil {
		t.Fatal(err)
	}
	check(0, 2, 5)
	for i, want := range []*types.Transaction{first, second, last} {
		got, err := d.DecodeTransaction(i)
		if err != nil || got != want || got.Data()[0] != []byte{0, 2, 5}[i] {
			t.Fatal("reused wrong envelope", i, err)
		}
	}
	for _, i := range []int{-1, 3} {
		failure := &execution.TransactionError{Index: i, Err: errors.New("invalid index")}
		if !errors.Is(d.trim(failure), failure) {
			t.Fatal("replaced index failure")
		}
		if _, err := d.DecodeTransaction(i); err == nil {
			t.Fatal("accepted invalid index")
		}
	}
	check(0, 2, 5)
	if err := d.trim(&execution.BlockSizeError{Excess: uint64(len(expected[5]) + 1)}); err != nil {
		t.Fatal(err)
	}
	check(0)
	if slots[0].tx != first {
		t.Fatal("lost kept prefix")
	}
	if err := d.trim(&execution.BlockSizeError{Excess: uint64(len(expected[0]))}); err != nil {
		t.Fatal(err)
	}
	check()
	another := newDraft(expected, nil, signer)
	other, err := another.DecodeTransaction(0)
	if err != nil || other == first {
		t.Fatal("reused across drafts", err)
	}
	wrongChain := newDraft(expected, nil, types.LatestSignerForChainID(big.NewInt(2)))
	if err := wrongChain.skipAccountSuffix(0); !errors.Is(err, types.ErrInvalidChainId) {
		t.Fatal("reused sender across chains", err)
	}
	unsigned, err := types.NewTx(&types.LegacyTx{}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{unsigned, {0xff}} {
		failed := newDraft([][]byte{expected[0], bad}, nil, signer)
		if err := failed.skipAccountSuffix(0); err == nil {
			t.Fatal("ignored invalid suffix")
		}
	}
}
