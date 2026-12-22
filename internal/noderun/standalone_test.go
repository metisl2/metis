package noderun

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
)

func TestPrepareObserverAddresses(t *testing.T) {
	root := t.TempDir()
	c := Config{
		History: HistoryConfig{Mode: HistoryArchive}, Listen: "/ip6/::/udp/0/quic-v1",
		Announce: "/dns4/node.example/udp/4100/quic-v1", TCPListen: "/ip4/127.0.0.1/tcp/0", TCPAnnounce: "/dns4/node.example/tcp/4200", AdminPort: 12345,
		Network: "../../spec/genesis", Artifacts: "../../contracts/out",
	}
	dir := filepath.Join(root, "archive")
	o, err := PrepareObserver(dir, &c, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.Close() })
	key, err := networkKey(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"DNSADDR listen", func(c *Config) { c.Listen = "/dnsaddr/node.example/udp/4100/quic-v1" }},
		{"tcp listen", func(c *Config) { c.Listen = "/ip4/127.0.0.1/tcp/4100" }},
		{"malformed TCP listener", func(c *Config) { c.TCPListen = c.Listen }},
		{"missing TCP listener", func(c *Config) { c.TCPListen = "" }},
		{"wildcard TCP announce", func(c *Config) { c.TCPAnnounce = "/ip4/0.0.0.0/tcp/4100" }},
		{"tcp announce", func(c *Config) { c.Announce = "/ip4/127.0.0.1/tcp/4100" }},
		{"wildcard announce", func(c *Config) { c.Announce = "/ip4/0.0.0.0/udp/4100/quic-v1" }},
		{"ephemeral announce", func(c *Config) { c.Announce = "/ip4/127.0.0.1/udp/0/quic-v1" }},
		{"identity only seed", func(c *Config) { c.Seeds = []string{"/p2p/" + id.String()} }},
		{"ephemeral tcp seed", func(c *Config) { c.Seeds = []string{"/ip4/127.0.0.1/tcp/0/p2p/" + id.String()} }},
		{"duplicate archive", func(c *Config) { c.Archives = []string{id.String(), id.String()} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := c
			tc.change(&cfg)
			dir := filepath.Join(root, tc.name)
			if _, err := PrepareObserver(dir, &cfg, false); err == nil {
				t.Fatal("accepted unusable configuration")
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("invalid init claimed data directory", err)
			}
		})
	}
}

func TestPrepareObserverIdentity(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		Listen: "/ip4/127.0.0.1/udp/0/quic-v1", AdminPort: 24910,
		Network: "../../spec/genesis", Artifacts: "../../contracts/out",
	}
	invalid := cfg
	invalid.Network = filepath.Join(dir, "missing")
	uncreated := filepath.Join(dir, "invalid")
	if _, err := PrepareObserver(uncreated, &invalid, false); err == nil {
		t.Fatal("accepted missing Genesis materials")
	}
	if _, err := os.Stat(uncreated); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid Genesis created node directory: %v", err)
	}

	// A crash after publishing the identity can leave the key and staging files.
	if _, err := networkKey(dir, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, observerSetupDir), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, peerKeyFile)
	initial, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	o, err := PrepareObserver(dir, &cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareObserver(dir, nil, true); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("second node or import accepted an active directory: %v", err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	changed := cfg
	changed.AdminPort++
	if _, err := PrepareObserver(dir, &changed, false); err == nil || !strings.Contains(err.Error(), "differs from saved") {
		t.Fatalf("accepted a conflicting startup configuration: %v", err)
	}
	o, err = PrepareObserver(dir, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if key, err := os.ReadFile(path); err != nil || !bytes.Equal(key, initial) {
		t.Fatalf("changed existing P2P identity: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareObserver(dir, &cfg, false); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "existing P2P identity") {
		t.Fatalf("expected missing identity error: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("regenerated missing identity: %v", err)
	}
	corrupt := []byte("not a private key")
	if err := os.WriteFile(path, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareObserver(dir, nil, false); err == nil || !strings.Contains(err.Error(), "existing P2P identity") {
		t.Fatalf("expected corrupt identity error: %v", err)
	}
	if key, err := os.ReadFile(path); err != nil || !bytes.Equal(key, corrupt) {
		t.Fatalf("overwrote corrupt identity: %v", err)
	}
}

func TestCheckInstalledGenesis(t *testing.T) {
	t.Chdir("../..")
	dir := t.TempDir()
	cfg := Config{Listen: "/ip4/127.0.0.1/udp/0/quic-v1", AdminPort: 24910,
		Network: "spec/genesis", Artifacts: developmentArtifacts, RPC: DefaultRPCConfig()}
	o, err := PrepareObserver(dir, &cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(o.Image.Install(dir), o.Close()); err != nil {
		t.Fatal(err)
	}
	if report, err := CheckObserver(dir, nil); err != nil || report.GenesisBlockID != o.Image.Commitments.GenesisBlockID {
		t.Fatal("matching installed genesis", err)
	}
	saved, err := ReadObserverConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	saved.Network = unpackHistory(t, "source")
	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "network.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckObserver(dir, nil); err == nil || !strings.Contains(err.Error(), "CL genesis commitments differ") {
		t.Fatal("expected installed identity mismatch", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, data) {
		t.Fatal("check modified the saved configuration", err)
	}
}
