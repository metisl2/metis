package txmanager_test

import (
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/txmanager"
)

func TestReplacementPools(t *testing.T) {
	for _, kind := range []string{"dynamic", "blob"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			sender := crypto.PubkeyToAddress(key.PublicKey)
			backend := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}})
			defer func() { _ = backend.Close() }()
			backend.Commit()
			c := backend.Client()
			chain, err := c.ChainID(ctx)
			if err != nil {
				t.Fatal(err)
			}
			to := common.Address{3}
			first := txmanager.Quote{Tip: big.NewInt(params.GWei), Fee: big.NewInt(3 * params.GWei)}
			limits := txmanager.Quote{Tip: big.NewInt(10 * params.GWei), Fee: big.NewInt(10 * params.GWei)}
			var sidecar *types.BlobTxSidecar
			var blobBase *big.Int
			if kind == "blob" {
				var b kzg4844.Blob
				commitment, e := kzg4844.BlobToCommitment(&b)
				if e != nil {
					t.Fatal(e)
				}
				proofs, e := kzg4844.ComputeCellProofs(&b)
				if e != nil {
					t.Fatal(e)
				}
				sidecar = types.NewBlobTxSidecar(types.BlobSidecarVersion1, []kzg4844.Blob{b}, []kzg4844.Commitment{commitment}, proofs[:])
				first.Blob = big.NewInt(params.GWei)
				limits.Blob = big.NewInt(10 * params.GWei)
				blobBase = big.NewInt(1)
			}
			sign := func(q txmanager.Quote) *types.Transaction {
				tx := types.NewTx(&types.DynamicFeeTx{ChainID: chain, To: &to, Gas: 50000, GasTipCap: q.Tip, GasFeeCap: q.Fee})
				if sidecar != nil {
					tx = types.NewTx(&types.BlobTx{ChainID: uint256.MustFromBig(chain), To: to, Gas: 50000, GasTipCap: uint256.MustFromBig(q.Tip), GasFeeCap: uint256.MustFromBig(q.Fee), BlobFeeCap: uint256.MustFromBig(q.Blob), BlobHashes: sidecar.BlobHashes(), Sidecar: sidecar})
				}
				signed, e := types.SignTx(tx, types.LatestSignerForChainID(chain), key)
				if e != nil {
					t.Fatal(e)
				}
				return signed
			}
			old := sign(first)
			if err := c.SendTransaction(ctx, old); err != nil {
				t.Fatal("first", err)
			}
			q, err := txmanager.MarketQuote(big.NewInt(params.GWei), first.Tip, blobBase, limits, old, 0)
			if err != nil {
				t.Fatal(err)
			}
			low := q
			if sidecar != nil {
				low.Blob = new(big.Int).Sub(q.Blob, big.NewInt(1))
			} else {
				low.Tip = new(big.Int).Sub(q.Tip, big.NewInt(1))
			}
			if err := c.SendTransaction(ctx, sign(low)); err == nil || !strings.Contains(err.Error(), "underpriced") {
				t.Fatal("underpriced", err)
			}
			winner := sign(q)
			if err := c.SendTransaction(ctx, winner); err != nil {
				t.Fatal("valid bump", err)
			}
			backend.Commit()
			if r, e := c.TransactionReceipt(ctx, winner.Hash()); e != nil || r.Status != 1 {
				t.Fatal("missing winner", e)
			}
		})
	}
}
