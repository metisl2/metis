package signer

import (
	"context"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/smithy-go"

	"github.com/metisl2/metis/internal/signing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/signing/keystore"

	"github.com/metisl2/metis/executor/txmanager"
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
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: chain, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(2_000_000_000), Gas: 21000, To: &to, Value: big.NewInt(9)})
	genesis, err := client.HeaderByNumber(ctx, big.NewInt(0))
	if err != nil {
		t.Fatal(err)
	}
	m, err := txmanager.Open(t.TempDir(), txmanager.Domain{Genesis: genesis.Hash(), ChainID: chain, Sender: addr}, client.(txmanager.Chain), worker, func(_ context.Context, _ txmanager.View, _ txmanager.Intent, requested *types.Transaction) (*txmanager.SpendingApproval, error) {
		if requested.Hash() != tx.Hash() {
			return nil, errors.New("unexpected test transaction")
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	intent := txmanager.Intent{Purpose: "test-transfer", Profile: common.HexToHash("0x1"), Authorization: common.HexToHash("0x2"), Messages: []common.Hash{common.HexToHash("0x3")}}
	hash, err := m.Submit(ctx, txmanager.View{Block: genesis}, intent, tx, false)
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
	included(t, address, Transaction{Key: key})
}

func TestRustackKMS(t *testing.T) {
	endpoint := os.Getenv("METIS_RUSTACK_KMS")
	if endpoint == "" {
		t.Skip("run bash tools/executor/kms.sh")
	}
	ctx := t.Context()
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
	t.Setenv("AWS_ENDPOINT_URL_KMS", endpoint)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	if err != nil {
		t.Fatal(err)
	}
	client := kms.NewFromConfig(cfg)
	created, err := client.CreateKey(ctx, &kms.CreateKeyInput{KeySpec: kmstypes.KeySpecEccSecgP256k1, KeyUsage: kmstypes.KeyUsageTypeSignVerify})
	if err != nil {
		t.Fatal(err)
	}
	arn := aws.ToString(created.KeyMetadata.Arn)
	out, err := client.GetPublicKey(ctx, &kms.GetPublicKeyInput{KeyId: &arn})
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.UnmarshalPubkey(out.PublicKey[len(out.PublicKey)-65:])
	if err != nil {
		t.Fatal(err)
	}
	addr := crypto.PubkeyToAddress(*key)
	if _, err := signing.OpenKMS(ctx, arn, common.Address{}); err == nil || err.Error() != "KMS public key does not match configured sender" {
		t.Fatalf("expected sender mismatch, got %v", err)
	}
	k, err := signing.OpenKMS(ctx, arn, addr)
	if err != nil {
		t.Fatal(err)
	}
	included(t, addr, Transaction{Key: k})

	if _, err = client.DisableKey(ctx, &kms.DisableKeyInput{KeyId: &arn}); err != nil {
		t.Fatal(err)
	}
	_, err = k.SignDigest(ctx, signing.Secp256k1, common.Hash{})
	var denied smithy.APIError
	if !errors.As(err, &denied) || (denied.ErrorCode() != "DisabledException" && denied.ErrorCode() != "KMSInvalidStateException") {
		t.Fatalf("expected disabled KMS key, got %v", err)
	}
}
