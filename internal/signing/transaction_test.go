package signing_test

import (
	"context"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/smithy-go"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/internal/testrustack"
	"github.com/metisl2/metis/txmanager"
)

func included(t *testing.T, addr common.Address, worker txmanager.Backend) {
	t.Helper()
	backend := simulated.NewBackend(types.GenesisAlloc{addr: {Balance: new(big.Int).SetUint64(1_000_000_000_000_000_000)}})
	defer func() {
		if err := backend.Close(); err != nil {
			t.Error(err)
		}
	}()
	ctx := t.Context()
	client := backend.Client()
	chain, err := client.ChainID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	to := common.HexToAddress("0x2000")
	value := big.NewInt(9)
	gas, err := client.EstimateGas(ctx, ethereum.CallMsg{From: addr, To: &to, Value: value})
	if err != nil {
		t.Fatal(err)
	}
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: chain, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(2_000_000_000), Gas: gas, To: &to, Value: value})
	genesis, err := client.HeaderByNumber(ctx, big.NewInt(0))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := txmanager.Initialize(ctx, dir, txmanager.Domain{Genesis: genesis.Hash(), ChainID: chain, Sender: addr}, client.(txmanager.Chain), txmanager.View{Block: genesis}); err != nil {
		t.Fatal(err)
	}
	m, err := txmanager.Open(dir, txmanager.Domain{Genesis: genesis.Hash(), ChainID: chain, Sender: addr}, testChain{client.(txmanager.Chain)}, worker)
	authorize := func(_ context.Context, _ txmanager.View, _ txmanager.Intent, requested *types.Transaction) (*txmanager.SpendingApproval, error) {
		if requested.Hash() != tx.Hash() {
			return nil, errors.New("unexpected test transaction")
		}
		return transferApproval(genesis.Hash(), time.Now().Add(time.Hour)), nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	intent := txmanager.Intent{Purpose: "test-transfer", ProtocolVersion: 1, Authorization: common.HexToHash("0x2"), Messages: []common.Hash{common.HexToHash("0x3")}}
	hash, err := (txmanager.Submission{Manager: m, Authorize: authorize}).Submit(ctx, txmanager.View{Block: genesis}, intent, tx, false)
	if err != nil {
		t.Fatal(err)
	}
	block, err := client.BlockByHash(ctx, backend.Commit())
	if err != nil || len(block.Transactions()) != 1 || block.Transactions()[0].Hash() != hash {
		t.Fatal("missing included signature", err)
	}
	if next, err := m.Reconcile(ctx, txmanager.View{Block: block.Header()}); err != nil || next != 1 {
		t.Fatal(next, err)
	}
	r, err := m.Record(0)
	if err != nil || !r.Versions[0].BroadcastAccepted || r.Versions[0].KeyID != worker.KeyID() || r.Included.Hash != hash {
		t.Fatal("missing durable signer/receipt", err)
	}
	from, err := types.Sender(types.LatestSignerForChainID(chain), block.Transactions()[0])
	if err != nil || from != addr {
		t.Fatal("unexpected Ethereum sender", from, err)
	}
	b, err := client.BalanceAt(ctx, to, block.Number())
	if err != nil || b.Cmp(tx.Value()) != 0 {
		t.Fatalf("recipient balance %v: %v", b, err)
	}
}

func transferApproval(parent common.Hash, expires time.Time) *txmanager.SpendingApproval {
	return &txmanager.SpendingApproval{
		Expires: expires, Balance: big.NewInt(params.Ether), Daily: big.NewInt(params.Ether),
		Cumulative: big.NewInt(params.Ether), MinimumBalance: new(big.Int),
		DA: &txmanager.DAQuote{Parent: parent, ExecutionTime: 1, ProtocolVersion: 1, EstimateWei: new(big.Int), ReserveWei: new(big.Int), EstimatedNetworkFeeWei: new(big.Int)},
	}
}

