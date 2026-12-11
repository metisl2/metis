package main

import (
	"errors"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func nodeDirFlag(flags *pflag.FlagSet) *string {
	return flags.String("datadir", "", "node data directory")
}

func checkNodeDir(dir string) error {
	if dir == "" {
		return errors.New("--datadir is required")
	}
	return nil
}

func requireNodeDir(dir *string) func(*cobra.Command, []string) error {
	return func(*cobra.Command, []string) error {
		return checkNodeDir(*dir)
	}
}
