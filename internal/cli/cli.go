// Package cli runs the repository's Cobra commands with a common exit convention.
package cli

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func Execute(root *cobra.Command) {
	if code := exitCode(root); code != 0 {
		os.Exit(code)
	}
}

// RequireSubcommand reports an incomplete invocation of a command group.
func RequireSubcommand(cmd *cobra.Command, args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("unknown command %q for %q", args[0], cmd.CommandPath())
	}
	return errors.New("a subcommand is required; use --help to list commands")
}

func Group(name, short string, commands ...*cobra.Command) *cobra.Command {
	cmd := &cobra.Command{Use: name, Short: short, PreRunE: RequireSubcommand, RunE: RequireSubcommand}
	cmd.AddCommand(commands...)
	return cmd
}

func RequireFlags(cmd *cobra.Command, names ...string) {
	for _, name := range names {
		if err := cmd.MarkFlagRequired(name); err != nil {
			panic(err)
		}
	}
}

// WithSignals allows context-aware commands to release their locks and close services.
func WithSignals(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		parent := cmd.Context()
		ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
		defer stop()
		defer cmd.SetContext(parent)
		cmd.SetContext(ctx)
		return run(cmd, args)
	}
}

// ExitError retains a machine-readable exit status for a command failure.
type ExitError struct {
	Code  int
	Cause error
}

func (err *ExitError) Error() string { return err.Cause.Error() }
func (err *ExitError) Unwrap() error { return err.Cause }

func exitCode(root *cobra.Command) int {
	root.SilenceUsage = true
	root.CompletionOptions.DisableDefaultCmd = true
	usage := root.UsageFunc()
	root.SetUsageFunc(func(cmd *cobra.Command) error {
		if err := usage(cmd); err != nil {
			return err
		}
		var required []string
		cmd.Flags().VisitAll(func(flag *pflag.Flag) {
			if !flag.Hidden && len(flag.Annotations[cobra.BashCompOneRequiredFlag]) != 0 {
				required = append(required, "--"+flag.Name)
			}
		})
		if len(required) == 0 {
			return nil
		}
		_, err := fmt.Fprintf(cmd.OutOrStderr(), "\nRequired flags\n  %s\n", strings.Join(required, ", "))
		return err
	})
	failure := 1
	if root.HasSubCommands() {
		root.RunE = RequireSubcommand
		// Cobra's default help command prints unknown topics but returns success.
		root.InitDefaultHelpCmd()
		help, _, _ := root.Find([]string{"help"})
		help.Args = func(_ *cobra.Command, args []string) error {
			cmd, rest, err := root.Find(args)
			if err != nil {
				return err
			}
			if len(rest) > 0 {
				return fmt.Errorf("unknown command %q for %q", rest[0], cmd.CommandPath())
			}
			return nil
		}
	} else {
		// The original flat tools used flag.ExitOnError for parse failures.
		root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { failure = 2; return err })
	}
	if err := root.Execute(); err != nil {
		if status, ok := errors.AsType[*ExitError](err); ok {
			return status.Code
		}
		return failure
	}
	return 0
}
