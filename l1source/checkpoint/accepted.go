package checkpoint

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"

	"github.com/metisl2/metis/protocol"
)

// AcceptedRoute pins the approved proxy, implementation and compiler storage layout.
type AcceptedRoute struct {
	OutboxDomain                                                                common.Hash
	Address, Implementation                                                     common.Address
	ProxyCodeHash, ImplementationCodeHash, Network, Instance, SettlementProfile common.Hash
}
type AccountOpening struct {
	AccountProof []hexutil.Bytes
	StorageProof []struct {
		Key   common.Hash
		Proof []hexutil.Bytes
	}
}

// ImplementationSlot is the EIP-1967 proxy implementation storage key.
var ImplementationSlot = common.HexToHash("0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc")

type AcceptedEvidence struct {
	History               Opening
	Proxy, Implementation AccountOpening
	Height                uint64
}

func trieValue(root common.Hash, key []byte, nodes []hexutil.Bytes) ([]byte, error) {
	var p trienode.ProofList
	for _, n := range nodes {
		p = append(p, rlp.RawValue(n))
	}
	return trie.VerifyProof(root, crypto.Keccak256(key), p.Set())
}

func verifyAccount(root common.Hash, address common.Address, codeHash common.Hash, p AccountOpening) (common.Hash, error) {
	account, err := p.account(root, address)
	if err != nil {
		return common.Hash{}, err
	}
	if account == nil || !bytes.Equal(account.CodeHash, codeHash[:]) {
		return common.Hash{}, errors.New("historical account code mismatch")
	}
	return account.Root, nil
}

func (p AccountOpening) account(root common.Hash, address common.Address) (*types.StateAccount, error) {
	value, err := trieValue(root, address[:], p.AccountProof)
	if err != nil || value == nil {
		return nil, err
	}
	var account types.StateAccount
	if err = rlp.DecodeBytes(value, &account); err != nil {
		return nil, err
	}
	return &account, nil
}

// Open verifies the account and requested storage words. An authenticated
// non-membership proof returns nil, including before a contract's deployment.
func (p AccountOpening) Open(root common.Hash, address common.Address) (*OpenedAccount, error) {
	account, err := p.account(root, address)
	if err != nil || account == nil {
		return nil, err
	}
	words, err := p.verifyStorage(account.Root)
	if err != nil {
		return nil, err
	}
	return &OpenedAccount{common.BytesToHash(account.CodeHash), account.Balance.ToBig().String(), account.Nonce, words}, nil
}

// OpenAccounts verifies the historical account and storage nodes against the selected execution root.
func OpenAccounts(root common.Hash, openings map[common.Address]AccountOpening) (map[common.Address]OpenedAccount, error) {
	out := make(map[common.Address]OpenedAccount, len(openings))
	for addr, proof := range openings {
		account, err := proof.Open(root, addr)
		if err != nil {
			return nil, fmt.Errorf("account %s: %w", addr, err)
		}
		if account == nil {
			return nil, fmt.Errorf("account %s absent", addr)
		}
		out[addr] = *account
	}
	return out, nil
}

type OpenedAccount struct {
	CodeHash   common.Hash
	BalanceWei string
	Nonce      uint64
	Words      map[common.Hash]common.Hash
}

func word(n uint64) (w common.Hash) { binary.BigEndian.PutUint64(w[24:], n); return w }

type VerifiedAccepted struct {
	protocol.Head
	BatchID common.Hash
	Outbox  protocol.OutboxCheckpoint
}

func (a Anchor) VerifyAccepted(route AcceptedRoute, id common.Hash, p AcceptedEvidence) (VerifiedAccepted, error) {
	var result VerifiedAccepted
	header, err := a.Verify(p.History)
	if err != nil {
		return result, err
	}
	result, got, err := VerifyAcceptedAt(header.Root, route, p.Height, p.Proxy, p.Implementation)
	if err == nil && got != id {
		err = errors.New("accepted identity mismatch")
	}
	return result, err
}

var latestAcceptedSlot = word(4)

func AcceptedProofSlots(height uint64) []common.Hash {
	slots := []common.Hash{ImplementationSlot, word(5), word(6), word(7)}
	if height == 0 {
		return append(slots, latestAcceptedSlot)
	}
	endpoint, table := word(height), word(12)
	base := crypto.Keccak256Hash(endpoint[:], table[:]).Big()
	for i := range 12 {
		slots = append(slots, common.BigToHash(new(big.Int).Add(base, big.NewInt(int64(i)))))
	}
	return slots
}

func openSettlement(root common.Hash, route AcceptedRoute, proxy, implementation AccountOpening) (map[common.Hash]common.Hash, error) {
	storage, err := verifyAccount(root, route.Address, route.ProxyCodeHash, proxy)
	if err != nil {
		return nil, err
	}
	if _, err = verifyAccount(root, route.Implementation, route.ImplementationCodeHash, implementation); err != nil {
		return nil, err
	}
	words, err := proxy.verifyStorage(storage)
	if err != nil {
		return nil, err
	}
	for slot, want := range map[common.Hash]common.Hash{ImplementationSlot: common.BytesToHash(route.Implementation[:]), word(5): route.Network, word(6): route.Instance, word(7): route.SettlementProfile} {
		if got, ok := words[slot]; !ok || got != want {
			return nil, fmt.Errorf("settlement storage mismatch at %s", slot)
		}
	}
	return words, nil
}

