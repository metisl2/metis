package l1sync

import (
	"bytes"
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

func proxyOpening(t *testing.T, address common.Address, code common.Hash, words map[common.Hash]common.Hash, slots []common.Hash) (common.Hash, checkpoint.AccountOpening) {
	t.Helper()
	db := triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil)
	defer func() { _ = db.Close() }()
	storage := trie.NewEmpty(db)
	for key, value := range words {
		if value == (common.Hash{}) {
			continue
		}
		raw, err := rlp.EncodeToBytes(common.TrimLeftZeroes(value[:]))
		if err != nil {
			t.Fatal(err)
		}
		if err := storage.Update(crypto.Keccak256(key[:]), raw); err != nil {
			t.Fatal(err)
		}
	}
	state := trie.NewEmpty(db)
	account := types.StateAccount{Balance: new(uint256.Int), Root: storage.Hash(), CodeHash: code[:]}
	raw, err := rlp.EncodeToBytes(&account)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.Update(crypto.Keccak256(address[:]), raw); err != nil {
		t.Fatal(err)
	}
	open := func(tr *trie.Trie, key []byte) []hexutil.Bytes {
		var nodes trienode.ProofList
		if err := tr.Prove(crypto.Keccak256(key), &nodes); err != nil {
			t.Fatal(err)
		}
		proof := make([]hexutil.Bytes, len(nodes))
		for i, node := range nodes {
			proof[i] = hexutil.Bytes(node)
		}
		return proof
	}
	proof := checkpoint.AccountOpening{AccountProof: open(state, address[:])}
	for _, slot := range slots {
		proof.StorageProof = append(proof.StorageProof, struct {
			Key   common.Hash
			Proof []hexutil.Bytes
		}{slot, open(storage, slot[:])})
	}
	return state.Hash(), proof
}

