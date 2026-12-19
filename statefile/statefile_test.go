package statefile

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

func sampleHeader(t testing.TB) FileHeader {
	t.Helper()
	header := &types.Header{Number: big.NewInt(7), Difficulty: new(big.Int), Root: types.EmptyRootHash, GasLimit: 8000000}
	raw, err := rlp.EncodeToBytes(header)
	if err != nil {
		t.Fatal(err)
	}
	m := Metadata{ToolVersion: "test", IndexVersion: 1, Genesis: common.HexToHash("0x01"), IndexHeadNumber: 7, IndexHeadHash: crypto.Keccak256Hash(raw), IndexDigest: common.HexToHash("0x02")}
	return FileHeader{HeaderRLP: raw, Header: header, Metadata: m}
}

func sample(t testing.TB, compression string) []byte {
	t.Helper()
	h := sampleHeader(t)
	var out bytes.Buffer
	w, err := NewWriter(context.Background(), &out, h.HeaderRLP, h.Metadata, compression)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Abort()
	a := Account{Address: common.HexToAddress("0x01"), CodeHash: crypto.Keccak256Hash([]byte{0}), Balance: big.NewInt(9), Nonce: 3}
	slot := Storage{Key: StorageKeyHash(common.HexToHash("0x23")), Value: common.HexToHash("0x17")}
	storage := trie.NewStackTrie(nil)
	blob, _ := rlp.EncodeToBytes([]byte{0x17})
	if err := storage.Update(slot.Key[:], blob); err != nil {
		t.Fatal(err)
	}
	root := storage.Hash()
	records := []Record{{Kind: AccountStart, Account: a}, {Kind: StorageEntry, Storage: slot}, {Kind: AccountEnd, StorageRoot: root, StorageCount: 1}, {Kind: CodeEntry, CodeHash: a.CodeHash, Code: []byte{0}}}
	for _, r := range records {
		if err := w.WriteRecord(r); err != nil {
			t.Fatal(err)
		}
	}
	accounts := trie.NewStackTrie(nil)
	accountRLP, _ := rlp.EncodeToBytes(&types.StateAccount{Nonce: 3, Balance: uint256.NewInt(9), Root: root, CodeHash: a.CodeHash[:]})
	hash := crypto.Keccak256Hash(a.Address[:])
	if err := accounts.Update(hash[:], accountRLP); err != nil {
		t.Fatal(err)
	}
	final := accounts.Hash()
	counts := Counts{1, 1, 1, 1}
	summary := Summary{SourceRoot: h.Header.Root, ConvertedStateRoot: final, FinalStateRoot: final, Counts: counts, ConvertedCounts: counts, Conversion: Conversion{OriginalSupply: "9", BalanceSum: "9", MigratedNative: "9", RemainingSupply: "0", SelfBalance: "0"}}
	if err := w.Close(summary); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
func TestRoundTrip(t *testing.T) {
	for _, compression := range []string{CompressionNone, CompressionZstd} {
		t.Run(compression, func(t *testing.T) {
			data := sample(t, compression)
			for range 2 {
				r, err := NewReader(t.Context(), bytes.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Result(); err == nil {
					t.Fatal("accepted unread file")
				}
				var kinds []Kind
				for {
					record, err := r.Next()
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					kinds = append(kinds, record.Kind)
				}
				s, err := r.Result()
				if err != nil {
					t.Fatal(err)
				}
				if s.FinalStateRoot == r.Header().Header.Root || len(kinds) != 5 {
					t.Fatal("source/final roots or records")
				}
				r.Close()
			}
			if !bytes.Equal(data, sample(t, compression)) {
				t.Fatal("nondeterministic bytes")
			}
		})
	}
}
func TestCorruption(t *testing.T) {
	for _, compression := range []string{CompressionNone, CompressionZstd} {
		data := sample(t, compression)
		for _, n := range []int{0, 8, 13, len(data) / 2, len(data) - 1, len(data) - 8} {
			if _, err := Verify(t.Context(), bytes.NewReader(data[:n])); err == nil {
				t.Fatalf("accepted truncation %s %d", compression, n)
			}
		}
		for _, tail := range [][]byte{{0}, {1, 2, 3}, data} {
			bad := append(bytes.Clone(data), tail...)
			if _, err := Verify(t.Context(), bytes.NewReader(bad)); err == nil {
				t.Fatal("accepted trailing data")
			}
		}
		bad := bytes.Clone(data)
		bad[len(bad)/2] ^= 1
		if _, err := Verify(t.Context(), bytes.NewReader(bad)); err == nil {
			t.Fatal("accepted corruption")
		}
	}
}
func TestSemanticRejection(t *testing.T) {
	a := Account{Address: common.HexToAddress("0x01"), CodeHash: types.EmptyCodeHash, Balance: new(big.Int)}
	tests := [][]Record{
		{{Kind: StorageEntry}}, {{Kind: AccountEnd}}, {{Kind: CodeEntry, Code: []byte{1}, CodeHash: crypto.Keccak256Hash([]byte{1})}},
		{{Kind: AccountStart, Account: a}, {Kind: AccountStart, Account: a}},
		{{Kind: AccountStart, Account: a}, {Kind: AccountEnd, StorageRoot: common.Hash{}}},
		{{Kind: AccountStart, Account: a}, {Kind: StorageEntry, Storage: Storage{}}},
		{{Kind: AccountStart, Account: a}, {Kind: AccountEnd, StorageRoot: types.EmptyRootHash}, {Kind: AccountStart, Account: a}},
	}
	for i, records := range tests {
		v := newValidator()
		var err error
		for _, r := range records {
			err = v.accept(&r)
			if err != nil {
				break
			}
		}
		if err == nil {
			t.Fatalf("accepted invalid sequence %d", i)
		}
	}
}
func TestMissingCode(t *testing.T) {
	v := newValidator()
	if err := v.accept(&Record{Kind: AccountStart, Account: Account{CodeHash: crypto.Keccak256Hash([]byte{1}), Balance: new(big.Int)}}); err != nil {
		t.Fatal(err)
	}
	if err := v.accept(&Record{Kind: AccountEnd, StorageRoot: types.EmptyRootHash}); err != nil {
		t.Fatal(err)
	}
	if err := v.finish(Summary{}, common.Hash{}); err == nil {
		t.Fatal("accepted missing code")
	}
}
func FuzzFile(f *testing.F) {
	f.Add(sample(f, CompressionNone))
	f.Add(sample(f, CompressionZstd))
	f.Add([]byte("bad"))
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 2<<20 {
			t.Skip()
		}
		_, _ = Verify(t.Context(), bytes.NewReader(b))
	})
}
func FuzzRecord(f *testing.F) {
	f.Add(byte(AccountStart), make([]byte, 23))
	f.Add(byte(StorageEntry), append(make([]byte, 32), 1, 1))
	f.Add(byte(AccountEnd), []byte{0})
	f.Add(byte(AccountEnd), append([]byte{1, 1}, types.EmptyRootHash[:]...))
	f.Fuzz(func(t *testing.T, k byte, b []byte) {
		if len(b) > 1<<20 {
			t.Skip()
		}
		_, _ = decodeRecord(Kind(k), b)
	})
}

