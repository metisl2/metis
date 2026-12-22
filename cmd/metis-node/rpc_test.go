package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
)

func TestRunRPCEndpoints(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	// Keep the socket within the platform's sockaddr_un limit.
	dir, err := os.MkdirTemp("/tmp", "metis-rpc-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	port := func() string {
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	}
	admin, public := port(), port()
	run := func(ctx context.Context, args ...string) error {
		cmd := nodeCommand()
		cmd.SilenceUsage = true
		cmd.SetArgs(append([]string{"run", "--datadir", dir}, args...))
		return cmd.ExecuteContext(ctx)
	}
	getAdmin := func(ctx context.Context, path string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+admin+path, nil)
		if err != nil {
			return nil, err
		}
		return http.DefaultClient.Do(req)
	}
	start := func(args ...string) func() {
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- run(runCtx, args...) }()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case err := <-done:
				cancel()
				t.Fatalf("startup: %v", err)
			case <-ctx.Done():
				cancel()
				t.Fatal(ctx.Err())
			case <-ticker.C:
				resp, err := getAdmin(ctx, "/ready")
				if err == nil {
					_ = resp.Body.Close()
					if resp.StatusCode == 200 {
						return func() {
							cancel()
							if err := <-done; err != nil {
								t.Fatal(err)
							}
						}
					}
				}
			}
		}
	}
	checkModules := func(endpoint string, want []string) {
		t.Helper()
		client, err := rpc.DialContext(ctx, endpoint)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		got, err := client.SupportedModules()
		if err != nil || len(got) != len(want) {
			t.Fatalf("%s modules %v: %v", endpoint, got, err)
		}
		for _, module := range want {
			if got[module] == "" {
				t.Fatalf("%s missing %s", endpoint, module)
			}
		}
	}
	saved := filepath.Join(dir, "metis.ipc")
	halt := start("--network", "../../spec/genesis", "--admin-port", admin, "--listen", "/ip4/127.0.0.1/udp/0/quic-v1", "--http.port", public)
	func() {
		defer halt()
		checkModules(saved, []string{"rpc", "net", "eth", "web3", "metis", "debug", "txpool"})
		client, err := rpc.DialIPC(ctx, saved)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		for _, method := range []string{"eth_syncing", "net_peerCount", "net_listening"} {
			err := client.CallContext(ctx, nil, method)
			if e, ok := errors.AsType[rpc.Error](err); !ok || e.ErrorCode() != -32601 {
				t.Fatalf("%s should be unsupported on an enabled namespace: %v", method, err)
			}
		}
		var head *struct {
			Height string `json:"height"`
		}
		if err := client.CallContext(ctx, &head, "metis_getCommonHead"); err != nil || head == nil || head.Height != "0x0" {
			t.Fatal("missing genesis head", head, err)
		}
		if err := client.CallContext(ctx, &head, "metis_getCommonHead", "0x1"); err != nil || head != nil {
			t.Fatal("future head must return null", head, err)
		}
		if conn, err := new(net.Dialer).DialContext(ctx, "tcp", "127.0.0.1:"+public); err == nil {
			_ = conn.Close()
			t.Fatal("HTTP enabled without --http")
		}
	}()
	cfg := filepath.Join(t.TempDir(), "rpc.json")
	if err := os.WriteFile(cfg, []byte(`{"RPC":{"HTTP":true,"WS":true,"WSAPI":["web3"],"HTTPAPI":["eth"],"HTTPAddr":"127.0.0.1","WSAddr":"127.0.0.1","HTTPRPCPrefix":"/api","WSRPCPrefix":"/ws","WSOrigins":["https://wallet.example"],"HTTPCorsDomain":["https://wallet.example"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	halt = start("--config", cfg, "--ws.port", public, "--http.api", " eth, , net,", "--rpc.batch-request-limit", "1", "--rpc.http-body-limit", "256")
	func() {
		defer halt()
		root := "http://127.0.0.1:" + public
		checkModules(root+"/api", []string{"rpc", "eth", "net"})
		ws := "ws://127.0.0.1:" + public + "/ws"
		client, err := rpc.DialWebsocket(ctx, ws, "https://wallet.example")
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		modules, err := client.SupportedModules()
		if err != nil || len(modules) != 2 || modules["web3"] == "" {
			t.Fatal(modules, err)
		}
		var version string
		if err := client.CallContext(ctx, &version, "web3_clientVersion"); err != nil {
			t.Fatal(err)
		}
		versionCLI := nodeCommand()
		var output bytes.Buffer
		versionCLI.SetOut(&output)
		versionCLI.SetArgs([]string{"version"})
		if err := versionCLI.Execute(); err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(output.String())
		if len(fields) < 2 || version != "Metis/"+fields[1] {
			t.Fatalf("RPC version %q, CLI %q", version, output.String())
		}
		ipc, err := rpc.DialIPC(ctx, saved)
		if err != nil {
			t.Fatal(err)
		}
		defer ipc.Close()
		if err := ipc.CallContext(ctx, &version, "net_version"); err != nil {
			t.Fatal(err)
		}
		// Geth can send WS and IPC responses before ending the dispatch spans
		// that record the RPC counters.
		metricsCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		const want = `metis_rpc_calls_total{method_group="chain",result="ok"} 2`
		var metrics []byte
		for {
			resp, err := getAdmin(metricsCtx, "/metrics")
			if err != nil {
				t.Fatalf("read metrics: %v\nlast metrics:\n%s", err, metrics)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("read metrics body (HTTP %d): %v\nlast metrics:\n%s", resp.StatusCode, err, metrics)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("metrics HTTP status: %d\nresponse:\n%s\nlast metrics:\n%s", resp.StatusCode, body, metrics)
			}
			metrics = body
			if slices.Contains(strings.Split(string(metrics), "\n"), want) {
				break
			}
			select {
			case <-metricsCtx.Done():
				t.Fatalf("missing WS and IPC method counts: %v\nwant: %s\nlast metrics:\n%s", metricsCtx.Err(), want, metrics)
			case <-ticker.C:
			}
		}
		if c, err := rpc.DialWebsocket(ctx, ws, "https://foreign.example"); err == nil {
			c.Close()
			t.Fatal("foreign WS origin accepted")
		}
		request := func(url, host, body string) (int, string, http.Header) {
			req, err := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = host
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://wallet.example")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			data, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			return resp.StatusCode, string(data), resp.Header
		}
		msg := `{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`
		for _, url := range []string{root + "/metrics", root + "/prune/1/1", root + "/ws", "http://127.0.0.1:" + admin + "/"} {
			if code, _, _ := request(url, "localhost", msg); code != 404 {
				t.Fatalf("%s returned %d", url, code)
			}
		}
		if code, _, _ := request(root+"/api", "foreign.example", msg); code != 403 {
			t.Fatal(code)
		}
		if code, _, _ := request(root+"/api", "localhost", strings.Repeat(" ", 257)); code != 413 {
			t.Fatal(code)
		}
		_, body, h := request(root+"/api", "localhost", "["+msg+","+msg+"]")
		if !strings.Contains(body, "batch too large") || h.Get("Access-Control-Allow-Origin") != "https://wallet.example" {
			t.Fatal(body, h)
		}
		_, body, _ = request(root+"/api", "localhost", `{"jsonrpc":"2.0","id":1,"method":"eth_subscribe","params":["newHeads"]}`)
		if !strings.Contains(body, "notifications not supported") {
			t.Fatal(body)
		}
	}()
	second := port()
	halt = start("--config", cfg, "--ws.port", second, "--ipcdisable", "--rpc.batch-response-max-size", "1")
	func() {
		defer halt()
		checkModules("http://127.0.0.1:"+public+"/api", []string{"rpc", "eth"})
		checkModules("ws://127.0.0.1:"+second+"/ws", []string{"rpc", "web3"})
		client, err := rpc.DialContext(ctx, "http://127.0.0.1:"+public+"/api")
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		var first, secondResult string
		batch := []rpc.BatchElem{{Method: "eth_blockNumber", Result: &first}, {Method: "eth_blockNumber", Result: &secondResult}}
		if err := client.BatchCallContext(ctx, batch); err != nil || first == "" || batch[1].Error == nil || batch[1].Error.Error() != "response too large" {
			t.Fatal(batch, err)
		}
		if _, err := os.Stat(saved); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("IPC disable", err)
		}
	}()
	for _, api := range []string{"", " , ", "unknown"} {
		if err := run(ctx, "--http.api="+api); err == nil || !strings.Contains(err.Error(), "RPC") {
			t.Fatal(api, err)
		}
	}
	// Fail after the TCP listener has bound; the pre-existing file must survive.
	if err := os.WriteFile(saved, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, "--http"); err == nil {
		t.Fatal("started on occupied IPC path")
	}
	data, err := os.ReadFile(saved)
	if err != nil || !bytes.Equal(data, []byte("keep")) {
		t.Fatal(err, string(data))
	}
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", fmt.Sprintf("localhost:%s", public))
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
}
