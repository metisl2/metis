package node

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"

	rolesigner "github.com/metisl2/metis/signer"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

const signaturePinPrefix = "signature-pin/"
const signaturePruneKey = "signature-prune-progress"

type SignatureProgress struct {
	Through, ReleasedBytes, RemovedSidecars uint64
	AcceptedID                              common.Hash
	Archives                                [2]string
}

func (n *History) SignatureProgress() (SignatureProgress, error) {
	var p SignatureProgress
	has, err := n.cl.Has([]byte(signaturePruneKey))
	if err != nil || !has {
		return p, err
	}
	raw, err := n.cl.Get([]byte(signaturePruneKey))
	if err != nil {
		return p, err
	}
	err = json.Unmarshal(raw, &p)
	return p, err
}

// SignatureArchiveReceipt records the archives that covered one finalized
// settlement. Its key is the Accepted record's commitment to the ordered list
// of Batch IDs, including when that list contains just one Batch.
type SignatureArchiveReceipt struct {
	BatchCommitment, AcceptedID common.Hash
	StartHeight, EndHeight      uint64
	FailureDomains              [2]string
}

func archiveReceiptKey(id common.Hash) []byte {
	return append([]byte("signature-archive-coverage/"), id[:]...)
}

func (n *History) SignatureArchiveReceipt(commitment common.Hash) (*SignatureArchiveReceipt, error) {
	key := archiveReceiptKey(commitment)
	has, err := n.cl.Has(key)
	if err != nil || !has {
		return nil, err
	}
	raw, err := n.cl.Get(key)
	if err != nil {
		return nil, err
	}
	var receipt SignatureArchiveReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, err
	}
	return &receipt, nil
}

// SignatureReleaseCheckpoint returns the exact certificate of the durable CL
// GC watermark for a custodian checking the same installed history offline.
func (n *History) SignatureReleaseCheckpoint() (protocol.FinalizedRange, common.Hash, error) {
	var f finalizedRangeEvidence
	p, err := n.SignatureProgress()
	if err != nil || n.halted || p.Through == 0 || p.Through > n.head.H {
		return f.Record, common.Hash{}, errors.Join(err, errors.New("no eligible signature release checkpoint"))
	}
	raw, err := n.cl.Get(finalityEvidenceKey(p.AcceptedID))
	if err != nil {
		return f.Record, common.Hash{}, err
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return f.Record, common.Hash{}, err
	}
	_, last, err := f.span()
	if err != nil ||
		f.Route == (common.Hash{}) ||
		last.NetworkInstanceID != n.image.NetworkInstanceID() ||
		f.Record.ID != p.AcceptedID ||
		f.Record.RegisteredID == (common.Hash{}) ||
		f.Record.Head.BlockID != last.LastBlockID ||
		last.EndHeight != p.Through ||
		f.Record.Head.H != p.Through ||
		f.Record.Outbox == nil {
		return protocol.FinalizedRange{}, common.Hash{}, errors.New("invalid retained signature release checkpoint")
	}
	installed, err := n.Records().InstalledHeadAt(p.Through)
	if err != nil || installed.BlockAnchor() != f.Record.Head {
		return protocol.FinalizedRange{}, common.Hash{}, errors.Join(err, errors.New("signature release checkpoint is outside installed history"))
	}
	outbox, err := n.InstalledOutbox(installed)
	if err != nil || outbox != *f.Record.Outbox {
		return protocol.FinalizedRange{}, common.Hash{}, errors.Join(err, errors.New("signature release checkpoint Outbox mismatch"))
	}
	return f.Record, f.Route, nil
}

