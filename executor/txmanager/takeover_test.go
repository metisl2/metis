package txmanager

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/signing/keystore"

	"github.com/metisl2/metis/executor/signer"
	"github.com/metisl2/metis/internal/signing"
)

const takeoverMode = "METIS_TEST_LOCAL_TAKEOVER"

type fileSigner struct {
	file, password string
	sender         common.Address
}

func (s fileSigner) KeyID() string { return signing.KeystoreID(s.sender) }

func (s fileSigner) SignTx(ctx context.Context, tx *types.Transaction, rules types.Signer) (*types.Transaction, error) {
	key, err := signing.OpenKeystore(s.file, s.password, s.sender)
	if err != nil {
		return nil, err
	}
	return (signer.Transaction{Key: key}).SignTx(ctx, tx, rules)
}

type interruptedSigner struct {
	Backend
	hash common.Hash
}

func (s *interruptedSigner) SignTx(ctx context.Context, tx *types.Transaction, rules types.Signer) (*types.Transaction, error) {
	signed, err := s.Backend.SignTx(ctx, tx, rules)
	if err != nil {
		return nil, err
	}
	s.hash = signed.Hash()
	return nil, errors.New("lost successful signing response")
}

func takeoverPolicy(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
	return nil, nil
}

func TestLocalKeystoreTakeover(t *testing.T) {
	if mode := os.Getenv(takeoverMode); mode != "" {
		runTakeoverCoordinator(t, mode)
		return
	}
	for _, boundary := range []string{"broadcast", "signature"} {
		t.Run(boundary, func(t *testing.T) { localTakeover(t, boundary) })
	}
}

