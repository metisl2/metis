package txmanager_test

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
	. "github.com/metisl2/metis/txmanager"
)

const takeoverMode = "METIS_TEST_LOCAL_TAKEOVER"

type fileSigner struct {
	file, password string
	sender         common.Address
}

func (s fileSigner) KeyID() string { return signing.KeystoreID(s.sender) }

func (s fileSigner) SignTransaction(ctx context.Context, req SigningRequest) (*types.Transaction, error) {
	key, err := signing.OpenKeystore(s.file, s.password, s.sender)
	if err != nil {
		return nil, err
	}
	return (signing.Transaction{Key: key}).SignTransaction(ctx, req)
}

type interruptedSigner struct {
	Backend
	hash common.Hash
}

func (s *interruptedSigner) SignTransaction(ctx context.Context, req SigningRequest) (*types.Transaction, error) {
	signed, err := s.Backend.SignTransaction(ctx, req)
	if err != nil {
		return nil, err
	}
	s.hash = signed.Hash()
	return nil, errors.New("lost successful signing response")
}

func takeoverPolicy(context.Context, View, Intent, *types.Transaction) (*SpendingApproval, error) {
	return testApproval(), nil
}

func TestLocalKeystoreTakeover(t *testing.T) {
	if mode := os.Getenv(takeoverMode); mode != "" {
		runTakeoverCoordinator(t, mode)
		return
	}
	for _, boundary := range []string{"reserved", "signature", "signed", "broadcast"} {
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
	chain := &lostResponse{Chain: backend.Client().(Chain)}
	dir := filepath.Join(root, "journal")
	backend.Commit()
	waitForTxIndex(t, backend.Client())
	if err := Initialize(ctx, dir, domain, backend.Client().(Chain), View{genesis}); err != nil {
		t.Fatal(err)
	}
	m, err := Open(dir, domain, chain, nil)
	if err != nil {
		t.Fatal(err)
	}
	tx, _ := takeoverPayment(id)
	expected, err := types.SignTx(tx, types.LatestSignerForChainID(id), fixture)
	if err != nil {
		t.Fatal(err)
	}
	hash := expected.Hash()
	child := func(mode string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLocalKeystoreTakeover$")
		cmd.Env = append(os.Environ(), takeoverMode+"="+mode, "METIS_TEST_TAKEOVER_DIR="+root, "METIS_TEST_TAKEOVER_IPC="+socket, "METIS_TEST_TAKEOVER_SENDER="+sender.Hex())
		output, err := cmd.CombinedOutput()
		if strings.HasPrefix(mode, "exit-") {
			var status *exec.ExitError
			if errors.As(err, &status) && status.ExitCode() == boundaryExit {
				return
			}
			t.Fatalf("missed %s: %s: %v", mode, output, err)
		}
		if err != nil {
			t.Fatalf("takeover %s: %s: %v", mode, output, err)
		}
	}
	child("contend")
	if err = m.Close(); err != nil {
		t.Fatal(err)
	}
	child("exit-" + boundary)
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
	if _, err = oldKey.SignTransaction(ctx, SigningRequest{}); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old process could still sign", err)
	}
	child(boundary)
	backend.Commit()
	child("exit-included")
	m, err = Open(dir, domain, chain, nil)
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
	receipt, err := backend.Client().TransactionReceipt(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	fee := new(big.Int).Mul(receipt.EffectiveGasPrice, new(big.Int).SetUint64(receipt.GasUsed))
	snap, err := m.Snapshot(0, nil)
	if err != nil || snap.Counters.Inclusion != 1 || snap.Counters.CanonicalFeeWei.Cmp(fee) != 0 || snap.ReservedWei != "0" {
		t.Fatal("inclusion was lost or charged twice", snap, err)
	}
}

// Exit without Close so recovery must read the durable boundary from the WAL.
const boundaryExit = 77

type exitingWorker struct {
	Chain
	Backend
	mode string
}

func (w exitingWorker) SignTransaction(ctx context.Context, req SigningRequest) (*types.Transaction, error) {
	if w.mode == "exit-reserved" {
		os.Exit(boundaryExit)
	}
	tx, err := w.Backend.SignTransaction(ctx, req)
	if err == nil && w.mode == "exit-signature" {
		os.Exit(boundaryExit)
	}
	return tx, err
}

func (w exitingWorker) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	err := w.Chain.SendTransaction(ctx, tx)
	if err == nil && w.mode == "exit-broadcast" {
		os.Exit(boundaryExit)
	}
	return err
}

