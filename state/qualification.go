package state

import (
	"encoding/hex"

	"github.com/metisl2/metis/protocol"
)

type QualificationMember struct {
	Bond
	Discipline
	Role SequencerRole
}
type QualificationStatement struct {
	Network           protocol.NetworkInstanceID
	PreRoot, PostRoot ConsensusStateRoot
	OpenTime          uint64
	Active            []uint64
}
type QualificationWitness struct {
	MinBond, MaxBid, MaxBondGwei, MaxBondBoostBPS, LastSequencerIndex uint64
	HasSequencerIndex                                                 bool
	Registered                                                        []uint64
	Members                                                           []QualificationMember
	Bitmap, Helpers                                                   string
}
type QualificationInterval struct {
	Public  QualificationStatement
	Witness QualificationWitness
}

// QualificationInterval authenticates every registered member without writing the parent.
func (parent BidState) QualificationInterval(openTime uint64) (*QualificationInterval, error) {
	if err := parent.validateRegistered(); err != nil {
		return nil, err
	}
	public := QualificationStatement{parent.Tree.network, parent.Tree.Root(), parent.Tree.Root(), openTime, parent.ActiveSequencerIndices(openTime)}
	witness := QualificationWitness{MinBond: parent.MinBond, MaxBid: parent.MaxBid, MaxBondGwei: parent.MaxBondGwei, MaxBondBoostBPS: parent.MaxBondBoostBPS, LastSequencerIndex: parent.LastSequencerIndex, HasSequencerIndex: parent.HasSequencerIndex, Registered: append([]uint64{}, parent.Registered...), Members: []QualificationMember{}}
	paths := accessSet{}
	open := func(ns uint16, key []byte) {
		paths[hash(keyDomain, parent.Tree.network[:], le16(ns), key)] = struct{}{}
	}
	open(AuctionNamespace, nil)
	open(LastIndexNamespace, nil)
	open(RegisteredNamespace, nil)
	for _, i := range parent.Registered {
		m := parent.Members[i]
		witness.Members = append(witness.Members, QualificationMember{m.Bond, m.Discipline, m.Role(m.Key.KeyID)})
		for _, ns := range []uint16{IdentityNamespace, SequencerBondNamespace, DisciplineNamespace} {
			open(ns, indexKey(i))
		}
	}
	f := parent.Tree.frontier(paths)
	witness.Bitmap = hex.EncodeToString(f.Bitmap)
	witness.Helpers = hex.EncodeToString(f.Helpers)
	return &QualificationInterval{public, witness}, nil
}
