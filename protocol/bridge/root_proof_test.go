package bridge

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestRootAuthenticationResponse(t *testing.T) {
	digest := crypto.Keccak256Hash([]byte("first proof"))
	hit := digest[:]
	if ok, got, err := DecodeRootAuthentication(hit); err != nil || !ok || got != digest {
		t.Fatal("wrong first proof", ok, got, err)
	}
	if ok, _, err := DecodeRootAuthentication(make([]byte, 32)); err != nil || ok {
		t.Fatal("wrong cache miss", ok, err)
	}
	for _, raw := range [][]byte{hit[:31], append(hit, 0), append(common.LeftPadBytes([]byte{2}, 32), digest[:]...)} {
		if _, _, err := DecodeRootAuthentication(raw); err == nil {
			t.Fatalf("accepted malformed cache response %x", raw)
		}
	}
}

func TestRootProofVector(t *testing.T) {
	raw, err := os.ReadFile("../../spec/testvectors/bridge/openings.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		StateRoot, Source, Root, OriginID, AcceptedID common.Hash
		Exact, Historical, Applied                    hexutil.Bytes
		Hub                                           struct {
			Who               common.Address
			Code              common.Hash
			Account           []hexutil.Bytes
			Paths, Compressed [][]hexutil.Bytes
		}
	}
	if err = json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	for _, v := range []hexutil.Bytes{f.Exact, f.Historical} {
		p, err := DecodeRootProof(v)
		if err != nil || p.AcceptedID != f.AcceptedID || p.Height != 17 {
			t.Fatal(p, err)
		}
		for _, bad := range [][]byte{v[32:], append(bytes.Clone(v), 0)} {
			if _, err := DecodeRootProof(bad); err == nil {
				t.Fatal("accepted invalid proof")
			}
		}
	}
	h := f.Hub
	account, header, tail := ABIByteSlices(h.Account), ABIByteSlices(h.Paths[0]), ABIByteSlices(h.Compressed[1])
	wire, err := AppliedProof(f.OriginID, account, header, tail)
	if err != nil || !bytes.Equal(wire, f.Applied) {
		t.Fatal("applied proof", err)
	}
	r := RootIdentity{SourceDomain: f.Source, BridgeVersion: 1, EpochCapacity: 3, EpochCount: 3, RootGlobalCount: 3, Root: f.Root}
	check := func(proof OutboxOpening, want bool) {
		t.Helper()
		g, err := VerifyOutboxOpening(f.StateRoot, h.Who, h.Code, r, proof)
		if (err == nil) != want || want && g != 4 {
			t.Fatal("unexpected opening", g, err)
		}
	}
	valid := OutboxOpening{account, header, tail}
	check(valid, true)
	check(OutboxOpening{account, header, ABIByteSlices(h.Paths[1])}, false)
	check(OutboxOpening{account, header, nil}, false)
	check(OutboxOpening{account, header, append(tail, header[0])}, false)
	r.EpochCount = 2
	r.RootGlobalCount = 2
	check(valid, false)
}