func TestLocalKeystore(t *testing.T) {
	fixture, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	passwordFile, file := filepath.Join(dir, "password"), filepath.Join(dir, "key.json")
	if err := os.WriteFile(passwordFile, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := keystore.Save(file, fixture, []byte("test"), keystore.LightKDFParams()); err != nil {
		t.Fatal(err)
	}
	address := crypto.PubkeyToAddress(fixture.PublicKey)
	if _, err := signing.OpenKeystore(file, passwordFile, common.Address{}); err == nil {
		t.Fatal("accepted wrong sender")
	}
	key, err := signing.OpenKeystore(file, passwordFile, address)
	if err != nil {
		t.Fatal(err)
	}
	included(t, address, signing.Transaction{Key: key})
}

func TestRustackKMS(t *testing.T) {
	testrustack.Configure(t)
	ctx := t.Context()
	client := testrustack.KMS(t, testrustack.Region)
	arn, addr := testrustack.CreateEthereumKey(t, client)
	if _, err := signing.OpenKMS(ctx, arn, common.Address{}); err == nil || err.Error() != "KMS public key does not match configured sender" {
		t.Fatalf("expected sender mismatch, got %v", err)
	}
	k, err := signing.OpenKMS(ctx, arn, addr)
	if err != nil {
		t.Fatal(err)
	}
	included(t, addr, signing.Transaction{Key: k})

	if _, err = client.DisableKey(ctx, &kms.DisableKeyInput{KeyId: &arn}); err != nil {
		t.Fatal(err)
	}
	_, err = k.SignDigest(ctx, signing.Secp256k1, common.Hash{})
	var denied smithy.APIError
	if !errors.As(err, &denied) || (denied.ErrorCode() != "DisabledException" && denied.ErrorCode() != "KMSInvalidStateException") {
		t.Fatalf("expected disabled KMS key, got %v", err)
	}
}

type testChain struct{ txmanager.Chain }

func (testChain) DACharge(context.Context, common.Hash, common.Hash, *big.Int) (*big.Int, error) {
	return new(big.Int), nil
}

func TestRustackKMSBlob(t *testing.T) {
	testrustack.Configure(t)
	arn, address := testrustack.CreateEthereumKey(t, testrustack.KMS(t, testrustack.Region))
	key := signing.WorkingKey{KMSKeyARN: arn, Sender: address}
	includedBlob(t, key)
}

func includedBlob(t *testing.T, key txmanager.Backend) {
	t.Helper()
	ctx := t.Context()
	address := key.Address()
	node := simulated.NewBackend(types.GenesisAlloc{address: {Balance: big.NewInt(params.Ether), Nonce: 4}})
	defer func() { _ = node.Close() }()
	client := node.Client()
	genesis, err := client.HeaderByNumber(ctx, big.NewInt(0))
	if err != nil {
		t.Fatal(err)
	}
	node.Commit()
	chainID, err := client.ChainID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var blob kzg4844.Blob
	commitment, err := kzg4844.BlobToCommitment(&blob)
	if err != nil {
		t.Fatal(err)
	}
	proofs, err := kzg4844.ComputeCellProofs(&blob)
	if err != nil {
		t.Fatal(err)
	}
	sidecar := types.NewBlobTxSidecar(types.BlobSidecarVersion1, []kzg4844.Blob{blob}, []kzg4844.Commitment{commitment}, proofs[:])
	tx := types.NewTx(&types.BlobTx{
		ChainID: uint256.MustFromBig(chainID), Nonce: 4, To: common.Address{4}, Gas: 50000,
		BlobHashes: sidecar.BlobHashes(), Sidecar: sidecar, BlobFeeCap: uint256.NewInt(params.GWei),
		GasTipCap: uint256.NewInt(params.GWei), GasFeeCap: uint256.NewInt(3 * params.GWei),
	})
	rules := types.LatestSignerForChainID(tx.ChainId())
	req := txmanager.SigningRequest{Domain: txmanager.Domain{Sender: address, ChainID: tx.ChainId(), Genesis: genesis.Hash()}, IntentID: common.Hash{3}, Nonce: 4, Version: 1, KeyID: key.KeyID(), Digest: rules.Hash(tx), Unsigned: tx}
	signed, err := key.SignTransaction(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got, e := types.Sender(rules, signed); e != nil || got != address || signed.Type() != 3 {
		t.Fatal(got, e)
	}
	if err = client.SendTransaction(ctx, signed); err != nil {
		t.Fatal(err)
	}
	block := node.Commit()
	receipt, err := client.TransactionReceipt(ctx, signed.Hash())
	if err != nil || receipt.BlockHash != block || receipt.Status != types.ReceiptStatusSuccessful || receipt.BlobGasUsed != params.BlobTxBlobGasPerBlob {
		t.Fatal("signed blob was not included", receipt, err)
	}
	req.Digest[1] ^= 1
	if _, err = key.SignTransaction(ctx, req); err == nil {
		t.Fatal("changed digest accepted")
	}
}