// PruneSignatureBatch is called under the coordinator after independent full
// recovery from both configured archives and reconciliation of local duties.
// It releases the heights of one settlement together: the watermark never
// rests between two Batches that one Accepted record covers.
func (n *Node) PruneSignatureBatch(ctx context.Context, coverage da.RecoveryCoverage, window uint64) error {
	s, id, archives := coverage.Settlement()
	p, err := n.SignatureProgress()
	if err != nil {
		return err
	}
	if s.Check() != nil {
		return errors.New("ineligible signature pruning range")
	}
	m := s.Span()
	if archives[0] == "" || archives[1] == "" || archives[0] == archives[1] || id == (common.Hash{}) || m.StartHeight == 0 || m.EndHeight < m.StartHeight || n.Records().FirstRecord() == 0 || m.StartHeight-1 != max(p.Through, n.Records().FirstRecord()-1) || m.EndHeight > n.head.H || n.head.H-m.EndHeight < window {
		return errors.New("ineligible signature pruning range")
	}
	if err = n.CheckSignaturePins(m.StartHeight, m.EndHeight); err != nil {
		return err
	}
	if n.halted {
		return errors.New("signature maintenance halted")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// The cursor must reauthenticate this exact certificate even when
	// signing previously cached the same Accepted identity.
	history := n.fork()
	cert, err := history.reopenFinalized(id)
	if err != nil {
		return err
	}
	if !cert.Manifests.Equal(s) {
		return errors.New("retained certificate differs from pruning target")
	}
	commitment := cert.Record.BatchCommitment
	anchor := protocol.StateAnchor{BlockAnchor: cert.Record.Head, Outbox: *cert.Record.Outbox}
	if _, match, err := n.MatchAnchor(anchor); err != nil || match != AnchorMatched {
		return errors.Join(err, errors.New("signature replacement endpoint differs from installed state"))
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	for h := m.StartHeight; ; h++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		stored, err := history.loadReplay(ctx, h)
		if err != nil {
			return err
		}
		if err := n.checkInstalledSource(stored); err != nil {
			return err
		}
		if err := n.releaseHeight(rows, stored, id, &p); err != nil {
			return err
		}
		if h == m.EndHeight {
			break
		}
	}
	p.Through, p.AcceptedID, p.Archives = m.EndHeight, id, archives
	if err := p.stageReceipt(rows, commitment, m.StartHeight); err != nil {
		return err
	}
	if n.afterSync != nil {
		n.afterSync("signature-prune-staged")
	}
	if err := coverage.CheckPolicy(); err != nil {
		return err
	}
	if err := rows.Write(); err != nil {
		n.markHalted()
		return err
	}
	if n.afterSync != nil {
		n.afterSync("signature-prune-written")
	}
	if err := n.cl.SyncKeyValue(); err != nil {
		n.markHalted()
		return err
	}
	if n.afterSync != nil {
		n.afterSync("signature-prune-synced")
	}
	return nil
}

func (p SignatureProgress) stageReceipt(rows ethdb.Batch, commitment common.Hash, start uint64) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	receipt, err := json.Marshal(SignatureArchiveReceipt{BatchCommitment: commitment, AcceptedID: p.AcceptedID, StartHeight: start, EndHeight: p.Through, FailureDomains: p.Archives})
	if err != nil {
		return err
	}
	if err := rows.Put(archiveReceiptKey(commitment), receipt); err != nil {
		return err
	}
	return rows.Put([]byte(signaturePruneKey), raw)
}

func (n *Node) releaseHeight(rows ethdb.Batch, stored installedReplay, id common.Hash, p *SignatureProgress) error {
	// Automatic attachment verifies a match against installed history. It
	// cannot turn an offline installation into online signer evidence.
	if !stored.online {
		return nil
	}
	pRecord := stored.row.Public()
	hash := pRecord.RecordHash()
	h := pRecord.Header().Height
	if err := rows.Put(storage.FinalizedReplayKey(h), append(id.Bytes(), hash[:]...)); err != nil {
		return err
	}
	if err := rows.Delete(storage.SignatureReplayKey(h)); err != nil {
		return err
	}
	key := storage.SignatureSidecarKey(h)
	has, err := n.cl.Has(key)
	if err != nil || !has {
		return err
	}
	raw, err := n.cl.Get(key)
	if err != nil {
		return err
	}
	refs, err := n.releasablePoPs(&pRecord)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		count, err := storage.ReleaseKeyRevealPoP(n.cl, rows, protocol.NetworkInstanceID(n.image.NetworkInstanceID()), ref, h)
		if err != nil {
			return err
		}
		p.ReleasedBytes += count
	}
	p.RemovedSidecars++
	p.ReleasedBytes += uint64(len(raw))
	return rows.Delete(key)
}

