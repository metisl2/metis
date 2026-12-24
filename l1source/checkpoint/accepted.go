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

// AcceptedRoute fixes the governed proxy and business identities. Its upgrade
// authority preserves the Accepted storage layout and meaning across upgrades.
type AcceptedRoute struct {
	OutboxDomain                     common.Hash
	Address                          common.Address
	ProxyCodeHash, Network, Instance common.Hash
}
type AccountOpening struct {
	AccountProof []hexutil.Bytes
	StorageProof []struct {
		Key   common.Hash
		Proof []hexutil.Bytes
	}
}

type AcceptedEvidence struct {
	History Opening
	Proxy   AccountOpening
	Height  uint64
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
	protocol.StateAnchor
	BatchCommitment, ProofConfigHash common.Hash
}

func (a Anchor) VerifyAccepted(route AcceptedRoute, id common.Hash, p AcceptedEvidence) (VerifiedAccepted, error) {
	var result VerifiedAccepted
	header, err := a.Verify(p.History)
	if err != nil {
		return result, err
	}
	result, got, err := VerifyAcceptedAt(header.Root, route, p.Height, p.Proxy)
	if err == nil && got != id {
		err = errors.New("accepted identity mismatch")
	}
	return result, err
}

var (
	latestAcceptedSlot = word(4)
	networkSlot        = word(5)
	instanceSlot       = word(6)
	publicationSlot    = word(10)
)

// AcceptedProofSlots opens the network and instance, then the latest height
// or all twelve words of accepted[height]. Each record carries its own proof
// configuration in word 1, independent of the current proofConfigs mapping.
func AcceptedProofSlots(height uint64) []common.Hash {
	slots := []common.Hash{networkSlot, instanceSlot}
	if height == 0 {
		return append(slots, latestAcceptedSlot)
	}
	record := acceptedRecordSlots(height)
	return append(slots, record[:]...)
}

func acceptedRecordSlots(height uint64) (slots [12]common.Hash) {
	endpoint, table := word(height), word(12)
	base := crypto.Keccak256Hash(endpoint[:], table[:]).Big()
	for i := range slots {
		slots[i] = common.BigToHash(new(big.Int).Add(base, big.NewInt(int64(i))))
	}
	return slots
}

// AcceptedHeightSlot identifies the first PostAnchor word, zero for an empty entry.
func AcceptedHeightSlot(height uint64) common.Hash {
	return acceptedRecordSlots(height)[2]
}

func openSettlement(root common.Hash, route AcceptedRoute, proxy AccountOpening) (map[common.Hash]common.Hash, error) {
	storage, err := verifyAccount(root, route.Address, route.ProxyCodeHash, proxy)
	if err != nil {
		return nil, err
	}
	words, err := proxy.verifyStorage(storage)
	if err != nil {
		return nil, err
	}
	for slot, want := range map[common.Hash]common.Hash{networkSlot: route.Network, instanceSlot: route.Instance} {
		if got, ok := words[slot]; !ok || got != want {
			return nil, fmt.Errorf("settlement storage mismatch at %s", slot)
		}
	}
	return words, nil
}

func VerifyLatestAcceptedAt(root common.Hash, route AcceptedRoute, proxy AccountOpening) (uint64, error) {
	words, err := openSettlement(root, route, proxy)
	if err != nil {
		return 0, err
	}
	value, ok := words[latestAcceptedSlot]
	if !ok || !value.Big().IsUint64() {
		return 0, errors.New("missing or invalid latest Accepted height")
	}
	return value.Big().Uint64(), nil
}

func VerifyAcceptedAt(root common.Hash, route AcceptedRoute, height uint64, proxy AccountOpening) (VerifiedAccepted, common.Hash, error) {
	var result VerifiedAccepted
	var id common.Hash
	if height == 0 {
		return result, id, errors.New("missing Accepted height")
	}
	words, err := openSettlement(root, route, proxy)
	if err != nil {
		return result, id, err
	}
	var record [12]common.Hash
	for i, slot := range acceptedRecordSlots(height) {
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
	if h == 0 || record[0] == (common.Hash{}) || record[2] != word(h) || record[1] == (common.Hash{}) || !record[5].Big().IsUint64() {
		return result, errors.New("invalid accepted record")
	}
	e := record[5].Big().Uint64()
	outbox, err := acceptedOutbox(route.OutboxDomain, record)
	if err != nil {
		return result, err
	}
	if acceptedRecordID(route, record) != id {
		return result, errors.New("accepted identity mismatch")
	}
	result.BatchCommitment, result.ProofConfigHash = record[0], record[1]
	result.StateAnchor = protocol.StateAnchor{Outbox: outbox, H: h, E: e, BlockID: record[3], ConsensusRoot: record[4], ExecutionHash: record[6], ExecutionRoot: record[7]}
	return result, nil
}

// RecordABI returns the original 384-byte (BatchCommitment, ProofConfigHash, PostAnchor)
// tuple without its ID. The hash comes from this record, including on replay.
func (v VerifiedAccepted) RecordABI() []byte {
	words := v.recordWords()
	raw := make([]byte, 0, len(words)*common.HashLength)
	for _, w := range words {
		raw = append(raw, w[:]...)
	}
	return raw
}

func (v VerifiedAccepted) recordWords() [12]common.Hash {
	words := [12]common.Hash{v.BatchCommitment, v.ProofConfigHash, word(v.H), v.BlockID, v.ConsensusRoot,
		word(v.E), v.ExecutionHash, v.ExecutionRoot, {}, v.Outbox.Identity, v.Outbox.Root, word(v.Outbox.Count)}
	if v.Outbox.Present {
		words[8] = word(1)
	}
	return words
}

// CheckID authenticates the ABI event's decoded record against its AcceptedID.
func (v VerifiedAccepted) CheckID(route AcceptedRoute, id common.Hash) error {
	_, err := VerifyAcceptedRecord(route, v.H, id, v.recordWords())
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
		if domain == (common.Hash{}) || record[9] != domain || !record[11].Big().IsUint64() || (record[11] == (common.Hash{}) && record[10] != (common.Hash{})) {
			return result, errors.New("unexpected Outbox checkpoint")
		}
		result = protocol.OutboxCheckpoint{Present: true, Identity: record[9], Root: record[10], Count: record[11].Big().Uint64()}
	default:
		return result, errors.New("invalid Outbox presence")
	}
	return result, nil
}

func publicationKey(id common.Hash) common.Hash {
	return crypto.Keccak256Hash(id[:], publicationSlot[:])
}

// PublicationProofSlots selects only the proxy identities and publishedBitmap.
func PublicationProofSlots(ids []common.Hash) []common.Hash {
	slots := []common.Hash{networkSlot, instanceSlot}
	for _, id := range ids {
		slots = append(slots, publicationKey(id))
	}
	return slots
}

// VerifyPublicationsAt authenticates one group against a single finalized root.
// A proved absence is zero. An omitted opening invalidates the group.
func VerifyPublicationsAt(root common.Hash, route AcceptedRoute, ids []common.Hash, proxy AccountOpening) (map[common.Hash]common.Hash, error) {
	words, err := openSettlement(root, route, proxy)
	if err != nil {
		return nil, err
	}
	out := make(map[common.Hash]common.Hash, len(ids))
	for _, id := range ids {
		key := publicationKey(id)
		value, ok := words[key]
		if !ok {
			return nil, fmt.Errorf("missing publication proof for %s", id)
		}
		out[id] = value
	}
	return out, nil
}
