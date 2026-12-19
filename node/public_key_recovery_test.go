package node

import (
	"bytes"
	"errors"
	"testing"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestActivePublicKeyGate(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	parent := f.n.Head()
	key := f.n.native.ValidatorKey
	ref := key
	publicKey, err := f.replica.History().PublicKey(ref)
	if err != nil {
		t.Fatal(err)
	}
	// Delete only the off-chain key. The authorized state and the signing
	// journal are intact, so the production gate must stop on availability.
	rows := f.n.cl.NewIterator([]byte("public-key/"), nil)
	var row []byte
	for rows.Next() {
		if bytes.HasSuffix(rows.Key(), ref.KeyID[:]) {
			row = bytes.Clone(rows.Key())
			break
		}
	}
	err = rows.Error()
	rows.Release()
	if err != nil || len(row) == 0 {
		t.Fatalf("find validator public key row: %v", err)
	}
	if err := f.n.cl.Delete(row); err != nil {
		t.Fatal(err)
	}
	if missing := f.n.History().MissingActivePublicKeys(); len(missing) != 1 || missing[0] != ref {
		t.Fatalf("unexpected missing role keys: %+v", missing)
	}
	if _, err := f.n.Produce(t.Context(), &f.clock, f.val, f.seq, protocol.Input{BidGwei: 1}); !errors.Is(err, storage.ErrPublicKeyUnavailable) || f.n.Head() != parent {
		t.Fatalf("production with an unavailable validator key: %v", err)
	}
	header := protocol.SignedHeader{Header: protocol.ResultHeader{NetworkInstanceID: f.n.image.NetworkInstanceID(), Height: parent.H + 1, ParentID: parent.BlockID}}
	header.Signature = auctionTestSignature(t, f.val, protocol.ResultSigning, &header.Header)
	if err := f.n.round().AuthenticateNextHeader(header); !errors.Is(err, storage.ErrPublicKeyUnavailable) || errors.Is(err, consensus.ErrInvalidSignedHeader) {
		t.Fatalf("missing key should stop signature authentication without blaming the peer: %v", err)
	}
	bad := bytes.Clone(publicKey)
	bad[0] ^= 1
	if err := f.n.History().RetainPublicKey(ref, bad); err == nil || len(f.n.History().MissingActivePublicKeys()) != 1 {
		t.Fatalf("wrong key preimage opened the signing gate: %v", err)
	}
	if err := f.n.History().RetainPublicKey(ref, publicKey); err != nil {
		t.Fatal(err)
	}
	if err := f.n.round().AuthenticateNextHeader(header); err != nil {
		t.Fatalf("authenticate with the recovered public key: %v", err)
	}
	f.normal()
	if f.n.Head().H != parent.H+1 {
		t.Fatal("production did not resume with the matching durable key")
	}
}
