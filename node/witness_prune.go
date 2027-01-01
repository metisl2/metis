package node

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/storage"
)

type VerifiedArchive struct {
	Peer   peer.ID
	Cursor ArchiveCursor
}

type WitnessPruneProgress struct {
	Genesis  common.Hash
	Through  uint64
	Archives [2]VerifiedArchive `json:",omitzero"`
}

func (n *History) WitnessPruneProgress() (WitnessPruneProgress, error) {
	p := WitnessPruneProgress{Genesis: n.image.Commitments.GenesisBlockID}
	data, err := storage.ReadWitnessPruneProgress(n.cl)
	if err != nil || data == nil {
		return p, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, err
	}
	if p.Genesis != n.image.Commitments.GenesisBlockID {
		return p, fmt.Errorf("witness pruning progress belongs to another Genesis")
	}
	return p, nil
}

// PruneLocalWitnesses evicts a consecutive prefix of derived Witness bytes
// on a signing node. Its complete local states and authenticated replay inputs
// support regeneration. The caller must hold the coordinator.
func (n *Node) PruneLocalWitnesses(from, to uint64, progress WitnessPruneProgress) error {
	if from == 0 || n.halted || n.base != nil || from != max(n.Records().FirstRecord(), progress.Through+1) ||
		to < from || to > n.head.H || progress.Genesis != n.image.Commitments.GenesisBlockID {
		return fmt.Errorf("cannot prune requested local witness history")
	}
	progress.Through = to
	return n.persistWitnessPrune(from, to, progress)
}

// PrepareVerifiedWitnessPrune checks the installed side of the independent
// Archive audits outside the coordinator. Invoke the commit under the
// coordinator while the same state generation remains pinned.
func (n *Node) PrepareVerifiedWitnessPrune(ctx context.Context, from, to uint64, progress WitnessPruneProgress) (func() error, error) {
	v := n.History().WithContext(ctx)
	records := v.Records()
	if from == 0 || to < from || to > v.head.H || v.halted || from < records.FirstRecord() {
		return nil, fmt.Errorf("cannot prune requested history")
	}
	if progress.Genesis != v.image.Commitments.GenesisBlockID || progress.Archives[0].Peer == progress.Archives[1].Peer {
		return nil, fmt.Errorf("two independent Archives required")
	}
	generation := v.authentication.generation()
	for _, archive := range progress.Archives {
		h := archive.Cursor.Head.H
		if archive.Peer == "" || h < to || h > v.head.H {
			return nil, fmt.Errorf("both Archives must cover the witness range")
		}
		local, err := records.InstalledHeadAt(h)
		if err != nil {
			return nil, err
		}
		if local != archive.Cursor.Head {
			return nil, fmt.Errorf("archive cursor differs from installed history")
		}
	}
	permissions, err := v.witnessPermissions(from, min(to, v.StateAnchor().H))
	if err != nil {
		return nil, err
	}
	return func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if n.halted || n.installedBackend != v.installedBackend || generation != n.authentication.generation() {
			return errHistoryChanged
		}
		if err := permissions.check(v); err != nil {
			return err
		}
		return n.pruneVerifiedWitnesses(from, to, progress)
	}, nil
}

type witnessPermissions struct {
	offlineThrough uint64
	certificates   map[common.Hash]*finalizedRangeEvidence
}

// A trusted endpoint alone cannot authorize discarding a Witness. Remember
// only the permissions that authenticated the retained rows being pruned.
func (v *History) witnessPermissions(from, through uint64) (witnessPermissions, error) {
	p := witnessPermissions{certificates: make(map[common.Hash]*finalizedRangeEvidence)}
	for h := from; h <= through; h++ {
		_, cursor, err := v.readAuthenticated(h, observeHistory)
		if err != nil {
			return p, err
		}
		perm := v.replayPermission(h, cursor)
		if f := perm.certificate; f != nil {
			p.certificates[f.Record.ID] = f
		}
		p.offlineThrough = max(p.offlineThrough, perm.offlineThrough)
	}
	return p, nil
}

func (p witnessPermissions) check(v *History) error {
	for _, f := range p.certificates {
		if err := v.checkCertificatePermission(f); err != nil {
			return err
		}
	}
	if p.offlineThrough != 0 {
		return v.recovery.policy.Check(p.offlineThrough)
	}
	return nil
}

func (n *Node) pruneVerifiedWitnesses(from, to uint64, progress WitnessPruneProgress) error {
	// Manual pruning can leave holes. When this deletion closes a hole,
	// include later Witnesses that both Archives cover and are already absent.
	limit := min(progress.Archives[0].Cursor.Head.H, progress.Archives[1].Cursor.Head.H)
	for h := max(n.Records().FirstRecord(), progress.Through+1); h <= limit; h++ {
		if h >= from && h <= to {
			h = to
		} else {
			has, err := n.Records().HasWitness(h)
			if err != nil {
				return err
			}
			if has {
				break
			}
		}
		progress.Through = h
	}
	return n.persistWitnessPrune(from, to, progress)
}

func (n *Node) persistWitnessPrune(from, to uint64, progress WitnessPruneProgress) error {
	data, err := json.Marshal(progress)
	if err != nil {
		return err
	}
	return storage.PruneWitnesses(n.cl, from, to, data)
}
