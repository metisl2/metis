package execution

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/protocol"
	native "github.com/metisl2/metis/state"
)

// L2RequestHub storage slots. Genesis checks these against the compiler layout.
// The exported and allocated uint64 counters share the cursor word.
const (
	HubOwnerSlot              = 0
	HubPendingOwnerSlot       = 1
	HubInstanceSlot           = 2
	HubCursorSlot             = 3
	HubQueueSlot              = 4
	HubCreationAuthorizedSlot = 5
	HubKeyRevealDAFeeSlot     = 6
	HubSequencerSlot          = 7
	HubNominationSlot         = 8
)

func (f NormalContext) verifyRequestContracts(db *state.StateDB, executionTime uint64) error {
	version, err := f.Schedule.RequireVersion(executionTime)
	if err != nil {
		return err
	}
	rules := f.Schedule.Rules(version)
	hash, escrow := db.GetCodeHash(f.Hub), db.GetCodeHash(f.Escrow)
	if err := db.Error(); err != nil {
		return err
	}
	if escrow != rules.DepositEscrowCodeHash {
		return errors.New("unapproved deposit escrow runtime")
	}
	if hash != rules.HubCodeHash {
		return errors.New("unapproved Hub runtime")
	}
	return nil
}

const (
	hubQueueCapacity    = 128
	escrowDepositSlot   = 0
	escrowLiabilitySlot = 2
)

const (
	DepositMissing uint8 = iota
	DepositPending
	DepositAccepted
	DepositRefundable
	DepositRefunded
	DepositMemberPending
)

type DepositRecord struct {
	Payer, Refund common.Address
	AmountGwei    uint64
	Status        uint8
}

func mappingSlot(index uint64, slot byte) common.Hash {
	var key [64]byte
	binary.BigEndian.PutUint64(key[24:32], index)
	key[63] = slot
	return crypto.Keccak256Hash(key[:])
}

// HubIdentitySlots initializes the two packed Hub mappings at Genesis.
func HubIdentitySlots(u native.IdentityUpdate) map[common.Hash]common.Hash {
	slots := make(map[common.Hash]common.Hash, 2)
	if u.Owner != (common.Address{}) {
		info := common.BytesToHash(u.Owner[:])
		if u.Exiting {
			info[11] = 1
		}
		slots[mappingSlot(u.Index, HubSequencerSlot)] = info
	}
	if u.Nominee != (common.Address{}) {
		nomination := common.BytesToHash(u.Nominee[:])
		binary.BigEndian.PutUint64(nomination[4:12], u.Nomination)
		slots[mappingSlot(u.Index, HubNominationSlot)] = nomination
	}
	return slots
}

func ReadHubIdentity(db *state.StateDB, hub common.Address, index uint64) (native.IdentityUpdate, uint64, error) {
	info := db.GetState(hub, mappingSlot(index, HubSequencerSlot))
	pending := db.GetState(hub, mappingSlot(index, HubNominationSlot))
	u := native.IdentityUpdate{
		Index: index, Owner: common.BytesToAddress(info[12:]), Exiting: info[11] == 1,
		Nominee: common.BytesToAddress(pending[12:]), Nomination: binary.BigEndian.Uint64(pending[4:12]),
	}
	if info[11] > 1 || (u.Nominee == (common.Address{})) != (u.Nomination == 0) || u.Exiting && u.Nomination != 0 ||
		u.Owner == (common.Address{}) && (info != (common.Hash{}) || pending != (common.Hash{})) {
		return u, 0, errors.New("inconsistent Hub identity")
	}
	return u, binary.BigEndian.Uint64(info[3:11]), db.Error()
}

func ReadHubCursors(db *state.StateDB, hub common.Address) (exported, allocated uint64, err error) {
	word := db.GetState(hub, common.Hash{31: HubCursorSlot})
	exported, allocated = binary.BigEndian.Uint64(word[24:]), binary.BigEndian.Uint64(word[16:24])
	if exported > allocated || allocated-exported > hubQueueCapacity {
		return 0, 0, errors.New("inconsistent Hub queue cursors")
	}
	return exported, allocated, db.Error()
}

// ReadQueuedRequest opens queue[sequence] at a pinned execution root.
// Each Solidity long bytes entry holds one fixed-size request.
func ReadQueuedRequest(db *state.StateDB, hub common.Address, sequence uint64, schedule protocol.Schedule) (protocol.HubRequest, error) {
	key := mappingSlot(sequence, HubQueueSlot)
	length := db.GetState(hub, key)
	if err := db.Error(); err != nil {
		return protocol.HubRequest{}, err
	}
	if length != uint256.NewInt(2*protocol.HubItemBytes+1).Bytes32() {
		return protocol.HubRequest{}, errors.New("missing or malformed Hub queue entry")
	}
	slot := new(uint256.Int).SetBytes(crypto.Keccak256(key[:]))
	var data [protocol.HubItemBytes]byte
	for i := 0; i < len(data); i += common.HashLength {
		word := db.GetState(hub, slot.Bytes32())
		copy(data[i:], word[:])
		slot.AddUint64(slot, 1)
	}
	if err := db.Error(); err != nil {
		return protocol.HubRequest{}, err
	}
	r, err := schedule.DecodeHubItem(data[:])
	if err == nil && r.Sequence != sequence {
		return protocol.HubRequest{}, errors.New("inconsistent Hub queue sequence")
	}
	return r, err
}

func ReadDeposit(db *state.StateDB, escrow common.Address, sequence uint64) (DepositRecord, error) {
	key := mappingSlot(sequence, escrowDepositSlot)
	payer := db.GetState(escrow, key)
	slot := new(uint256.Int).SetBytes(key[:])
	packed := db.GetState(escrow, slot.AddUint64(slot, 1).Bytes32())
	return DepositRecord{Payer: common.BytesToAddress(payer[12:]), Refund: common.BytesToAddress(packed[12:]),
		AmountGwei: binary.BigEndian.Uint64(packed[4:12]), Status: packed[3]}, db.Error()
}

func ReadEscrowLiability(db *state.StateDB, escrow common.Address) (*uint256.Int, error) {
	word := db.GetState(escrow, common.Hash{31: escrowLiabilitySlot})
	return new(uint256.Int).SetBytes(word[:]), db.Error()
}