// The implementation changes between two L1 roots. The later root also
// contains a second Accepted endpoint and another future proof route.
func TestHistoricalAcceptedAcrossUpgrades(t *testing.T) {
	r := checkpoint.AcceptedRoute{Address: common.Address{2}, ProxyCodeHash: common.Hash{3}, Network: word(10), Instance: word(11)}
	implementation := common.HexToHash("0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc")
	storage := map[common.Hash]common.Hash{word(4): word(1), word(5): r.Network, word(6): r.Instance, implementation: word(15)}
	add := func(h uint64, config common.Hash) ([]byte, common.Hash) {
		// Reproduce the Solidity mapping and the twelve static words independently.
		height, table := word(h), word(12)
		base := crypto.Keccak256Hash(height[:], table[:]).Big()
		raw := make([]byte, 0, 384)
		for i, value := range [12]common.Hash{word(20 + h), config, height, word(30 + h), word(40 + h), height, word(50 + h), word(60 + h)} {
			slot := common.BigToHash(new(big.Int).Add(base, big.NewInt(int64(i))))
			storage[slot] = value
			raw = append(raw, value[:]...)
			if i == 2 && checkpoint.AcceptedHeightSlot(h) != slot {
				t.Fatal("wrong Recheck endpoint slot")
			}
		}
		return raw, crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), r.Network[:], r.Instance[:], raw)
	}
	batch, bitmapSlot := word(37), word(10)
	storage[crypto.Keccak256Hash(batch[:], bitmapSlot[:])] = word(3)
	publication := func(root common.Hash) {
		t.Helper()
		ids := []common.Hash{batch}
		_, proof := proxyOpening(t, r.Address, r.ProxyCodeHash, storage, checkpoint.PublicationProofSlots(ids))
		got, err := checkpoint.VerifyPublicationsAt(root, r, ids, proof)
		if err != nil || got[batch] != word(3) {
			t.Fatal("lost publication across implementation change", got, err)
		}
	}
	p1, p2 := word(71), word(72)
	first, id1 := add(1, p1)
	oldRoot, old := proxyOpening(t, r.Address, r.ProxyCodeHash, storage, checkpoint.AcceptedProofSlots(1))
	publication(oldRoot)
	storage[implementation], storage[word(4)] = word(16), word(2)
	version, routes := word(3), word(7)
	storage[crypto.Keccak256Hash(version[:], routes[:])] = word(17)
	second, id2 := add(2, p2)
	newRoot, current := proxyOpening(t, r.Address, r.ProxyCodeHash, storage, checkpoint.AcceptedProofSlots(2))
	publication(newRoot)
	_, replay := proxyOpening(t, r.Address, r.ProxyCodeHash, storage, checkpoint.AcceptedProofSlots(1))
	_, cursor := proxyOpening(t, r.Address, r.ProxyCodeHash, storage, checkpoint.AcceptedProofSlots(0))
	if !slices.Equal(checkpoint.AcceptedProofSlots(0), []common.Hash{word(5), word(6), word(4)}) || len(old.StorageProof) != 14 {
		t.Fatal("unexpected proof slots for the governed proxy")
	}
	if height, err := checkpoint.VerifyLatestAcceptedAt(newRoot, r, cursor); err != nil || height != 2 {
		t.Fatal("wrong cursor", height, err)
	}
	check := func(root common.Hash, opening checkpoint.AccountOpening, height uint64, config, id common.Hash, raw []byte) {
		t.Helper()
		got, actual, err := checkpoint.VerifyAcceptedAt(root, r, height, opening)
		if err != nil || actual != id || got.ProofConfigHash != config || !bytes.Equal(got.RecordABI(), raw) {
			t.Fatal("lost historical record", got, actual, err)
		}
		got.ProofConfigHash[0] ^= 1
		if err := got.CheckID(r, id); err == nil {
			t.Fatal("accepted substituted record proof configuration")
		}
	}
	check(newRoot, current, 2, p2, id2, second)
	check(newRoot, replay, 1, p1, id1, first)
	check(oldRoot, old, 1, p1, id1, first)
	if _, _, err := checkpoint.VerifyAcceptedAt(newRoot, r, 1, old); err == nil {
		t.Fatal("mixed proxy openings across historical execution roots")
	}
	for _, field := range []string{"address", "proxy", "network", "instance"} {
		changed := r
		switch field {
		case "address":
			changed.Address[0] ^= 1
		case "proxy":
			changed.ProxyCodeHash[0] ^= 1
		case "network":
			changed.Network[0] ^= 1
		case "instance":
			changed.Instance[0] ^= 1
		}
		if _, _, err := checkpoint.VerifyAcceptedAt(newRoot, changed, 1, replay); err == nil {
			t.Fatal("accepted wrong", field)
		}
	}
	replay.StorageProof = slices.Delete(replay.StorageProof, 3, 4)
	if _, _, err := checkpoint.VerifyAcceptedAt(newRoot, r, 1, replay); err == nil {
		t.Fatal("filled missing historical proof configuration")
	}
}

func TestSettlementFinalizedRegistration(t *testing.T) {
	t.Parallel()
	id := common.Hash{3}
	slot := checkpoint.RegistrationSlot(id)
	code := crypto.Keccak256Hash([]byte("approved registry"))
	address := common.Address{2}
	var layout route
	layout.Registry, layout.RegistryCodeHash = address, code
	for _, tc := range []struct {
		name                 string
		value                uint64
		proofSlot, checkCode common.Hash
		want                 protocol.HistoryVersion
		errorMatch           string
	}{
		{"first version", 1, slot, code, 1, ""},
		{"second version", 2, slot, code, 2, ""},
		{"full uint32", 1<<32 - 1, slot, code, 1<<32 - 1, ""},
		{"noncanonical version", 1<<32 + 1, slot, code, 0, "noncanonical"},
		{"absent in finalized state", 0, slot, code, 0, ""},
		{"different checkpoint", 1, common.Hash{4}, code, 0, "missing"},
		{"unapproved registry", 1, slot, common.Hash{9}, 0, "HistoryRegistry code differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage := map[common.Hash]common.Hash{slot: word(tc.value)}
			root, proof := proxyOpening(t, address, code, storage, []common.Hash{tc.proofSlot})
			pair := checkpoint.RegistryOpening{Proxy: proof}
			approval := layout
			approval.RegistryCodeHash = tc.checkCode
			version, err := approval.CheckpointVersion(root, id, pair)
			if version != tc.want || tc.errorMatch == "" && err != nil || tc.errorMatch != "" && (err == nil || !strings.Contains(err.Error(), tc.errorMatch)) {
				t.Fatalf("registered version %v, error %v", version, err)
			}
			if _, err := approval.CheckpointVersion(common.Hash{11}, id, pair); err == nil {
				t.Fatal("registration proof opened under a different execution root")
			}
			if tc.want != 0 {
				wrong := layout.RegistryRoute
				wrong.Registry = common.Address{9}
				if _, err := wrong.CheckpointVersion(root, id, pair); err == nil {
					t.Fatal("accepted registration from another proxy")
				}
				pair.Proxy.StorageProof = nil
				if _, err := approval.CheckpointVersion(root, id, pair); err == nil {
					t.Fatal("accepted registration without its storage proof")
				}
			}
		})
	}
}

