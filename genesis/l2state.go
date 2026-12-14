package genesis

import (
	"errors"
	"fmt"
	"io"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/statefile"
)

type trieSink struct {
	node    func(common.Hash, []byte, common.Hash, []byte)
	account func(common.Address, common.Hash, []byte)
	slot    func(common.Address, common.Hash, common.Hash, []byte)
	code    func(common.Hash, []byte)
}

func reconstructTrie(reader *statefile.Reader, expected common.Hash, sink trieSink) error {
	stack := func(owner common.Hash) *trie.StackTrie {
		return trie.NewStackTrie(func(path []byte, hash common.Hash, blob []byte) { sink.node(owner, path, hash, blob) })
	}
	accounts := stack(common.Hash{})
	var slots *trie.StackTrie
	var addr common.Address
	var owner common.Hash
	var account types.StateAccount
	for {
		rec, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		switch rec.Kind {
		case statefile.AccountStart:
			a := rec.Account
			addr = a.Address
			owner = crypto.Keccak256Hash(addr[:])
			slots = stack(owner)
			account = types.StateAccount{Nonce: a.Nonce, Balance: uint256.MustFromBig(a.Balance), CodeHash: a.CodeHash[:]}
		case statefile.StorageEntry:
			key := common.Hash(rec.Storage.Key)
			value := migrationStorageRLP(rec.Storage.Value)
			err = slots.Update(key[:], value)
			sink.slot(addr, owner, key, value)
		case statefile.AccountEnd:
			err = sink.finishAccount(accounts, addr, owner, account, slots.Hash(), rec.StorageRoot)
		case statefile.CodeEntry:
			sink.code(rec.CodeHash, rec.Code)
		}
		if err != nil {
			return err
		}
	}
	summary, err := reader.Result()
	if err != nil {
		return err
	}
	root := accounts.Hash()
	if root != summary.FinalStateRoot || root != expected {
		return fmt.Errorf("reconstructed state root %s differs from expected root", root)
	}
	return nil
}

func (sink trieSink) finishAccount(accounts *trie.StackTrie, addr common.Address, owner common.Hash, account types.StateAccount, root, expected common.Hash) error {
	account.Root = root
	if account.Root != expected {
		return errors.New("reconstructed storage root differs")
	}
	value, err := rlp.EncodeToBytes(&account)
	if err != nil {
		return err
	}
	if err = accounts.Update(owner[:], value); err != nil {
		return err
	}
	sink.account(addr, owner, types.SlimAccountRLP(account))
	return nil
}