// The validator keeps one storage trie for the whole stream. Accounts with
// large, small and no storage, in any sequence, must each get the root of a
// trie built for that account alone.
func TestStorageRootsAcrossAccounts(t *testing.T) {
	h := sampleHeader(t)
	type account struct {
		hash    common.Hash
		address common.Address
		slots   int
	}
	var list []account
	for n, slots := range []int{300, 0, 1, 0, 0, 2000, 3, 0, 129} {
		address := common.BigToAddress(big.NewInt(int64(n + 1)))
		list = append(list, account{crypto.Keccak256Hash(address[:]), address, slots})
	}
	slices.SortFunc(list, func(a, b account) int { return bytes.Compare(a.hash[:], b.hash[:]) })
	for _, compression := range []string{CompressionNone, CompressionZstd} {
		var out bytes.Buffer
		w, err := NewWriter(t.Context(), &out, h.HeaderRLP, h.Metadata, compression)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Abort()
		accounts := trie.NewStackTrie(nil)
		var total uint64
		for _, a := range list {
			if err := w.WriteRecord(Record{Kind: AccountStart, Account: Account{Address: a.address, CodeHash: types.EmptyCodeHash, Balance: new(big.Int)}}); err != nil {
				t.Fatal(err)
			}
			keys := make([]common.Hash, a.slots)
			for i := range keys {
				keys[i] = crypto.Keccak256Hash(a.address[:], big.NewInt(int64(i)).Bytes())
			}
			slices.SortFunc(keys, func(x, y common.Hash) int { return bytes.Compare(x[:], y[:]) })
			storage := trie.NewStackTrie(nil) // the independent oracle: one trie per account
			value := common.BigToHash(big.NewInt(int64(a.slots)))
			blob, _ := rlp.EncodeToBytes(bytes.TrimLeft(value[:], "\x00"))
			for _, key := range keys {
				if err := storage.Update(key[:], blob); err != nil {
					t.Fatal(err)
				}
				if err := w.WriteRecord(Record{Kind: StorageEntry, Storage: Storage{Key: StorageKeyHash(key), Value: value}}); err != nil {
					t.Fatal(err)
				}
			}
			root := storage.Hash()
			if err := w.WriteRecord(Record{Kind: AccountEnd, StorageRoot: root, StorageCount: uint64(a.slots)}); err != nil {
				t.Fatalf("account with %d slots: %v", a.slots, err)
			}
			encoded, _ := rlp.EncodeToBytes(&types.StateAccount{Balance: new(uint256.Int), Root: root, CodeHash: types.EmptyCodeHash[:]})
			if err := accounts.Update(a.hash[:], encoded); err != nil {
				t.Fatal(err)
			}
			total += uint64(a.slots)
		}
		final := accounts.Hash()
		counts := Counts{Accounts: uint64(len(list)), StorageSlots: total}
		summary := Summary{SourceRoot: h.Header.Root, ConvertedStateRoot: final, FinalStateRoot: final, Counts: counts, ConvertedCounts: counts,
			Conversion: Conversion{OriginalSupply: "0", BalanceSum: "0", MigratedNative: "0", RemainingSupply: "0", SelfBalance: "0"}}
		if err := w.Close(summary); err != nil {
			t.Fatal(err)
		}
		if got, err := Verify(t.Context(), bytes.NewReader(out.Bytes())); err != nil || got != summary {
			t.Fatalf("%s: %v", compression, err)
		}
	}
}

