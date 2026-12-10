package p2p

import (
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"

	"github.com/metisl2/metis/protocol"
)

// Completed notices remain fetchable during gossip without growing the active inventory.
const completedNoticeCacheSize = 16

// Active material has its own lock so the winner can repeat a query while the
// coordinator holds the node lock for the delivery window.
type AuctionStore struct {
	mu           sync.RWMutex
	latest       AuctionRef
	recoveryRoot common.Hash
	attempt      uint64
	objects      map[AuctionRef][]byte
	completed    *lru.Cache[AuctionRef, []byte]
}

// PutVerified caches the stages of a snapshot accepted by the node.
func (store *AuctionStore) PutVerified(ref AuctionRef, a *protocol.PublicAuction) ([]AuctionRef, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	prior := store.objects
	if store.latest.Height != ref.Height || store.attempt != a.Open.Attempt {
		prior = nil
	} else if store.latest.Selection != (common.Hash{}) && ref.Selection != (common.Hash{}) && store.latest.Selection != ref.Selection {
		return nil, errors.New("cached selection reference differs")
	}
	var recoveryRoot common.Hash
	if ref.Round > 0 {
		notice := a.Recovery.Notice
		if notice == nil {
			return nil, protocol.ErrDeliveryRecovery
		}
		root, err := protocol.HashTreeRoot(&notice.Notice)
		if err != nil {
			return nil, err
		}
		recoveryRoot = root
		if prior[ref] != nil && store.recoveryRoot != recoveryRoot {
			return nil, errors.New("public recovery notice differs at the same round")
		}
	}
	added, err := missingAuctionStages(ref, *a, prior)
	if err != nil || len(added) == 0 {
		return nil, err
	}
	if prior == nil {
		store.objects = added
	} else {
		if store.latest.Round > 0 {
			delete(store.objects, store.latest)
		}
		maps.Copy(store.objects, added)
	}
	store.latest, store.attempt, store.recoveryRoot = ref, a.Open.Attempt, recoveryRoot
	return slices.Collect(maps.Keys(added)), nil
}

// Each snapshot carries the complete earlier signed stages. Prepare them all
// before changing the store, stopping when we reach an identical cached stage.
func missingAuctionStages(ref AuctionRef, object protocol.PublicAuction, prior map[AuctionRef][]byte) (map[AuctionRef][]byte, error) {
	added := make(map[AuctionRef][]byte)
	for {
		// The node authenticated the entire snapshot before insertion. AuctionID and
		// SelectionID commit to their objects; a known stage retains its first sidecar.
		if prior[ref] != nil {
			return added, nil
		}
		raw, err := protocol.MarshalSSZ(&object)
		if err != nil {
			return nil, err
		}
		added[ref] = raw
		switch {
		case ref.Round > 0:
			ref.Round = 0
			object.Recovery = protocol.DeliveryRecovery{}
		case ref.Selection != (common.Hash{}):
			ref.Selection = common.Hash{}
			object = protocol.PublicAuction{Open: object.Open, OpenSignature: object.OpenSignature, Plan: object.Plan}
		default:
			return added, nil
		}
	}
}

func (store *AuctionStore) Observed(height uint64) (*protocol.PublicAuction, error) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	if store.latest.Height != height || len(store.objects) == 0 {
		return nil, nil
	}
	var auction protocol.PublicAuction
	if err := Decode(store.objects[store.latest], &auction); err != nil {
		return nil, err
	}
	return &auction, nil
}

func (store *AuctionStore) Installed(h uint64) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.latest.Height <= h {
		if store.latest.Round > 0 && store.objects[store.latest] != nil {
			store.cacheCompleted(store.latest, store.objects[store.latest])
		}
		clear(store.objects)
		store.recoveryRoot = common.Hash{}
	}
}

// PutCompletedNotice serves a verified late snapshot without reactivating the auction.
func (store *AuctionStore) PutCompletedNotice(ref AuctionRef, a *protocol.PublicAuction) error {
	raw, err := protocol.MarshalSSZ(a)
	if err != nil {
		return err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	store.cacheCompleted(ref, raw)
	return nil
}

func (store *AuctionStore) cacheCompleted(ref AuctionRef, raw []byte) {
	if store.completed == nil {
		store.completed = lru.NewCache[AuctionRef, []byte](completedNoticeCacheSize)
	}
	store.completed.Add(ref, raw)
}

func (store *AuctionStore) publicObject(ref AuctionRef) []byte {
	store.mu.RLock()
	defer store.mu.RUnlock()
	if raw := store.objects[ref]; raw != nil {
		return raw
	}
	if store.completed != nil {
		raw, _ := store.completed.Get(ref)
		return raw
	}
	return nil
}
func (store *AuctionStore) Read(ref AuctionRef) []byte {
	store.mu.RLock()
	defer store.mu.RUnlock()
	return store.objects[ref]
}

func (store *AuctionStore) Inventory(height uint64) ActiveAuctionInventory {
	store.mu.RLock()
	defer store.mu.RUnlock()
	var objects ActiveAuctionInventory
	if store.latest.Height == height {
		objects.RecoveryRoot = store.recoveryRoot
		for ref := range store.objects {
			objects.Refs = append(objects.Refs, ref)
		}
	}
	return objects
}
func (store *AuctionStore) Contains(ref AuctionRef, recoveryRoot common.Hash) bool {
	store.mu.RLock()
	defer store.mu.RUnlock()
	return store.objects[ref] != nil && (ref.Round == 0 || store.recoveryRoot == recoveryRoot)
}
