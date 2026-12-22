package node

import (
	"bytes"
	"errors"
	"maps"
	"slices"

	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

const maxQueuedSidecarsPerRequest = 4
const maxQueuedKeyRevealSidecars = state.MaxPendingKeyRequests * maxQueuedSidecarsPerRequest

// QueuedKeyReveal contains authenticated material held by the coordinator.
// A caller must treat its byte slices as immutable.
type QueuedKeyReveal struct {
	Sidecar protocol.KeyRevealSidecar
	Size    uint32
}

func (n *History) PublicKey(ref protocol.KeyRecord) ([]byte, error) {
	return storage.NewPublicKeyStore(n.cl, protocol.NetworkInstanceID(n.image.NetworkInstanceID())).Get(ref.Algorithm, ref.KeyID)
}

func (n *History) RetainPublicKey(ref protocol.KeyRecord, raw []byte) error {
	return storage.NewPublicKeyStore(n.cl, protocol.NetworkInstanceID(n.image.NetworkInstanceID())).Put(ref.Algorithm, ref.KeyID, raw)
}

// MissingActivePublicKeys derives the lookup addresses from the installed
// role snapshot, without trusting the peer from which a preimage is obtained.
func (n *History) MissingActivePublicKeys() []protocol.KeyRecord {
	seen := make(map[protocol.KeyRecord]bool)
	var missing []protocol.KeyRecord
	check := func(key protocol.KeyRecord) {
		ref := key
		if seen[ref] {
			return
		}
		seen[ref] = true
		if _, err := n.PublicKey(ref); err != nil {
			missing = append(missing, ref)
		}
	}
	check(n.native.ValidatorKey)
	for _, member := range n.native.Members {
		if member.Permission && !member.Exiting && !member.Exited {
			check(member.Key)
		}
	}
	return missing
}

// MissingReplayPublicKeys finds registered historical openings lost by an
// unsigned restore, including keys no longer assigned to any active role.
func (n *History) MissingReplayPublicKeys() ([]protocol.KeyRecord, error) {
	has, err := storage.HasAuthenticatedReplay(n.cl)
	if err != nil || !has {
		return nil, err
	}
	keys, err := n.native.RegisteredKeyRecords()
	if err != nil {
		return nil, err
	}
	missing := keys[:0]
	for _, key := range keys {
		_, err := n.PublicKey(key)
		if errors.Is(err, protocol.ErrPublicKeyUnavailable) {
			missing = append(missing, key)
		} else if err != nil {
			return nil, err
		}
	}
	return missing, nil
}

func (n *Node) requireActivePublicKeys() error {
	if len(n.MissingActivePublicKeys()) != 0 {
		return storage.ErrPublicKeyUnavailable
	}
	return nil
}

// AdmitKeyRevealSidecar verifies the exact transport preimages against the
// historical request before making the sidecar available to peers.
func (n *Node) AdmitKeyRevealSidecar(v protocol.KeyRevealSidecar) (bool, error) {
	if err := n.pruneKeyReveals(); err != nil {
		return false, err
	}
	ref := v.Reveal
	r, err := n.native.PendingKeyRequestAt(ref.Sequence, n.head.H+1)
	if err != nil {
		return false, err
	}
	if r.KeyID != ref.KeyID || r.Sequence != ref.Sequence || r.Instance != n.image.NetworkInstanceID() || !r.KeyRequest() {
		return false, errors.New("key reveal differs from pending request")
	}
	if cached, exists := n.runtime.keyReveals[ref]; exists && bytes.Equal(cached.Sidecar.PublicKey, v.PublicKey) && bytes.Equal(cached.Sidecar.Proof, v.Proof) {
		return false, nil
	}
	if len(n.runtime.keyReveals) >= maxQueuedKeyRevealSidecars || n.runtime.keyRevealCounts[ref.Sequence] >= maxQueuedSidecarsPerRequest {
		return false, errors.New("key reveal sidecar pool full")
	}
	network := protocol.NetworkInstanceID(n.image.NetworkInstanceID())
	outcome, err := protocol.ImplementedAlgorithms().VerifyKeyRevealWitness(network, ref, protocol.SignDigest(r.ProofDigest(n.frozen.Hub)), &v)
	if err != nil {
		return false, err
	}
	if outcome != protocol.KeyRevealValid {
		return false, errors.New("invalid key reveal preimage or proof")
	}
	keys := storage.NewPublicKeyStore(n.cl, network)
	if err := keys.Put(ref.Algorithm, ref.KeyID, v.PublicKey); err != nil {
		return false, err
	}
	v.PublicKey, v.Proof = bytes.Clone(v.PublicKey), bytes.Clone(v.Proof)
	if n.runtime.keyReveals == nil {
		n.runtime.keyReveals = make(map[protocol.KeyRevealCommitment]QueuedKeyReveal)
		n.runtime.keyRevealCounts = make(map[uint64]int)
		n.runtime.preferredKeyReveals = make(map[uint64]protocol.KeyRevealCommitment)
	}
	if n.runtime.keyRevealCounts[ref.Sequence] == 0 {
		n.runtime.preferredKeyReveals[ref.Sequence] = ref
	}
	n.runtime.keyRevealCounts[ref.Sequence]++
	size := protocol.KeyRevealSidecarHeaderBytes + len(v.PublicKey) + len(v.Proof)
	n.runtime.keyReveals[ref] = QueuedKeyReveal{Sidecar: v, Size: uint32(size)} // #nosec G115 -- verified, bounded envelope.
	return true, nil
}

func (n *Node) WantsKeyReveal(ref protocol.KeyRevealCommitment) bool {
	if err := n.pruneKeyReveals(); err != nil || len(n.runtime.keyReveals) >= maxQueuedKeyRevealSidecars {
		return false
	}
	if _, exists := n.runtime.keyReveals[ref]; exists {
		return false
	}
	r, err := n.native.PendingKeyRequestAt(ref.Sequence, n.head.H+1)
	return err == nil && r.KeyID == ref.KeyID && protocol.ImplementedAlgorithms().Allows(ref.Algorithm) && n.runtime.keyRevealCounts[ref.Sequence] < maxQueuedSidecarsPerRequest
}

func (n *Node) KeyRevealSidecar(ref protocol.KeyRevealCommitment) (QueuedKeyReveal, bool) {
	if err := n.pruneKeyReveals(); err == nil {
		if entry, exists := n.runtime.keyReveals[ref]; exists {
			return entry, true
		}
	}
	network := protocol.NetworkInstanceID(n.image.NetworkInstanceID())
	proof, err := storage.ReadArchivedKeyRevealPoP(n.cl, network, ref, n.head.H)
	if err != nil {
		return QueuedKeyReveal{}, false
	}
	key, err := n.PublicKey(protocol.KeyRecord{Algorithm: ref.Algorithm, KeyID: ref.KeyID})
	if err != nil {
		return QueuedKeyReveal{}, false
	}
	size := protocol.KeyRevealSidecarHeaderBytes + len(key) + len(proof)
	sidecar := protocol.KeyRevealSidecar{Reveal: ref, PublicKey: key, Proof: proof}
	return QueuedKeyReveal{Sidecar: sidecar, Size: uint32(size)}, true // #nosec G115 -- verified, bounded envelope.
}

// archiveKeyReveals records only the verified inputs of a NORMAL transition.
// The CL archive sync makes the PoP durable before CommonHead advances.
func (n *installer) archiveKeyReveals(rows ethdb.KeyValueWriter, c *execution.Candidate, height uint64) error {
	network := protocol.NetworkInstanceID(n.image.NetworkInstanceID())
	keys := storage.NewPublicKeyStore(n.cl, network)
	for _, sidecar := range c.KeyRevealWitnesses {
		ref := sidecar.Reveal
		if err := keys.Put(ref.Algorithm, ref.KeyID, sidecar.PublicKey); err != nil {
			return err
		}
		if err := storage.ArchiveKeyRevealPoP(rows, network, ref, height, sidecar.Proof); err != nil {
			return err
		}
	}
	return nil
}

func (n *Node) KeyRevealInventory(after protocol.KeyRevealCommitment, limit int) []QueuedKeyReveal {
	if err := n.pruneKeyReveals(); err != nil {
		return nil
	}
	refs := make([]protocol.KeyRevealCommitment, 0, len(n.runtime.keyReveals))
	for ref := range n.runtime.keyReveals {
		if protocol.CompareKeyRevealCommitments(ref, after) > 0 {
			refs = append(refs, ref)
		}
	}
	slices.SortFunc(refs, protocol.CompareKeyRevealCommitments)
	count := min(limit, len(refs))
	entries := make([]QueuedKeyReveal, 0, count)
	for _, ref := range refs[:count] {
		entries = append(entries, n.runtime.keyReveals[ref])
	}
	return entries
}

// Candidate building uses the first authenticated sidecar for each pending
// sequence. Alternative commitments remain independently available to peers.
func (n *Node) preferredKeyReveals(enrollment protocol.SignaturePolicy) []protocol.KeyRevealSidecar {
	if err := n.pruneKeyReveals(); err != nil {
		return nil
	}
	if len(n.runtime.preferredKeyReveals) == 0 {
		return nil
	}
	db, err := n.openCandidateState(n.head.ExecutionRoot)
	header := n.CurrentHeader()
	if err != nil || header == nil || db.GetCodeHash(n.frozen.Escrow) != n.frozen.Schedule.RulesAt(header.Time).DepositEscrowCodeHash {
		return nil
	}
	type paidReveal struct {
		ref protocol.KeyRevealCommitment
		fee execution.KeyRevealFeeRecord
	}
	available := make([]paidReveal, 0, len(n.runtime.preferredKeyReveals))
	for sequence, ref := range n.runtime.preferredKeyReveals {
		if !enrollment.Allows(ref.Algorithm) {
			continue
		}
		fee, err := execution.ReadKeyRevealFee(db, n.frozen.Escrow, sequence)
		if err != nil {
			return nil
		}
		if fee.Status == execution.KeyRevealFeePendingReveal {
			available = append(available, paidReveal{ref, fee})
		}
	}
	slices.SortFunc(available, func(a, b paidReveal) int {
		if comparison := b.fee.TipWei.Cmp(&a.fee.TipWei); comparison != 0 {
			return comparison
		}
		return protocol.CompareKeyRevealCommitments(a.ref, b.ref)
	})
	count := min(protocol.MaxKeyRevealsPerCandidate, len(available))
	reveals := make([]protocol.KeyRevealSidecar, 0, count)
	for _, entry := range available[:count] {
		reveals = append(reveals, n.runtime.keyReveals[entry.ref].Sidecar)
	}
	return reveals
}

func (n *Node) pruneKeyReveals() error {
	if n.runtime.keyRevealsPrunedAt == n.head.H {
		return nil
	}
	policy := protocol.ImplementedAlgorithms()
	if !policy.Known() {
		return protocol.ErrUnknownProtocolVersion
	}
	for ref := range n.runtime.keyReveals {
		record, ok := n.native.Request(ref.Sequence)
		if err := n.native.Tree.Err(); err != nil {
			return err
		}
		keep := ok && record.Status == state.PendingKey && policy.Allows(ref.Algorithm)
		if keep {
			pending, err := n.native.PendingKeyRequest(ref.Sequence)
			if err != nil {
				return err
			}
			keep = pending.KeyID == ref.KeyID && n.head.H < record.ExpiresAtH-1
		}
		if !keep {
			delete(n.runtime.keyReveals, ref)
			n.runtime.keyRevealCounts[ref.Sequence]--
			if n.runtime.preferredKeyReveals[ref.Sequence] == ref {
				delete(n.runtime.preferredKeyReveals, ref.Sequence)
			}
			if n.runtime.keyRevealCounts[ref.Sequence] == 0 {
				delete(n.runtime.keyRevealCounts, ref.Sequence)
			}
		}
	}
	fallback := make(map[uint64]protocol.KeyRevealCommitment)
	for ref := range n.runtime.keyReveals {
		if _, exists := n.runtime.preferredKeyReveals[ref.Sequence]; exists {
			continue
		}
		best, exists := fallback[ref.Sequence]
		if !exists || protocol.CompareKeyRevealCommitments(ref, best) < 0 {
			fallback[ref.Sequence] = ref
		}
	}
	maps.Copy(n.runtime.preferredKeyReveals, fallback)
	n.runtime.keyRevealsPrunedAt = n.head.H
	return nil
}