func localTakeover(t *testing.T, boundary string) {
	ctx := t.Context()
	root := t.TempDir()
	fixture, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sender := crypto.PubkeyToAddress(fixture.PublicKey)
	oldKey := fileSigner{filepath.Join(root, "old.json"), filepath.Join(root, "old.password"), sender}
	if err := os.WriteFile(oldKey.password, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := keystore.Save(oldKey.file, fixture, []byte("old"), keystore.LightKDFParams()); err != nil {
		t.Fatal(err)
	}
	// Keep the unix socket path short under long platform temporary paths.
	sockDir, err := os.MkdirTemp("", "m7")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	socket := filepath.Join(sockDir, "ipc")
	backend := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}}, func(n *node.Config, _ *ethconfig.Config) { n.IPCPath = socket })
	t.Cleanup(func() { _ = backend.Close() })
	genesis, err := backend.Client().HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := backend.Client().ChainID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	domain := Domain{Genesis: genesis.Hash(), ChainID: id, Sender: sender, AllowReorg: true}
	chain := &lostResponse{Chain: backend.Client().(Chain), lose: true}
	lost := &interruptedSigner{Backend: oldKey}
	var signing Backend = oldKey
	if boundary == "signature" {
		signing = lost
	}
	dir := filepath.Join(root, "journal")
	m, err := Open(dir, domain, chain, signing, takeoverPolicy)
	if err != nil {
		t.Fatal(err)
	}
	to := common.HexToAddress("0x2000")
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: id, Gas: params.TxGas, GasFeeCap: big.NewInt(3 * params.GWei), GasTipCap: big.NewInt(params.GWei), To: &to, Value: big.NewInt(9)})
	intent := Intent{Purpose: "execute", Authorization: common.Hash{1}, Profile: common.Hash{2}, Messages: []common.Hash{{3}}}
	hash, err := m.Submit(ctx, View{genesis}, intent, tx, false)
	if err == nil {
		t.Fatal("lost response was not observed")
	}
	if boundary == "signature" {
		hash = lost.hash
	}
	if hash == (common.Hash{}) {
		t.Fatal("original signer did not produce a transaction")
	}

	child := func(mode string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLocalKeystoreTakeover$")
		cmd.Env = append(os.Environ(), takeoverMode+"="+mode, "METIS_TEST_TAKEOVER_DIR="+root, "METIS_TEST_TAKEOVER_IPC="+socket, "METIS_TEST_TAKEOVER_SENDER="+sender.Hex())
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("takeover %s: %s: %v", mode, output, err)
		}
	}
	child("contend")
	recovered, err := keystore.Load(oldKey.file, []byte("old"))
	if err != nil {
		t.Fatal(err)
	}
	if err := keystore.Save(filepath.Join(root, "new.json"), recovered, []byte("new"), keystore.LightKDFParams()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "new.password"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(oldKey.file); err != nil {
		t.Fatal(err)
	}
	if _, err = oldKey.SignTx(ctx, tx, types.LatestSignerForChainID(id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old process could still sign", err)
	}
	if err = m.Close(); err != nil {
		t.Fatal(err)
	}
	child(boundary)
	backend.Commit()
	m, err = Open(dir, domain, chain, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	head, err := backend.Client().HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next, err := m.Reconcile(ctx, View{head}); err != nil || next != 1 {
		t.Fatal("unexpected reconciled nonce", next, err)
	}
	r, err := m.Record(0)
	if err != nil || len(r.Versions) != 1 || r.Included == nil || r.Included.Hash != hash || r.Included.Status != types.ReceiptStatusSuccessful {
		t.Fatal("takeover changed payment", r, err)
	}
}

func runTakeoverCoordinator(t *testing.T, mode string) {
	ctx := t.Context()
	root := os.Getenv("METIS_TEST_TAKEOVER_DIR")
	c, err := ethclient.DialContext(ctx, os.Getenv("METIS_TEST_TAKEOVER_IPC"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	genesis, err := c.HeaderByNumber(ctx, big.NewInt(0))
	if err != nil {
		t.Fatal(err)
	}
	id, err := c.ChainID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	domain := Domain{Genesis: genesis.Hash(), ChainID: id, AllowReorg: true, Sender: common.HexToAddress(os.Getenv("METIS_TEST_TAKEOVER_SENDER"))}
	dir := filepath.Join(root, "journal")
	if mode == "contend" {
		m, err := Open(dir, domain, c, nil, nil)
		if err == nil {
			_ = m.Close()
			t.Fatal("second process acquired active journal")
		}
		if !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EACCES) {
			t.Fatal("unexpected reason for rejection", err)
		}
		return
	}
	replacement := fileSigner{filepath.Join(root, "new.json"), filepath.Join(root, "new.password"), domain.Sender}
	if _, err := signing.OpenKeystore(replacement.file, replacement.password, replacement.sender); err != nil {
		t.Fatal(err)
	}
	signing := &observedSigner{backend: replacement}
	m, err := Open(dir, domain, c, signing, takeoverPolicy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	before, err := m.Record(0)
	if err != nil || len(before.Versions) != 1 {
		t.Fatal("missing existing nonce", err)
	}
	v := before.Versions[0]
	if v.SigningAttempts != 1 || (mode == "signature") != (len(v.Raw) == 0) {
		t.Fatal("invalid signing boundary", v)
	}
	var unsigned types.Transaction
	if err = unsigned.UnmarshalBinary(v.Unsigned); err != nil {
		t.Fatal(err)
	}
	view := View{genesis}
	if next, err := m.Reconcile(ctx, view); err != nil || next != unsigned.Nonce() {
		t.Fatal("unexpected nonce before takeover", next, err)
	}
	hash, err := m.Submit(ctx, view, before.Intent, &unsigned, false)
	if err != nil && (mode != "broadcast" || hash != v.Hash || err.Error() != txpool.ErrAlreadyKnown.Error()) {
		t.Fatal(err)
	}
	after, err := m.Record(0)
	if err != nil || after.ID != before.ID || len(after.Versions) != 1 || after.Versions[0].Digest != v.Digest || after.Versions[0].Hash != hash {
		t.Fatal("changed intent or signing request", err)
	}
	result := after.Versions[0]
	if mode == "broadcast" {
		if signing.calls != 0 || !bytes.Equal(result.Raw, v.Raw) || result.Attempts != 2 {
			t.Fatal("existing signed transaction was not replayed")
		}
	} else if signing.calls != 1 || result.SigningAttempts != 2 || result.Attempts != 1 {
		t.Fatal("unknown request was not recovered once")
	}
	exposure := after.PendingExposure()
	var unknown uint64
	if mode == "signature" {
		unknown = 1
	}
	if exposure.UnknownSignatures != unknown {
		t.Fatal("lost signing liability", exposure)
	}
}