func takeoverPayment(id *big.Int) (*types.Transaction, Intent) {
	to := common.HexToAddress("0x2000")
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: id, Gas: newAccountTransferGas, GasFeeCap: big.NewInt(3 * params.GWei), GasTipCap: big.NewInt(params.GWei), To: &to, Value: big.NewInt(9)})
	intent := Intent{Purpose: "execute", Authorization: common.Hash{1}, ProtocolVersion: 1, Messages: []common.Hash{{3}}}
	return tx, intent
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
		m, err := Open(dir, domain, c, nil)
		if err == nil {
			_ = m.Close()
			t.Fatal("second process acquired active journal")
		}
		if !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EACCES) {
			t.Fatal("unexpected reason for rejection", err)
		}
		return
	}
	if strings.HasPrefix(mode, "exit-") {
		w := exitingWorker{c, fileSigner{filepath.Join(root, "old.json"), filepath.Join(root, "old.password"), domain.Sender}, mode}
		m, err := openSender(dir, domain, &lostResponse{Chain: w}, w, takeoverPolicy)
		if err != nil {
			t.Fatal(err)
		}
		if mode == "exit-included" {
			head, err := c.HeaderByNumber(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if next, err := m.Reconcile(ctx, View{head}); err != nil || next != 1 {
				t.Fatal(next, err)
			}
			os.Exit(boundaryExit)
		}
		m.BeforeBroadcast = func(context.Context, *types.Transaction) (View, error) {
			if mode == "exit-signed" {
				os.Exit(boundaryExit)
			}
			return View{genesis}, nil
		}
		tx, intent := takeoverPayment(id)
		_, err = m.Submit(ctx, View{genesis}, intent, tx, false)
		t.Fatal("missed exit boundary", mode, err)
	}
	replacement := fileSigner{filepath.Join(root, "new.json"), filepath.Join(root, "new.password"), domain.Sender}
	if _, err := signing.OpenKeystore(replacement.file, replacement.password, replacement.sender); err != nil {
		t.Fatal(err)
	}
	signing := &observedSigner{backend: replacement}
	m, err := openSender(dir, domain, c, signing, takeoverPolicy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	before, err := m.Record(0)
	if err != nil || len(before.Versions) != 1 {
		t.Fatal("missing existing nonce", err)
	}
	v := before.Versions[0]
	if v.SigningAttempts != 1 || (mode == "signature" || mode == "reserved") != (len(v.Raw) == 0) {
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
	if mode == "broadcast" {
		// The first process died after Geth accepted the payment. Automatic
		// takeover must not consume a retry while that hash remains pending.
		hash, e := m.Submit(ctx, view, before.Intent, &unsigned, false)
		if e != nil || hash != v.Hash {
			t.Fatal("lost pending payment", e)
		}
		pending, e := m.Record(0)
		if e != nil || pending.Versions[0].LastSeen.IsZero() || pending.Versions[0].Attempts != 1 || signing.calls != 0 {
			t.Fatal("repeated pending payment during takeover", e)
		}
		// An operator may still explicitly replay the stored bytes.
		op := Operation{Action: Replay, ExpectedHash: v.Hash, Apply: true, ID: "takeover-replay"}
		if _, e = m.Claim(op, before.Intent.Authorization); e != nil {
			t.Fatal(e)
		}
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
	if mode == "broadcast" || mode == "signed" {
		if signing.calls != 0 || !bytes.Equal(result.Raw, v.Raw) || result.Attempts != v.Attempts+1 {
			t.Fatal("existing signed transaction was not replayed")
		}
	} else if signing.calls != 1 || result.SigningAttempts != 2 || result.Attempts != 1 {
		t.Fatal("unknown request was not recovered once")
	}
	exposure := after.PendingExposure()
	var unknown uint64
	if mode == "signature" || mode == "reserved" {
		unknown = 1
	}
	if exposure.UnknownSignatures != unknown {
		t.Fatal("lost signing liability", exposure)
	}
}

func (s fileSigner) Address() common.Address { return s.sender }
