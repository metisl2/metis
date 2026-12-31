package l1sync

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/metisl2/metis/internal/publication"

	"github.com/metisl2/metis/internal/settlementview"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
)

// TestProxyUpgradeHistory runs after the bridge ceremony has finalized its
// ProxyAdmin transactions. The archive EL supplies untrusted proof nodes.
// Both execution roots must authenticate under the original Genesis authority.
func TestProxyUpgradeHistory(t *testing.T) {
	work := os.Getenv("METIS_PROXY_UPGRADE_DIR")
	if work == "" {
		t.Skip("requires the live bridge upgrade ceremony")
	}
	ctx := t.Context()
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(work, "route.json")
	r, err := publication.ReadRoute(path, image)
	if err != nil {
		t.Fatal(err)
	}
	primary, archive, err := l1source.ReadReferences(filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	el, err := archive.OpenExecution(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer el.Close()
	first, err := jsonfile.Read[struct {
		Height                      uint64
		AcceptedID, ProofConfigHash common.Hash
	}](filepath.Join(work, "first.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(work, "accepted-finality")
	files, err := filepath.Glob(filepath.Join(dir, first.AcceptedID.Hex()+".*.evidence.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected first Accepted opening, got %v: %v", files, err)
	}
	cp := common.HexToHash(strings.Split(filepath.Base(files[0]), ".")[1])
	index, err := publication.ReadNativeOpening(dir, first.AcceptedID, cp)
	if err != nil {
		t.Fatal(err)
	}
	auth := image.SourceAuthority()
	before, record, err := index.VerifyTarget(auth, r)
	if err != nil || record.H != first.Height || record.ProofConfigHash != first.ProofConfigHash {
		t.Fatal("original Accepted evidence", record, err)
	}
	// Pin the same signed observation the bridge applied after upgrading Hub.
	// A later light-client update may still be below the quorum threshold.
	observations, err := filepath.Glob(filepath.Join(work, "observations", "*.history.json"))
	if err != nil || len(observations) == 0 {
		t.Fatal("missing applied L1 history", err)
	}
	history, err := jsonfile.Read[l1source.History](observations[len(observations)-1])
	if err != nil {
		t.Fatal(err)
	}
	after, err := l1source.Authenticate(auth, history.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	if err = primary.Confirm(ctx, after); err != nil {
		t.Fatal(err)
	}
	hub, _, _, _ := image.HubProfile()
	dispatcher, _ := image.RefundDispatchers()
	for name, address := range map[string]common.Address{
		"Settlement": r.Address, "HistoryRegistry": r.Registry, "Dispatcher": dispatcher.Account, "Hub": hub.Account,
	} {
		upgrade, err := jsonfile.Read[struct {
			Address, Previous, Next common.Address
			Block                   common.Hash
			Number                  uint64
		}](filepath.Join(work, "upgrade-"+name+".json"))
		if err != nil || upgrade.Address != address || upgrade.Previous == upgrade.Next ||
			upgrade.Number <= before.Number || upgrade.Number > after.Number {
			t.Fatalf("%s upgrade outside authenticated interval %d..%d: %+v %v", name, before.Number, after.Number, upgrade, err)
		}
		header, err := l1source.ExecutionHeader(ctx, el, upgrade.Number)
		if err != nil || header.Hash() != upgrade.Block {
			t.Fatal("upgrade block is not canonical", name, err)
		}
	}
	// Reopen the same record and registration at both finalized states.
	// Neither proof requests an implementation slot or implementation account.
	key := checkpoint.RegistrationSlot(cp)
	out, err := os.MkdirTemp(work, "proxy-upgrade.*")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("proof archive %s", out)
	root, err := os.OpenRoot(out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	save := func(name string, proof any) {
		t.Helper()
		data, err := json.Marshal(proof)
		if err != nil {
			t.Fatal(err)
		}
		if err := root.WriteFile(name, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []l1source.Anchor{before, after} {
		proxy, err := r.Proof(ctx, el, a.Execution, checkpoint.AcceptedProofSlots(record.H))
		if err != nil {
			t.Fatal(err)
		}
		got, id, err := checkpoint.VerifyAcceptedAt(a.State, r.AcceptedRoute, record.H, proxy)
		if err != nil || got != record || id != first.AcceptedID {
			t.Fatal("changed historical Accepted", got, id, err)
		}
		reg, err := publication.RegistryProof(ctx, el.Client(), a.Execution, r.RegistryRoute, key)
		if err != nil {
			t.Fatal(err)
		}
		if v, err := r.CheckpointVersion(a.State, cp, reg); err != nil || v != index.Registration.HistoryVersion {
			t.Fatal("lost historical registration", err)
		}
		save(a.Execution.Hex()+".json", struct {
			Proxy    checkpoint.AccountOpening
			Registry checkpoint.RegistryOpening
		}{proxy, reg})
		t.Logf("L1 %d %s root %s Accepted %s P %s", a.Number, a.Execution, a.State, id, got.ProofConfigHash)
		index.Registry = reg
	}
	index.Finality = history.Evidence
	// The new finality proof opens the old checkpoint registration. Fetch a
	// fresh opening at that checkpoint's historical execution header as well.
	version, err := r.CheckpointVersion(after.State, cp, index.Registry)
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := r.Anchor(index.Registration, cp, version, checkpoint.ApprovedRules(auth))
	if err != nil {
		t.Fatal(err)
	}
	old, err := anchor.Verify(index.Target.History)
	if err != nil {
		t.Fatal(err)
	}
	index.Target.Proxy, err = r.Proof(ctx, el, old.Hash(), checkpoint.AcceptedProofSlots(record.H))
	if err != nil {
		t.Fatal(err)
	}
	changed := record
	changed.ProofConfigHash[0] ^= 1
	if err := changed.CheckID(r.AcceptedRoute, first.AcceptedID); err == nil {
		t.Fatal("accepted substituted proof configuration")
	}
	for name, change := range map[string]func(*publication.Route){
		"settlement address": func(v *publication.Route) { v.Address = r.Registry },
		"settlement code":    func(v *publication.Route) { v.ProxyCodeHash[0] ^= 1 },
		"network":            func(v *publication.Route) { v.Network[0] ^= 1 },
		"instance":           func(v *publication.Route) { v.Instance[0] ^= 1 },
		"registry address":   func(v *publication.Route) { v.Registry = r.Address },
		"registry code":      func(v *publication.Route) { v.RegistryCodeHash[0] ^= 1 },
		"history instance":   func(v *publication.Route) { v.HistoryInstance[0] ^= 1 },
	} {
		bad := r
		change(&bad)
		if _, _, err := index.VerifyTarget(auth, bad); err == nil {
			t.Fatal("accepted wrong", name)
		}
	}
	save(cp.Hex()+".registry.json", publication.RegistryEvidence{Finality: index.Finality, Registry: index.Registry})
	save(cp.Hex()+".registration.json", index.Registration)
	save(first.AcceptedID.Hex()+"."+cp.Hex()+".evidence.json", index.Target)

	// Start with no settlement cache. Only the post-upgrade registration
	// and the pre-upgrade execution proof are available to this node.
	data := t.TempDir()
	if err = image.Install(data); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNode(data, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	if err = n.ReplayDirectory(ctx, filepath.Join(work, "history"), record.H, nil); err != nil {
		t.Fatal(err)
	}
	s, err := Open(data, path, out, image, n, nil, func() (*node.History, func()) { return n.History(), func() {} }, primary, archive)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err = s.pollFinality(ctx, after); err != nil {
		t.Fatal(err)
	}
	view, err := n.History().SettlementView()
	if err != nil || view.Finalized == nil || *view.Finalized != n.Head() || view.FinalizedID != first.AcceptedID {
		t.Fatalf("new node lost historical Accepted: %+v %v", view, err)
	}
	if err = r.Verify(ctx, el, history.Evidence.Header, n.History().Records().GenesisHead().BlockAnchor()); err != nil {
		t.Fatal(err)
	}
	cut := settlementview.View{AcceptedRoute: r.AcceptedRoute, ExecutionHead: history.Evidence.Header}
	if err = cut.VerifyDispatcher(ctx, el, image, after.Execution); err != nil {
		t.Fatal(err)
	}
	got, id, err := cut.Record(ctx, el, record.H)
	if err != nil || got != record || id != first.AcceptedID {
		t.Fatal("upgraded contract differs from historical proof", got, id, err)
	}
	t.Logf("new node finalized H%d from L1 %d under checkpoint %s", record.H, old.Number.Uint64(), cp)
}
