package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"

	"time"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/txmanager"
)

type TransactionHandler func(context.Context, io.Writer, string, string, txmanager.Operation) error

func Transactions(cancel bool, run TransactionHandler) *cobra.Command {
	group := Group("tx", "Inspect and recover the working account")
	names := []txmanager.Action{txmanager.ActionInit, txmanager.ActionStatus, txmanager.ActionReport, txmanager.ActionReconcile, txmanager.Replay, txmanager.Replace}
	if cancel {
		names = append(names, txmanager.ActionCancel)
	}
	for _, name := range names {
		group.AddCommand(transactionCommand(name, cancel, run))
	}
	return group
}

func transactionCommand(name txmanager.Action, cancel bool, run TransactionHandler) *cobra.Command {
	cmd := &cobra.Command{Use: string(name), Args: cobra.NoArgs, Short: string(name) + " working-account state"}

	f := cmd.Flags()
	if name == txmanager.ActionStatus {
		file := f.String("status-file", "", "atomic status snapshot")
		RequireFlags(cmd, "status-file")
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			return printStatus(cmd, *file)
		}
		return cmd
	}
	cfg := f.String("config", "", "account configuration")
	RequireFlags(cmd, "config")
	var permit, hash, intent string
	op := txmanager.Operation{Action: name}
	if name != txmanager.ActionInit {
		f.Uint64Var(&op.Nonce, "nonce", 0, "account nonce")
		RequireFlags(cmd, "nonce")
	}
	if name != txmanager.ActionInit && name != txmanager.ActionReport {
		f.BoolVar(&op.Apply, "apply", false, "apply the operation")
		f.StringVar(&op.ID, "operation-id", "", "unique operation ID")
	}
	if name == txmanager.ActionReconcile && !cancel {
		f.BoolVar(&op.RetireUnexposed, "retire-unexposed", false, "attest that no version left local custody and retire the covered position")
		f.StringVar(&hash, "expected-hash", "", "current version hash")
		cmd.MarkFlagsRequiredTogether("retire-unexposed", "expected-hash")
	}
	spending := name == txmanager.Replay || name == txmanager.Replace || name == txmanager.ActionCancel
	if spending {
		f.StringVar(&permit, "permission", "", "spending permission")
		RequireFlags(cmd, "permission")
		if name == txmanager.ActionCancel {
			f.StringVar(&intent, "intent", "", "original intent ID")
			RequireFlags(cmd, "intent")
		} else {
			f.StringVar(&hash, "expected-hash", "", "latest signed transaction hash")
			RequireFlags(cmd, "expected-hash")
		}
	}
	cmd.RunE = WithSignals(func(cmd *cobra.Command, _ []string) error {
		if spending && permit == "" {
			return errors.New("spending permission required")
		}
		if op.Apply != (op.ID != "") {
			return errors.New("use --apply and --operation-id together")
		}
		if name == txmanager.ActionReconcile && op.RetireUnexposed != (hash != "") {
			return errors.New("retirement requires an expected hash")
		}
		if hash != "" {
			if err := op.ExpectedHash.UnmarshalText([]byte(hash)); err != nil {
				return err
			}
		}
		if intent != "" {
			if err := op.Intent.UnmarshalText([]byte(intent)); err != nil {
				return err
			}
		}
		return WorkerError(run(cmd.Context(), cmd.OutOrStdout(), *cfg, permit, op))
	})
	return cmd
}

func printStatus(cmd *cobra.Command, file string) error {
	status, err := jsonfile.Read[map[string]json.RawMessage](file)
	if err != nil {
		return err
	}
	var at time.Time
	if json.Unmarshal(status["updatedAt"], &at) != nil || at.IsZero() {
		return errors.New("missing snapshot timestamp")
	}
	status["ageSeconds"], _ = json.Marshal(time.Since(at).Seconds())
	return json.NewEncoder(cmd.OutOrStdout()).Encode(status)
}

// WorkerError prevents transport errors from printing configured endpoints.
func WorkerError(err error) error {
	if endpoint, ok := errors.AsType[*url.Error](err); ok {
		if endpoint.Timeout() {
			return errors.New("worker endpoint timed out")
		}
		return errors.New("worker endpoint unavailable")
	}
	return err
}
