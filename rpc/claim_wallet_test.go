package rpc_test

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/metisl2/metis/genesis"
	metisnode "github.com/metisl2/metis/node"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txpool"
)

// Expose the installed archive to an isolated wallet fork at the signed Earn transaction.
func TestArchivedFeeClaimWallet(t *testing.T) {
	work := os.Getenv("METIS_BRIDGE_RUN")
	if work == "" {
		t.Skip("requires a Generic bridge archive with a fee accrual")
	}
	runArchiveCheck(t, work, "node", "tools/bridge/claim-wallet-check.mjs")
}

func TestArchivedRefundWallet(t *testing.T) {
	work := os.Getenv("METIS_BRIDGE_RUN")
	if work == "" {
		t.Skip("requires an asset archive and its Ethereum archive RPC")
	}
	runArchiveCheck(t, work, "node", "tools/bridge/refund-wallet-check.mjs")
}

func TestArchivedMETISSolvency(t *testing.T) {
	work := os.Getenv("METIS_BRIDGE_RUN")
	if work == "" || os.Getenv("METIS_SOLVENCY_ARCHIVE") == "" {
		t.Skip("requires a funded METIS archive and its authenticated snapshots")
	}
	runArchiveCheck(t, work, "node", "tools/bridge/metis-solvency-check.mjs")
}

func TestArchivedProofDuringBudgetPause(t *testing.T) {
	work := os.Getenv("METIS_BRIDGE_RUN")
	if work == "" {
		t.Skip("requires a published Generic archive and its Ethereum archive RPC")
	}
	runArchiveCheck(t, work, "bash", "tools/executor/proof-without-budget.sh")
}

func runArchiveCheck(t *testing.T, work, program, script string) {
	t.Helper()
	artifacts := os.Getenv("METIS_BRIDGE_ARTIFACTS")
	if artifacts == "" {
		artifacts = "../contracts/out"
	}
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), artifacts)
	if err != nil {
		t.Fatal(err)
	}
	node, err := metisnode.OpenNode(filepath.Join(work, "independent"), image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = node.Close() }()
	pool, err := txpool.New(node.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	rpc, err := metisrpc.NewServer(node.InstalledView, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.Stop()
	server := httptest.NewServer(rpc)
	defer server.Close()
	cmd := exec.CommandContext(t.Context(), program, script, work, server.URL)
	cmd.Dir = ".."
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
}