func TestRegistryRetainsCheckpointVersions(t *testing.T) {
	auth := l1source.Authority{Genesis: word(1), GloasEpoch: 12, Preset: l1source.Mainnet}
	r := route{rules: checkpoint.ApprovedRules(auth)}
	r.Registry, r.RegistryCodeHash, r.HistoryInstance = common.Address{2}, word(3), word(4)
	first := checkpoint.Registration{Network: auth.Genesis, Instance: r.HistoryInstance, HistoryVersion: 1,
		Epoch: 2, Slot: 64, BlockRoot: word(5), StateRoot: word(6)}
	next := first
	next.HistoryVersion = 2
	one, err := first.ID()
	if err != nil {
		t.Fatal(err)
	}
	two, err := next.ID()
	if err != nil || two == one {
		t.Fatal("same header under a new version needs a distinct checkpoint", err)
	}
	// Independently derive both Solidity mapping slots. The same proxy
	// retains H1 after its active implementation has switched to H2.
	mapping := word(0)
	s1 := crypto.Keccak256Hash(one[:], mapping[:])
	s2 := crypto.Keccak256Hash(two[:], mapping[:])
	root, p := proxyOpening(t, r.Registry, r.RegistryCodeHash, map[common.Hash]common.Hash{s1: word(1), s2: word(2)}, []common.Hash{s1, s2})
	proof := checkpoint.RegistryOpening{Proxy: p}
	if _, err := r.verifyRegistration(root, two, proof, next); err == nil {
		t.Fatal("mapping value installed unapproved local rules")
	}
	r.rules.Versions[2] = checkpoint.BeaconRules{GloasEpoch: 9, Preset: l1source.Mainnet}
	if a, err := r.verifyRegistration(root, two, proof, next); err != nil || a.GloasEpoch != 9 {
		t.Fatal("independent H2 registration", err)
	}
	if a, err := r.verifyRegistration(root, one, proof, first); err != nil || a.GloasEpoch != 12 {
		t.Fatal("uncached H1 registration after H2", err)
	}
	if _, err := r.verifyRegistration(root, one, proof, next); err == nil {
		t.Fatal("accepted a witness-selected version")
	}
}