// A record handed to WriteRecord must stay on the caller's stack: one heap
// copy of the 544-byte record per storage word would be the largest
// allocation of an export. Whatever the storage trie itself allocates per
// update is the reference; the Writer may not add an allocation per record.
func TestWriteRecordKeepsRecordsOffTheHeap(t *testing.T) {
	h := sampleHeader(t)
	const slots, batch = 4096, 64
	keys := make([]common.Hash, slots)
	for i := range keys {
		binary.BigEndian.PutUint64(keys[i][:8], uint64(i+1)<<32)
	}
	value := common.HexToHash("0x17")
	perRecord := func(write func(common.Hash) error) float64 {
		next := 0
		return testing.AllocsPerRun(slots/batch-1, func() {
			for range batch {
				if err := write(keys[next]); err != nil {
					t.Fatal(err)
				}
				next++
			}
		}) / batch
	}
	reference := trie.NewStackTrie(nil)
	blob, _ := rlp.EncodeToBytes(bytes.TrimLeft(value[:], "\x00"))
	trieOnly := perRecord(func(key common.Hash) error { return reference.Update(key[:], blob) })
	for _, compression := range []string{CompressionNone, CompressionZstd} {
		w, err := NewWriter(t.Context(), io.Discard, h.HeaderRLP, h.Metadata, compression)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Abort()
		if err := w.WriteRecord(Record{Kind: AccountStart, Account: Account{Address: common.HexToAddress("0x01"), CodeHash: types.EmptyCodeHash, Balance: new(big.Int)}}); err != nil {
			t.Fatal(err)
		}
		got := perRecord(func(key common.Hash) error {
			return w.WriteRecord(Record{Kind: StorageEntry, Storage: Storage{Key: StorageKeyHash(key), Value: value}})
		})
		if got > trieOnly+0.5 {
			t.Fatalf("%s: %.2f allocations per storage record, %.2f of them in the trie", compression, got, trieOnly)
		}
	}
}
