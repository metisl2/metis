// Package bridgeclient constructs bridge proofs using static data and an independently selected root.
package bridgeclient

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/protocol/bridge"
)

type Proof struct {
	StartNonce      uint64 `json:",string"`
	Identity        bridge.RootIdentity
	Evidence        common.Hash
	Envelopes       []hexutil.Bytes
	MessageIDs, Aux []common.Hash
}

// BuildRange checks the RootRef, domain, extent, canonical envelopes and membership.
// The caller chooses the authorized source domain, exact RootRef and resource budget.
func BuildRange(ctx context.Context, client *http.Client, origin *url.URL, domain bridge.SourceDomain, ref common.Hash, nonce, width uint64, maxEnvelopeBytes int64) (Proof, error) {
	if maxEnvelopeBytes <= 0 {
		return Proof{}, errEnvelopeBudget
	}
	p, err := readRoot(ctx, client, origin, domain, ref, common.Hash{}, nonce, width)
	if err != nil {
		return p, err
	}
	return openEnvelopes(ctx, client, origin, domain, p, nonce, width, &maxEnvelopeBytes)
}

var errRootCoverage = errors.New("range or source differs from RootIdentity")
var errCatalogRoot = errors.New("entry belongs to another root")
var errEnvelopeBudget = errors.New("envelope budget exhausted")

func readRoot(ctx context.Context, client *http.Client, origin *url.URL, domain bridge.SourceDomain, ref, expectedRoot common.Hash, nonce, width uint64) (Proof, error) {
	var p Proof
	if width == 0 {
		return p, errors.New("invalid proof extent")
	}

	raw, err := readObject(ctx, client, origin, "v1/rootrefs/"+ref.Hex()+".bin", 96)
	if err != nil {
		return p, err
	}
	tag := crypto.Keccak256([]byte("METIS_ROOT_REF_V1"))
	var format common.Hash
	binary.BigEndian.PutUint32(format[28:], uint32(imt.TileFormatV1))
	if len(raw) != 96 || crypto.Keccak256Hash(tag, crypto.Keccak256(raw)) != ref || common.Hash(raw[32:64]) != format {
		return p, errors.New("invalid static RootRef")
	}
	rootID := common.Hash(raw[:32])
	if expectedRoot != (common.Hash{}) && rootID != expectedRoot {
		return p, errCatalogRoot
	}
	p.Evidence = common.Hash(raw[64:])
	raw, err = readObject(ctx, client, origin, "v1/roots/"+rootID.Hex()+"/root.bin", 288)
	if err != nil {
		return p, err
	}
	r, err := bridge.DecodeRootIdentity(raw)
	if err != nil {
		return p, err
	}
	id, err := r.ID()
	if err != nil {
		return p, err
	}
	source, err := domain.Hash()
	if err != nil {
		return p, err
	}
	if id != rootID || r.SourceDomain != source || r.OutboxInstanceId != domain.OutboxInstanceId || domain.BridgeVersion != r.BridgeVersion || nonce < r.EpochStartNonce || nonce >= r.RootGlobalCount || width > r.RootGlobalCount-nonce {
		return p, errRootCoverage
	}
	p.StartNonce, p.Identity = nonce, r
	return p, nil
}

func openEnvelopes(ctx context.Context, client *http.Client, origin *url.URL, domain bridge.SourceDomain, p Proof, nonce, width uint64, remaining *int64) (Proof, error) {
	r := p.Identity
	start := nonce - r.EpochStartNonce
	tree := imt.TreeID(r)
	var leaves []common.Hash
	for i := range width {
		var raw hexutil.Bytes
		if i < uint64(len(p.Envelopes)) {
			raw = p.Envelopes[i]
		} else {
			if *remaining <= 0 {
				return p, errEnvelopeBudget
			}
			key := fmt.Sprintf("v1/trees/%s/epochs/%d/messages/%d", tree, r.Epoch, start+i)
			var err error
			raw, err = readObject(ctx, client, origin, key, *remaining)
			*remaining -= int64(len(raw))
			if err != nil {
				return p, err
			}
		}
		env, c, err := bridge.DecodeAppended(domain, raw)
		if err != nil {
			return p, err
		}
		if env.SourceNonce != nonce+i {
			return p, errors.New("unexpected Envelope nonce")
		}
		if i == uint64(len(p.Envelopes)) {
			p.Envelopes = append(p.Envelopes, raw)
		}
		p.MessageIDs = append(p.MessageIDs, c.MessageID)
		leaves = append(leaves, c.Leaf)
	}
	aux, err := imt.StaticProof(ctx, client, origin, imt.TileSpace{TileFormatVersion: imt.TileFormatV1, Tree: tree, Epoch: r.Epoch}, r.Root, common.Hash{}, r.EpochCount, start, leaves)
	if err != nil {
		return p, err
	}
	p.Aux = aux
	return p, nil
}

func readObject(ctx context.Context, client *http.Client, origin *url.URL, key string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.JoinPath(key).String(), nil) // #nosec G125 -- Callers build keys from fixed segments, hashes and numeric coordinates.
	if err != nil {
		return nil, err
	}
	r, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Body.Close() }()
	if r.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("static object %s: HTTP %d", key, r.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit))
	if err != nil {
		return raw, err
	}
	if int64(len(raw)) == limit {
		var extra [1]byte
		if n, err := io.ReadFull(r.Body, extra[:]); n != 0 || err != io.EOF {
			return raw, errors.New("static object exceeds budget")
		}
	}
	return raw, nil
}