func TestRestoreFinalizedSettlementVersions(t *testing.T) {
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	n := openTestSettlementNode(t)
	authority := l1source.Authority{Genesis: word(1), GloasEpoch: 12, Preset: l1source.Mainnet}
	s := &Sync{db: db, authority: authority, route: route{rules: checkpoint.ApprovedRules(authority)}, node: n,
		view:      protocol.SettlementFacts{Network: n.RouteAuthority().Instance, Genesis: n.Head().BlockID, Instance: word(2)},
		finalized: make(map[uint64]finalizedRecord)}
	if err := s.restore(); err != nil {
		t.Fatal(err)
	}
	// The index starts with H1 only. Add a later authenticated endpoint
	// under an independently approved H2 while retaining the first one.
	for _, h := range []uint64{1, 2} {
		if h == 2 {
			s.route.rules.Versions[2] = checkpoint.BeaconRules{GloasEpoch: 9, Preset: l1source.Mainnet}
		}
		fact := protocol.FinalizedRange{ID: word(h + 2), RegisteredID: word(h + 4), BatchCommitment: word(h + 6),
			HistoryVersion: protocol.HistoryVersion(h), Head: protocol.BlockAnchor{H: h, BlockID: word(h + 8)}, Outbox: new(protocol.OutboxCheckpoint)}
		anchor := l1source.Anchor{Number: h, Execution: word(h + 10)}
		if err := s.retainFinalized(anchor, finalizedRecord{Range: fact}, finalityProof{L1: anchor}); err != nil {
			t.Fatal(err)
		}
	}
	clear(s.finalized)
	if err := s.restore(); err != nil {
		t.Fatal(err)
	}
	got := n.History().FinalizedCandidates(0)
	if len(got) != 2 || got[0].HistoryVersion != 1 || got[0].BatchCommitment != word(7) || got[1].HistoryVersion != 2 || got[1].BatchCommitment != word(8) {
		t.Fatal("lost finalized version or Batch commitment at restart", got)
	}
	// A later checkpoint can promote an old endpoint while the tip stays
	// fixed. A failed publication must leave the old observation intact.
	promoted := s.finalized[1]
	promoted.BeaconSlot++
	promoted.Range.RegisteredID = word(17)
	anchor := l1source.Anchor{Number: 3, Execution: word(13)}
	if err := s.retainFinalized(anchor, promoted, finalityProof{L1: anchor}); err != nil {
		t.Fatal(err)
	}
	s.node = unavailablePublisher{n}
	if err := s.publishFinalized(); err == nil {
		t.Fatal("unexpected publication success")
	}
	if old := n.History().FinalizedCandidates(0); !slices.Equal(old, got) {
		t.Fatal("failed promotion changed the installed observation")
	}
	s.node = n
	if err := s.publishFinalized(); err != nil {
		t.Fatal(err)
	}
	if next := n.History().FinalizedCandidates(0); len(next) != 2 || next[0] != promoted.Range || next[1] != got[1] {
		t.Fatal("checkpoint promotion was lost or displaced the tip", next)
	}
	delete(s.route.rules.Versions, 2)
	if err := s.restore(); err == nil || !strings.Contains(err.Error(), "unsupported history version") {
		t.Fatal("reopened H2 under H1-only rules", err)
	}
}

func TestRegistryFinalityConflict(t *testing.T) {
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	authority := l1source.Authority{GloasEpoch: 6, Preset: l1source.Mainnet}
	s := &Sync{db: db, authority: authority, node: openTestSettlementNode(t), finalized: make(map[uint64]finalizedRecord)}
	if err := s.restore(); err != nil {
		t.Fatal(err)
	}
	anchor := l1source.Anchor{Number: 10, Execution: common.Hash{1}}
	proof := finalityProof{L1: l1source.Anchor{Number: 10, Execution: common.Hash{2}}}
	var r finalizedRecord
	r.Range.ID, r.Range.RegisteredID = common.Hash{3}, common.Hash{4}
	r.Range.Head.H = 7
	if err := s.retainFinalized(anchor, r, proof); !errors.Is(err, l1source.ErrFinalityConflict) || !s.node.History().Halted() || len(s.finalized) != 0 {
		t.Fatal("conflicting registration advanced settlement", err)
	}
	raw, err := db.Get([]byte(finalityConflictKey))
	if err != nil || !bytes.Contains(raw, []byte(anchor.Execution.Hex())) || !bytes.Contains(raw, []byte(proof.L1.Execution.Hex())) {
		t.Fatal("missing conflicting execution anchors", err)
	}
	s.node = openTestSettlementNode(t)
	// The same Ethereum Genesis and Fulu bootstrap can be reused with a
	// different future Gloas activation. Never publish cached registrations
	// or apply a cached halt under different approved Beacon rules.
	for _, other := range []l1source.Authority{
		{GloasEpoch: 7, Preset: l1source.Mainnet},
		{GloasEpoch: 6, Preset: l1source.Minimal},
	} {
		s.authority = other
		if err := s.restore(); err == nil || !strings.Contains(err.Error(), "different approved route") || s.node.History().Halted() {
			t.Fatal("reused index under different Registry parameters", err)
		}
	}
	s.authority = authority
	if err := s.restore(); err == nil || !s.node.History().Halted() {
		t.Fatal("lost settlement halt after reopening", err)
	}
}
