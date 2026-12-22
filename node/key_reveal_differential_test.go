package node

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/binary"
	"math/big"
	"math/rand/v2"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

type keyRevealObservation struct {
	PendingLedger map[common.Hash]hexutil.Bytes
	Records       []hexutil.Bytes
	Pending       map[uint64]hexutil.Bytes
	Count         uint64
	Slots         map[common.Hash]common.Hash
	Balances      map[common.Address]common.Hash
	Fees          [][2]uint64
	Deposits      [][2]uint64
}

func TestSeededKeyRevealDifferential(t *testing.T) {
	t.Parallel()
	const seed = 0x4d45544953
	rng := rand.New(rand.NewPCG(seed, 0))
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub, escrow, vault := f.n.frozen.Hub, f.n.frozen.Escrow, f.n.frozen.OperationsVault
	initialPayout, refund := common.Address(f.n.native.Members[0].Beneficiary), common.HexToAddress("0xb002")
	key := func(index byte) *ecdsa.PrivateKey {
		t.Helper()
		k, err := crypto.ToECDSA(common.Hash{31: index}.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	index, signer := uint64(0), f.seq
	observe := func(reveals []revealFixture, txs ...[]byte) {
		t.Helper()
		refs, sidecars := revealInputs(t, f.n.image.NetworkInstanceID(), reveals)
		coinbase := common.Address(f.n.native.Members[index].Beneficiary)
		f.block(consensus.Offer{Index: index, Signer: signer, KeyRevealWitnesses: sidecars, Input: protocol.Quote{
			BidGwei: 1, KeyReveals: refs, Transactions: txs,
		}})
		f.captureAccessList()
		db := f.el()
		native := f.replica.native
		result := &keyRevealObservation{
			Records: []hexutil.Bytes{}, Pending: make(map[uint64]hexutil.Bytes),
			PendingLedger: make(map[common.Hash]hexutil.Bytes),
			Slots:         make(map[common.Hash]common.Hash), Balances: make(map[common.Address]common.Hash),
			Fees: [][2]uint64{}, Deposits: [][2]uint64{},
		}
		var err error
		result.Count, err = native.PendingKeyCount()
		if err != nil {
			t.Fatal(err)
		}
		rows, err := native.AuditLedger()
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			switch row.Namespace {
			case state.PendingCreationByApplicantNamespace, state.PendingRotationBySequencerNamespace,
				state.PendingValidatorKeyNamespace, state.PendingKeySequencesNamespace:
				result.PendingLedger[common.Hash(row.Path)] = row.Data
			}
		}
		liability := common.Hash{31: 2} // DepositEscrow.escrowLiability.
		result.Slots[liability] = db.GetState(escrow, liability)
		for _, address := range []common.Address{escrow, vault, initialPayout, coinbase, refund, fixtureAddress(f.other)} {
			result.Balances[address] = db.GetBalance(address).Bytes32()
		}
		if _, ok := result.Balances[f.replica.CurrentHeader().Coinbase]; !ok {
			t.Fatal("missing header beneficiary balance")
		}
		if db.GetBalance(escrow).Cmp(new(uint256.Int).SetBytes(result.Slots[liability].Bytes())) < 0 {
			t.Fatal("escrow balance below liability")
		}
		for seq := uint64(1); seq <= native.ConsumedSequence; seq++ {
			record := requestAt(t, native, seq)
			wire, err := protocol.MarshalSSZ(&record)
			if err != nil {
				t.Fatal(err)
			}
			result.Records = append(result.Records, wire)
			if record.Status == state.PendingKey {
				request, err := native.PendingKeyRequest(seq)
				if err != nil {
					t.Fatal(err)
				}
				encoded, err := request.Encode()
				if err != nil {
					t.Fatal(err)
				}
				result.Pending[seq] = encoded[:]
			}
			// The Escrow maps principal (two slots) and tips (five slots) separately.
			for mapping, width := range [2]int{2, 5} {
				var input [64]byte
				binary.BigEndian.PutUint64(input[24:32], seq)
				input[63] = byte(mapping)
				slot := new(uint256.Int).SetBytes(crypto.Keccak256(input[:]))
				for range width {
					result.Slots[slot.Bytes32()] = db.GetState(escrow, slot.Bytes32())
					slot.AddUint64(slot, 1)
				}
			}
		}
		calls, err := f.replica.InstalledView().SystemCalls(t.Context(), f.replica.Head().H)
		if err != nil {
			t.Fatal(err)
		}
		for _, call := range calls.Calls {
			if call.To != escrow {
				continue
			}
			switch {
			case bytes.HasPrefix(call.Input, f.escrow.Methods["resolveKeyRevealFee"].ID):
				result.Fees = append(result.Fees, [2]uint64{binary.BigEndian.Uint64(call.Input[28:36]), uint64(call.Input[67])})
			case bytes.HasPrefix(call.Input, f.escrow.Methods["resolve"].ID):
				result.Deposits = append(result.Deposits, [2]uint64{binary.BigEndian.Uint64(call.Input[28:36]), uint64(call.Input[163])})
			}
		}
		f.steps[len(f.steps)-1].KeyRevealObservation = result
	}

	owner := crypto.PubkeyToAddress(key(4).PublicKey)
	observe(nil, f.tx(3, owner, 40_000_000, ""),
		f.tx(4, hub, 0, "proposeKeyRevealTimeout", uint64(2)),
		f.tx(4, hub, 0, "authorizeSequencerCreation", fixtureAddress(f.other)),
		f.tx(4, hub, 0, "revokeSequencerCreation", fixtureAddress(f.other)),
		f.tx(3, hub, 1, "createSequencer", refund, uint64(1), hubKeyReveal{f.keyID(testkeys.PublicKey(key(10))), refund, new(big.Int)}))
	if f.replica.native.ConsumedSequence != 1 {
		t.Fatal("revoked authorization allowed creation")
	}
	// Vary funded principal and sponsor Tips reproducibly. The first two
	// applicants reveal the same key, while the remaining requests expire.
	var txs [][]byte
	applicants := rng.Perm(protocol.MaxRequestPrefix)
	const firstApplicant = 40
	for i, applicant := range applicants {
		operator := byte(10 + i)
		if i == 1 {
			operator = 10
		}
		txs = append(txs, f.createSequencer(byte(firstApplicant+applicant), operator, f.n.native.MinBond+rng.Uint64N(9))...)
		txs = append(txs, f.txWei(3, escrow, big.NewInt(1+rng.Int64N(127)), "increaseKeyRevealTip", uint64(i+2)))
	}
	observe(nil, txs...)
	if count, err := f.replica.native.PendingKeyCount(); err != nil || count != protocol.MaxRequestPrefix {
		t.Fatalf("pending capacity: %d, %v", count, err)
	}
	observe([]revealFixture{f.reveal(2, key(10)), f.reveal(3, key(10))},
		f.txWei(3, escrow, big.NewInt(1+rng.Int64N(127)), "increaseKeyRevealTip", uint64(2)))
	if requestAt(t, f.replica.native, 2).Status != state.Accepted || requestAt(t, f.replica.native, 3).Status != state.Rejected {
		t.Fatal("duplicate-key activation did not settle one accepted and one rejected request")
	}

	f.outcome(protocol.NoReveal, 0, f.seq)
	index, signer = 1, f.other
	tip := big.NewInt(1 + rng.Int64N(127))
	payment := new(big.Int).Add(f.keyRevealCharge(), tip)
	observe(nil,
		f.tx(4, hub, 0, "proposeKeyRevealTimeout", uint64(8)),
		f.txWei(3, hub, payment, "setSequencerKey", uint64(0), hubKeyReveal{f.keyID(testkeys.PublicKey(key(30))), refund, tip}),
		f.tx(3, hub, 0, "exitSequencer", uint64(0)),
		f.txWei(4, hub, payment, "appointValidator", refund, hubKeyReveal{f.keyID(testkeys.PublicKey(key(31))), refund, tip}),
		f.txWei(4, hub, payment, "appointValidator", refund, hubKeyReveal{f.n.native.ValidatorKey.KeyID, refund, tip}),
		f.tx(byte(firstApplicant+applicants[0]), hub, 0, "nominateOwner", uint64(2), fixtureAddress(f.other)))
	nomination := f.replica.native.ConsumedSequence
	if requestAt(t, f.replica.native, nomination-3).Status != state.PendingKey {
		t.Fatal("same-height exit must revert while the rotation occupies the member slot")
	}
	observe(nil,
		f.tx(3, hub, 0, "exitSequencer", uint64(0)),
		f.txWei(byte(firstApplicant+applicants[0]), hub, payment, "setSequencerKey", uint64(2), hubKeyReveal{f.keyID(testkeys.PublicKey(key(32))), refund, tip}))
	if requestAt(t, f.replica.native, nomination-3).Status != state.Cancelled {
		t.Fatal("exit failed to cancel the earlier rotation")
	}
	observe([]revealFixture{f.reveal(f.replica.native.ConsumedSequence, key(32))},
		f.tx(3, hub, 0, "acceptOwner", uint64(2), nomination))
	role := f.replica.native.Members[2]
	if role.Owner != state.Address(fixtureAddress(f.other)) || role.Key.KeyID != f.keyID(testkeys.PublicKey(key(32))) {
		t.Fatal("same-height Reveal and AcceptOwner did not both apply")
	}
	observe(nil, f.tx(4, hub, 0, "setKeyRevealDAFee", new(big.Int)),
		f.txWei(4, hub, new(big.Int), "appointValidator", refund, hubKeyReveal{f.n.native.ValidatorKey.KeyID, refund, new(big.Int)}))
	txs = nil
	for seq := uint64(2); seq <= f.replica.native.ConsumedSequence; seq++ {
		txs = append(txs, f.tx(3, escrow, 0, "claimKeyRevealFeeRefund", seq))
		if seq >= 3 && seq <= 17 {
			txs = append(txs, f.tx(3, escrow, 0, "claimRefund", seq))
		}
	}
	observe(nil, txs...)
	if !f.el().GetBalance(escrow).IsZero() {
		t.Fatal("refunds left cash in escrow")
	}
	f.recordKeyRevealAuthRoots()
}
