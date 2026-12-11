package main

import (
	"path/filepath"
	"testing"

	"github.com/metisl2/metis/internal/jsonfile"
)

func TestInitBasePort(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"core default", nil, "/ip4/127.0.0.1/udp/24700/quic-v1"},
		{"public default", []string{"--public", "--base-port="}, "/ip4/127.0.0.1/udp/24900/quic-v1"},
		{"decimal override", []string{"--public", "--base-port", "024700"}, "/ip4/127.0.0.1/udp/24700/quic-v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := devnetCommand()
			cmd.SetArgs(append([]string{"init", "--dir", dir}, tc.flags...))
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			cfg, err := jsonfile.Read[struct{ Listen string }](filepath.Join(dir, "relay-a", "network.json"))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Listen != tc.want {
				t.Errorf("listen = %q, want %q", cfg.Listen, tc.want)
			}
		})
	}
}
