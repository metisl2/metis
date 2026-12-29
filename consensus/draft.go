package consensus

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/txpool"
)

// A draft belongs to one builder and one parent. Trimming moves whole
// entries. Transactions and sender lookups never follow a reused index.
type candidateDraft struct {
	entries []draftEntry
	reveals []protocol.KeyRevealCommitment
	signer  types.Signer
}

type draftEntry struct {
	raw       []byte
	tx        *types.Transaction
	sender    common.Address
	hasSender bool
}

// Pool.Select marshals fresh envelopes and transfers them to the caller.
// A different source can keep its buffers, so isolate them before any retry.
func selectDraft(source TransactionSource, parent protocol.Head, header *types.Header, budget uint64, reveals []protocol.KeyRevealCommitment, signer types.Signer) (*candidateDraft, error) {
	var raw [][]byte
	if source != nil {
		var err error
		raw, err = source.Select(parent, header, budget)
		if err != nil {
			return nil, err
		}
	}
	d := newDraft(raw, reveals, signer)
	if _, owned := source.(*txpool.Pool); !owned {
		for i := range d.entries {
			d.entries[i].raw = bytes.Clone(d.entries[i].raw)
		}
	}
	return d, nil
}

// A single synchronous quote can borrow its envelopes for the duration
// of pre-execution. Only selectDraft retains them across attempts.
func newDraft(raw [][]byte, reveals []protocol.KeyRevealCommitment, signer types.Signer) *candidateDraft {
	d := &candidateDraft{entries: make([]draftEntry, len(raw)), reveals: reveals, signer: signer}
	for i, b := range raw {
		d.entries[i].raw = b
	}
	return d
}

func (d *candidateDraft) input() protocol.CandidateInput {
	input := protocol.CandidateInput{Transactions: make([][]byte, len(d.entries)), KeyReveals: d.reveals}
	for i := range d.entries {
		input.Transactions[i] = d.entries[i].raw
	}
	return input
}

func (d *candidateDraft) TransactionCount() (int, error) { return len(d.entries), nil }
func (d *candidateDraft) DecodeTransaction(i int) (*types.Transaction, error) {
	if i < 0 || i >= len(d.entries) {
		return nil, errors.New("draft index out of range")
	}
	tx, err := d.entries[i].decode()
	if err != nil {
		return nil, &protocol.TransactionEncodingError{Err: err}
	}
	return tx, nil
}

func (e *draftEntry) decode() (*types.Transaction, error) {
	if e.tx == nil {
		tx := new(types.Transaction)
		if err := tx.UnmarshalBinary(e.raw); err != nil {
			return nil, err
		}
		e.tx = tx
	}
	return e.tx, nil
}

// This signer is only used to remove the failed account suffix. Execution
// derives its historical signer separately from the candidate header.
func (d *candidateDraft) sender(i int) (common.Address, error) {
	e := &d.entries[i]
	if !e.hasSender {
		tx, err := e.decode()
		if err != nil {
			return common.Address{}, err
		}
		e.sender, err = types.Sender(d.signer, tx)
		if err != nil {
			return common.Address{}, err
		}
		e.hasSender = true
	}
	return e.sender, nil
}

func (d *candidateDraft) truncate(n int) {
	clear(d.entries[n:])
	d.entries = d.entries[:n]
}

func (d *candidateDraft) trim(cause error) error {
	if size, ok := errors.AsType[*execution.BlockSizeError](cause); ok && len(d.entries) > 0 {
		remaining := size.Excess
		keep := len(d.entries)
		for keep > 0 {
			keep--
			removed := uint64(len(d.entries[keep].raw))
			if removed >= remaining {
				break
			}
			remaining -= removed
		}
		d.truncate(keep)
		return nil
	}
	var invalid *execution.TransactionError
	if !errors.As(cause, &invalid) || invalid.Index < 0 || invalid.Index >= len(d.entries) {
		return cause
	}
	return d.skipAccountSuffix(invalid.Index)
}

func (d *candidateDraft) skipAccountSuffix(index int) error {
	account, err := d.sender(index)
	if err != nil {
		return err
	}
	keep := index
	for i := index + 1; i < len(d.entries); i++ {
		next, err := d.sender(i)
		if err != nil {
			return err
		}
		if next != account {
			d.entries[keep] = d.entries[i]
			keep++
		}
	}
	d.truncate(keep)
	return nil
}
