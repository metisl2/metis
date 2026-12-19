package statefile

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/statefile/internal/storageword"
)

// validator rebuilds roots from records in order. The open account's scalars
// are held by value, and one storage trie is reset for every account that has
// storage, so an account without storage allocates nothing here.
type validator struct {
	accounts *trie.StackTrie
	storage  *trie.StackTrie
	// The address is hashed from, and into, memory the validator owns. Handing
	// a slice of the caller's record to the hasher would force every record
	// passed to Writer onto the heap.
	keccak                              crypto.KeccakState
	address                             common.Address
	hashed                              common.Hash
	open                                bool
	nonce                               uint64
	balance                             uint256.Int
	codeHash                            common.Hash
	lastAccount, lastSlot               common.Hash
	haveAccount, haveSlot, codesStarted bool
	slots                               uint64
	counts                              Counts
	refs                                map[common.Hash]bool
}

func newValidator() *validator {
	return &validator{accounts: trie.NewStackTrie(nil), keccak: crypto.NewKeccakState(), refs: make(map[common.Hash]bool)}
}

// accept checks stream semantics after the reader or writer has validated
// the record's field widths, signs and lengths.
func (v *validator) accept(r *Record) error {
	switch r.Kind {
	case AccountStart:
		return v.start(&r.Account)
	case StorageEntry:
		return v.slot(&r.Storage)
	case AccountEnd:
		return v.end(r)
	case CodeEntry:
		return v.code(r)
	default:
		return errors.New("invalid state record")
	}
}
func (v *validator) start(a *Account) error {
	if v.open || v.codesStarted {
		return errors.New("account out of sequence")
	}
	v.address = a.Address
	v.keccak.Reset()
	_, _ = v.keccak.Write(v.address[:])
	_, _ = v.keccak.Read(v.hashed[:])
	h := v.hashed
	if v.haveAccount && bytes.Compare(h[:], v.lastAccount[:]) <= 0 {
		return errors.New("duplicate or unordered account")
	}
	v.balance.SetFromBig(a.Balance) // Both codecs enforce a nonnegative uint256.
	v.lastAccount, v.haveAccount = h, true
	v.open, v.nonce, v.codeHash, v.haveSlot, v.slots = true, a.Nonce, a.CodeHash, false, 0
	if a.CodeHash != types.EmptyCodeHash {
		v.refs[a.CodeHash] = false
	}
	v.counts.Accounts++
	return nil
}

func (v *validator) slot(s *Storage) error {
	if !v.open {
		return errors.New("storage outside account")
	}
	h := common.Hash(s.Key)
	if s.Value == (common.Hash{}) || (v.haveSlot && bytes.Compare(h[:], v.lastSlot[:]) <= 0) {
		return errors.New("zero, duplicate or unordered storage")
	}
	v.lastSlot, v.haveSlot = h, true
	if v.slots == 0 {
		if v.storage == nil {
			v.storage = trie.NewStackTrie(nil)
		} else {
			v.storage.Reset()
		}
	}
	if err := storageword.Update(v.storage, h, s.Value); err != nil {
		return err
	}
	v.slots++
	v.counts.StorageSlots++
	return nil
}

func (v *validator) end(r *Record) error {
	if !v.open {
		return errors.New("account end without start")
	}
	root := types.EmptyRootHash
	if v.slots != 0 {
		root = v.storage.Hash()
	}
	if root != r.StorageRoot || v.slots != r.StorageCount {
		return errors.New("storage root or count mismatch")
	}
	blob, err := rlp.EncodeToBytes(&types.StateAccount{Nonce: v.nonce, Balance: &v.balance, Root: root, CodeHash: v.codeHash[:]})
	if err != nil {
		return err
	}
	if err := v.accounts.Update(v.lastAccount[:], blob); err != nil {
		return err
	}
	v.open = false
	return nil
}

func (v *validator) code(r *Record) error {
	if v.open {
		return errors.New("code inside account")
	}
	v.codesStarted = true
	if crypto.Keccak256Hash(r.Code) != r.CodeHash {
		return errors.New("invalid code hash or length")
	}
	present, referenced := v.refs[r.CodeHash]
	if !referenced {
		return errors.New("unreferenced code")
	}
	if present {
		return errors.New("duplicate code")
	}
	v.refs[r.CodeHash] = true
	v.counts.Codes++
	v.counts.CodeBytes += uint64(len(r.Code))
	return nil
}

func (v *validator) finish(s Summary, source common.Hash) error {
	if v.open {
		return errors.New("unfinished account")
	}
	for h, present := range v.refs {
		if !present {
			return fmt.Errorf("missing code %s", h)
		}
	}
	if s.SourceRoot != source || s.FinalStateRoot != v.accounts.Hash() || s.Counts != v.counts || s.ConvertedStateRoot == (common.Hash{}) {
		return errors.New("summary root or inventory mismatch")
	}
	return validateConversion(s.Conversion)
}

func validateConversion(c Conversion) error {
	values := []string{c.OriginalSupply, c.BalanceSum, c.MigratedNative, c.RemainingSupply, c.SelfBalance}
	n := make([]*big.Int, len(values))
	for i, s := range values {
		// A uint256 decimal has at most 78 digits. Bound work before parsing
		// untrusted footer strings, not after allocating a huge big.Int.
		if len(s) == 0 || len(s) > 78 {
			return errors.New("invalid conversion amount")
		}
		v, ok := new(big.Int).SetString(s, 10)
		if !ok || v.Sign() < 0 || v.BitLen() > 256 || v.String() != s {
			return errors.New("invalid conversion amount")
		}
		n[i] = v
	}
	if new(big.Int).Add(n[2], n[3]).Cmp(n[1]) != 0 || n[4].Cmp(n[3]) > 0 {
		return errors.New("conversion conservation mismatch")
	}
	if c.AuditHash == (common.Hash{}) {
		if c.AuditHeight != 0 || n[0].Cmp(n[1]) != 0 {
			return errors.New("unaudited supply mismatch")
		}
	}
	return nil
}

// IndexVersion zero is an unmodified dump, not conversion provenance.
func validateDumpSummary(s Summary) error {
	zero := Conversion{OriginalSupply: "0", BalanceSum: "0", MigratedNative: "0", RemainingSupply: "0", SelfBalance: "0"}
	if s.ConvertedStateRoot != s.SourceRoot || s.FinalStateRoot != s.SourceRoot || s.ConvertedCounts != s.Counts || s.Conversion != zero {
		return errors.New("invalid dump summary")
	}
	return nil
}