func VerifyLatestAcceptedAt(root common.Hash, route AcceptedRoute, proxy, implementation AccountOpening) (uint64, error) {
	words, err := openSettlement(root, route, proxy, implementation)
	if err != nil {
		return 0, err
	}
	value, ok := words[latestAcceptedSlot]
	if !ok || !value.Big().IsUint64() {
		return 0, errors.New("missing or invalid latest Accepted height")
	}
	return value.Big().Uint64(), nil
}

func VerifyAcceptedAt(root common.Hash, route AcceptedRoute, height uint64, proxy, implementation AccountOpening) (VerifiedAccepted, common.Hash, error) {
	var result VerifiedAccepted
	var id common.Hash
	if height == 0 {
		return result, id, errors.New("missing Accepted height")
	}
	words, err := openSettlement(root, route, proxy, implementation)
	if err != nil {
		return result, id, err
	}
	var record [12]common.Hash
	for i, slot := range AcceptedProofSlots(height)[4:] {
		v, ok := words[slot]
		if !ok {
			return result, id, fmt.Errorf("missing accepted storage word %d", i)
		}
		record[i] = v
	}
	id = acceptedRecordID(route, record)
	result, err = VerifyAcceptedRecord(route, height, id, record)
	return result, id, err
}

// VerifyAcceptedRecord checks the common ABI word layout used by the state
// opening and by readAcceptedRecord at an already authenticated execution view.
func VerifyAcceptedRecord(route AcceptedRoute, h uint64, id common.Hash, record [12]common.Hash) (VerifiedAccepted, error) {
	var result VerifiedAccepted
	if h == 0 || record[0] == (common.Hash{}) || record[2] != word(h) || record[1] != route.SettlementProfile || !record[5].Big().IsUint64() {
		return result, errors.New("invalid accepted record")
	}
	e := record[5].Big().Uint64()
	outbox, err := acceptedOutbox(route.OutboxDomain, record)
	if err != nil {
		return result, err
	}
	result.Outbox = outbox
	if acceptedRecordID(route, record) != id {
		return result, errors.New("accepted identity mismatch")
	}
	result.BatchID = record[0]
	result.Head = protocol.Head{H: h, E: e, BlockID: record[3], ConsensusRoot: record[4], ExecutionHash: record[6], ExecutionRoot: record[7]}
	return result, nil
}

// RecordABI returns the canonical AcceptedRecord tuple (without its ID).
func (v VerifiedAccepted) RecordABI(profile common.Hash) []byte {
	words := v.recordWords(profile)
	raw := make([]byte, 0, len(words)*common.HashLength)
	for _, w := range words {
		raw = append(raw, w[:]...)
	}
	return raw
}

func (v VerifiedAccepted) recordWords(profile common.Hash) [12]common.Hash {
	words := [12]common.Hash{v.BatchID, profile, word(v.H), v.BlockID, v.ConsensusRoot,
		word(v.E), v.ExecutionHash, v.ExecutionRoot, {}, v.Outbox.Identity, v.Outbox.Root, word(v.Outbox.Count)}
	if v.Outbox.Present {
		words[8] = word(1)
	}
	return words
}

// CheckID authenticates the ABI event's decoded record against its AcceptedID.
func (v VerifiedAccepted) CheckID(route AcceptedRoute, id common.Hash) error {
	_, err := VerifyAcceptedRecord(route, v.H, id, v.recordWords(route.SettlementProfile))
	return err
}

func acceptedRecordID(route AcceptedRoute, record [12]common.Hash) common.Hash {
	transcript := [][]byte{crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), route.Network[:], route.Instance[:]}
	for i := range record {
		transcript = append(transcript, record[i][:])
	}
	return crypto.Keccak256Hash(transcript...)
}

func (p AccountOpening) verifyStorage(storage common.Hash) (map[common.Hash]common.Hash, error) {
	words := make(map[common.Hash]common.Hash, len(p.StorageProof))
	for _, s := range p.StorageProof {
		if storage == types.EmptyRootHash {
			if len(s.Proof) != 0 {
				return nil, errors.New("unexpected nodes for empty storage trie")
			}
			words[s.Key] = common.Hash{}
			continue
		}
		raw, e := trieValue(storage, s.Key[:], s.Proof)
		if e != nil {
			return nil, e
		}
		var b []byte
		if len(raw) > 0 {
			if err := rlp.DecodeBytes(raw, &b); err != nil {
				return nil, err
			}
		}
		if len(b) > 32 {
			return nil, errors.New("invalid storage integer")
		}
		words[s.Key] = common.BytesToHash(b)
	}
	return words, nil
}

func acceptedOutbox(domain common.Hash, record [12]common.Hash) (protocol.OutboxCheckpoint, error) {
	var result protocol.OutboxCheckpoint
	switch record[8] {
	case word(0):
		if record[9] != (common.Hash{}) || record[10] != (common.Hash{}) || record[11] != (common.Hash{}) {
			return result, errors.New("noncanonical absent Outbox")
		}
	case word(1):
		if domain == (common.Hash{}) || record[9] != domain || !record[11].Big().IsUint64() {
			return result, errors.New("unexpected Outbox checkpoint")
		}
		result = protocol.OutboxCheckpoint{Present: true, Identity: record[9], Root: record[10], Count: record[11].Big().Uint64()}
	default:
		return result, errors.New("invalid Outbox presence")
	}
	return result, nil
}
