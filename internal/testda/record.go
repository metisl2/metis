// Package testda builds DA fixtures at the installed record boundary.
package testda

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

// RecommitRecord rebinds the DA inputs after editing an Open. The collector's trust boundary
// is jointly installed records. These fixtures test commitments and timing,
// independently of the node's signature checks and execution.
func RecommitRecord(t *testing.T, r *protocol.Record) common.Hash {
	t.Helper()
	auction, err := r.Open.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	r.Winner.Bid.AuctionID, r.Selection.AuctionID = auction, auction
	r.Selection.WinningBid, err = r.Winner.Bid.BidID()
	if err != nil {
		t.Fatal(err)
	}
	r.Body.OpenRoot, err = protocol.HashTreeRoot(&r.Open)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.SelectionRoot, err = r.Selection.SelectionID()
	if err != nil {
		t.Fatal(err)
	}
	r.Header.BodyRoot, err = protocol.HashTreeRoot(&r.Body)
	if err != nil {
		t.Fatal(err)
	}
	root, err := protocol.HashTreeRoot(&r.Header)
	if err != nil {
		t.Fatal(err)
	}
	return common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root)))
}
