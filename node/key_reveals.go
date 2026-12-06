package node

import (
	"bytes"
	"errors"
	"slices"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

const maxQueuedKeyReveals = 1024

// QueuedKeyReveal contains authenticated, read-only material. Its byte slices
// remain immutable even after the entry leaves the queue.
type QueuedKeyReveal struct {
	Reveal protocol.KeyReveal
	KeyID  protocol.Hash
	Size   uint32
}

// AdmitKeyReveal queues the first valid proof for a request. The caller holds
// the coordinator, as it does for inventory, lookup and candidate construction.
func (n *Node) AdmitKeyReveal(v protocol.KeyReveal) (bool, error) {
	if err := n.pruneKeyReveals(); err != nil {
		return false, err
	}
	r, err := n.native.PendingKeyRequest(v.Sequence)
	if err != nil {
		return false, err
	}
	entry, exists := n.runtime.keyReveals[v.Sequence]
	if exists && entry.KeyID == r.KeyID && entry.Reveal.Algorithm == v.Algorithm &&
		bytes.Equal(entry.Reveal.PublicKey, v.PublicKey) && bytes.Equal(entry.Reveal.Proof, v.Proof) {
		return false, nil
	}
	if _, err = v.AuthenticatedKey(r, n.frozen.Hub, n.round().SignaturePolicy()); err != nil {
		return false, err
	}
	if exists && entry.KeyID == r.KeyID {
		return false, nil
	}
	if len(n.runtime.keyReveals) >= maxQueuedKeyReveals {
		if err := n.pruneKeyReveals(); err != nil {
			return false, err
		}
		if len(n.runtime.keyReveals) >= maxQueuedKeyReveals {
			return false, errors.New("key reveal pool full")
		}
	}
	size, err := protocol.SizeSSZ(&v)
	if err != nil {
		return false, err
	}
	v.PublicKey = bytes.Clone(v.PublicKey)
	v.Proof = bytes.Clone(v.Proof)
	entry = QueuedKeyReveal{Reveal: v, KeyID: r.KeyID, Size: uint32(size)} // #nosec G115 -- authenticated algorithm and SSZ bounds limit size.
	if n.runtime.keyReveals == nil {
		n.runtime.keyReveals = make(map[uint64]QueuedKeyReveal)
	}
	n.runtime.keyReveals[v.Sequence] = entry
	return true, nil
}

func (n *Node) WantsKeyReveal(sequence uint64, keyID protocol.Hash) bool {
	if entry, exists := n.runtime.keyReveals[sequence]; exists && entry.KeyID == keyID {
		return false
	}
	r, err := n.native.PendingKeyRequest(sequence)
	return err == nil && r.KeyID == keyID
}

func (n *Node) KeyReveal(sequence uint64) (QueuedKeyReveal, bool) {
	if err := n.pruneKeyReveals(); err != nil {
		return QueuedKeyReveal{}, false
	}
	entry, exists := n.runtime.keyReveals[sequence]
	return entry, exists
}

func (n *Node) KeyRevealInventory(after uint64, limit int) []QueuedKeyReveal {
	if err := n.pruneKeyReveals(); err != nil {
		return nil
	}
	sequences := make([]uint64, 0, len(n.runtime.keyReveals))
	for sequence := range n.runtime.keyReveals {
		if sequence > after {
			sequences = append(sequences, sequence)
		}
	}
	slices.Sort(sequences)
	count := min(limit, len(sequences))
	entries := make([]QueuedKeyReveal, 0, count)
	for _, sequence := range sequences[:count] {
		entries = append(entries, n.runtime.keyReveals[sequence])
	}
	return entries
}

// Pending requests keep their original key commitment. An installed successor
// can make them terminal, so only the first access at each height needs a sweep.
func (n *Node) pruneKeyReveals() error {
	if n.runtime.keyRevealsPrunedAt == n.head.H {
		return nil
	}
	policy := n.round().SignaturePolicy()
	if !policy.Known() {
		return protocol.ErrUnknownSignatureProfile
	}
	for sequence, entry := range n.runtime.keyReveals {
		record, ok := n.native.Request(sequence)
		if err := n.native.Tree.Err(); err != nil {
			return err
		}
		if !ok || record.Status != state.PendingKey || !policy.Allows(entry.Reveal.Algorithm) {
			delete(n.runtime.keyReveals, sequence)
		}
	}
	n.runtime.keyRevealsPrunedAt = n.head.H
	return nil
}
