package cli

import (
	"context"
	"errors"
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/txmanager"
)

func TestWorkingAccountCommands(t *testing.T) {
	for _, executor := range []bool{false, true} {
		for _, tc := range []struct {
			args     []string
			accepted bool
		}{
			{[]string{"replace", "--nonce", "0", "--config", "account", "--permission=", "--expected-hash", common.Hash{1}.Hex(), "--apply", "--operation-id", "r"}, false},
			{[]string{"rebroadcast", "--nonce", "0", "--config", "account", "--permission=", "--expected-hash", common.Hash{1}.Hex()}, false},
			{[]string{"init", "--config", "account"}, true},
			{[]string{"report", "--nonce", "0", "--config", "account"}, true},
			{[]string{"report", "--nonce", "0", "--config", "account", "--apply"}, false},
			{[]string{"replace", "--nonce", "0", "--config", "account", "--permission", "permit"}, false},
			{[]string{"reconcile", "--nonce", "0", "--config", "account", "--apply"}, false},
			{[]string{"reconcile", "--nonce", "0", "--config", "account", "--apply", "--operation-id", "a"}, true},
			{[]string{"reconcile", "--nonce", "0", "--config", "account", "--retire-unexposed"}, false},
			{[]string{"reconcile", "--nonce", "0", "--config", "account", "--retire-unexposed", "--expected-hash", common.Hash{1}.Hex()}, !executor},
			{[]string{"cancel", "--nonce", "0", "--config", "account", "--permission", "permit", "--intent", common.Hash{1}.Hex()}, executor},
		} {
			called := false
			cmd := Transactions(executor, func(_ context.Context, _ io.Writer, _, _ string, op txmanager.Operation) error {
				called = true
				return nil
			})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); called != tc.accepted || (err == nil) != tc.accepted {
				t.Fatal(executor, tc.args, called, err)
			}
		}
	}
}

func TestWorkerEndpointErrors(t *testing.T) {
	err := errors.Join(&url.Error{Op: "Post", URL: "https://example.invalid/private-path", Err: context.DeadlineExceeded}, errors.New("failed"))
	if got := WorkerError(err).Error(); strings.Contains(got, "private-path") || !strings.Contains(got, "timed out") {
		t.Fatal(got)
	}
}