func (n *Node) releasablePoPs(replay *protocol.PublicReplay) ([]protocol.KeyRevealCommitment, error) {
	if protocol.CommitResult(replay.Header().Kind) != protocol.Normal {
		return nil, nil
	}
	obligations, err := replay.KeyRevealAuthStatements()
	if err != nil {
		return nil, err
	}
	refs := make([]protocol.KeyRevealCommitment, 0, len(obligations))
	for _, o := range obligations {
		ref := o.Commitment()
		req, ok := n.native.Request(ref.Sequence)
		if err := n.native.Tree.Err(); err != nil {
			return nil, err
		}
		if _, queued := n.runtime.keyReveals[ref]; queued || ok && req.Status == state.PendingKey {
			return nil, errors.New("pending key reveal pins signatures in the settlement range")
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

// PinSignatureRange holds existing native material until its custodian explicitly
// releases it after durable handoff. The caller holds the node coordinator.
func (n *Node) PinSignatureRange(owner common.Hash, from, to uint64) error {
	if owner == (common.Hash{}) || from == 0 || to < from || to > n.head.H {
		return errors.New("invalid signature pin")
	}
	key := append([]byte(signaturePinPrefix), owner[:]...)
	pin := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, from), to)
	if has, err := n.cl.Has(key); err != nil {
		return err
	} else if has {
		raw, err := n.cl.Get(key)
		if err != nil || !bytes.Equal(raw, pin) {
			return errors.Join(err, errors.New("owner has a different signature pin"))
		}
		return nil
	}
	for h := from; ; h++ {
		if _, err := n.Records().InstalledRecord(h); err != nil {
			return err
		}
		if h == to {
			break
		}
	}
	if err := n.cl.Put(key, pin); err != nil {
		return err
	}
	return n.cl.SyncKeyValue()
}
func (n *Node) ReleaseSignaturePin(owner common.Hash) error {
	if err := n.cl.Delete(append([]byte(signaturePinPrefix), owner[:]...)); err != nil {
		return err
	}
	return n.cl.SyncKeyValue()
}
func (n *Node) CheckSignaturePins(start, end uint64) error {
	it := n.cl.NewIterator([]byte(signaturePinPrefix), nil)
	defer it.Release()
	for it.Next() {
		v := it.Value()
		if len(v) != 16 {
			return errors.New("invalid signature pin")
		}
		if binary.BigEndian.Uint64(v) <= end && binary.BigEndian.Uint64(v[8:]) >= start {
			return errors.New("signature material pinned")
		}
	}
	return it.Error()
}

func (n *Node) ReconcileSigningBatch(s *rolesigner.Signer, coverage da.RecoveryCoverage, window uint64, retire bool) error {
	settled, accepted, _ := coverage.Settlement()
	if settled.Check() != nil {
		return errors.New("ineligible signer retirement range")
	}
	m := settled.Span()
	if accepted == (common.Hash{}) || m.EndHeight > n.head.H || n.head.H-m.EndHeight < window {
		return errors.New("ineligible signer retirement range")
	}
	a := rolesigner.SigningRetirement{NetworkInstanceID: n.image.NetworkInstanceID(), KeyID: common.Hash(s.Key().ID(protocol.NetworkInstanceID(n.image.NetworkInstanceID()))), Through: m.EndHeight, LastBlockID: m.LastBlockID, AcceptedID: accepted}
	if err := n.CheckSignaturePins(m.StartHeight, m.EndHeight); err != nil {
		return err
	}
	var authorize func() error
	if retire {
		authorize = coverage.CheckPolicy
	}
	return s.ReconcileBatch(m.StartHeight, a, func(h uint64) (protocol.NativeReplay, error) {
		r, err := n.signingReplay(h)
		if err == nil && retire {
			_, err = n.releasablePoPs(new(r.Public()))
		}
		return r, err
	}, n.verifySigningRetirement, authorize)
}

// CompactSignatureHistory reports the net change of the CL database files,
// including concurrent writes and Pebble background compactions.
func (n *History) CompactSignatureHistory(start, end uint64) (int64, error) {
	return storage.MeasureCompaction(n.cl.Path(), func() error {
		if err := n.cl.Compact(storage.SignatureSidecarKey(start), append(storage.SignatureSidecarKey(end), 0)); err != nil {
			return err
		}
		return storage.CompactKeyRevealPoPs(n.cl, protocol.NetworkInstanceID(n.image.NetworkInstanceID()))
	})
}
