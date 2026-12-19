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

func Transactions(executor bool, run TransactionHandler) *cobra.Command {
	group := Group("tx", "Inspect and recover the working account")
	names := []txmanager.Action{txmanager.ActionInit, txmanager.ActionStatus, txmanager.ActionReport, txmanager.ActionReconcile, txmanager.Replay, txmanager.Replace, txmanager.ActionResumeSigning}
	if executor {
		names = append(names, txmanager.ActionCancel)
	}
	for _, name := range names {
		group.AddCommand(transactionCommand(name, executor, run))
	}
	return group
}

func transactionCommand(name txmanager.Action, executor bool, run TransactionHandler) *cobra.Command {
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
	var permit, hash, intent, digest string
	op := txmanager.Operation{Action: name}
	if name != txmanager.ActionInit {
		f.Uint64Var(&op.Nonce, "nonce", 0, "account nonce")
		RequireFlags(cmd, "nonce")
	}
	if name != txmanager.ActionInit && name != txmanager.ActionReport {
		f.BoolVar(&op.Apply, "apply", false, "apply the operation")
		f.StringVar(&op.ID, "operation-id", "", "unique operation ID")
	}
	if name == txmanager.ActionReconcile && !executor {
		f.BoolVar(&op.RetireUnexposed, "retire-unexposed", false, "attest that no version left local custody and retire the fully covered publication")
		f.StringVar(&hash, "expected-hash", "", "current version hash")
		cmd.MarkFlagsRequiredTogether("retire-unexposed", "expected-hash")
	}
	resume := name == txmanager.ActionResumeSigning
	spending := resume || name == txmanager.Replay || name == txmanager.Replace || name == txmanager.ActionCancel
	if spending {
		f.StringVar(&permit, "permission", "", "spending permission")
		RequireFlags(cmd, "permission")
		if name == txmanager.ActionCancel || resume {
			f.StringVar(&intent, "intent", "", "original intent ID")
			RequireFlags(cmd, "intent")
		} else {
			f.StringVar(&hash, "expected-hash", "", "latest signed transaction hash")
			RequireFlags(cmd, "expected-hash")
			if executor && name == txmanager.Replay {
				f.StringVar(&intent, "intent", "", "original intent ID for a signed cancellation")
			}
		}
	}
	if !executor && (resume || name == txmanager.Replace || name == txmanager.Replay) {
		f.BoolVar(&op.AcknowledgeDuplicate, "ack-duplicate-spend", false, "accept duplicate publication fees for verified competing coverage")
	}
	if resume {
		f.Uint64Var(&op.Version, "version", 0, "one-based signing version")
		f.StringVar(&digest, "expected-digest", "", "frozen signing request digest")
		RequireFlags(cmd, "version", "expected-digest")
		if executor {
			cmd.Short = "Retry an interrupted cancellation signature at the saved fees"
		} else {
			cmd.Short = "Recover an interrupted publication after competing coverage"
			RequireFlags(cmd, "ack-duplicate-spend")
		}
	}
	cmd.RunE = WithSignals(func(cmd *cobra.Command, _ []string) error {
		if spending && permit == "" {
			return errors.New("spending permission required")
		}
		if op.Apply != (op.ID != "") {
			return errors.New("use --apply and --operation-id together")
		}
		if err := parseOperationTarget(&op, executor, hash, intent, digest); err != nil {
			return err
		}
		return WorkerError(run(cmd.Context(), cmd.OutOrStdout(), *cfg, permit, op))
	})
	return cmd
}

func parseOperationTarget(op *txmanager.Operation, executor bool, hash, intent, digest string) error {
	if op.Action == txmanager.ActionReconcile && op.RetireUnexposed != (hash != "") {
		return errors.New("retirement requires an expected hash")
	}
	if op.Action == txmanager.ActionResumeSigning {
		if !executor && !op.AcknowledgeDuplicate {
			return errors.New("publication signing recovery requires duplicate spending acknowledgement")
		}
		if op.Version == 0 || intent == "" {
			return errors.New("signing recovery requires intent and version")
		}
		if err := op.ExpectedDigest.UnmarshalText([]byte(digest)); err != nil {
			return err
		}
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
	return nil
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
