package main

import (
	"encoding/json"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/l1sync"
)

const registrationWait = 2 * time.Minute

// Verify the approved Registry's checkpointVersions[id] (slot zero) in an
// authenticated execution state. A newly mined registration may still be pending.
func registrationCommand() *cobra.Command {
	var work, network, route, dir string
	var requested, accepted common.Hash
	var collect bool
	var wait time.Duration
	cmd := &cobra.Command{Use: "verify-registration", Args: cobra.NoArgs, Short: "Verify registered checkpoint storage at Beacon finality", RunE: func(cmd *cobra.Command, _ []string) error {
		if network == "" {
			network = filepath.Join(work, "source")
		}
		if route == "" {
			route = filepath.Join(work, "route.json")
		}
		if dir == "" {
			dir = filepath.Join(work, "accepted-finality")
		}
		image, err := genesis.BuildApproved(network, "contracts/out")
		if err != nil {
			return err
		}
		if collect {
			if err = l1sync.CollectRegistry(cmd.Context(), route, dir, image, requested, wait); err != nil {
				return err
			}
		}
		record, err := l1sync.NativeAccepted(route, dir, image, accepted, requested)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(record.Record())
	}}
	f := cmd.Flags()
	f.StringVar(&work, "work", "", "Deployment route and approved L1 authority directory")
	f.StringVar(&network, "network", "", "Approved Genesis directory")
	f.StringVar(&route, "route", "", "Approved deployment route")
	f.StringVar(&dir, "evidence", "", "Native evidence directory")
	f.BoolVar(&collect, "collect", false, "Capture authenticated registration before verifying")
	f.TextVar(&accepted, "accepted-id", common.Hash{}, "AcceptedID")
	f.TextVar(&requested, "checkpoint-id", common.Hash{}, "CheckpointID")
	f.DurationVar(&wait, "wait", registrationWait, "Maximum wait for the registration to finalize")
	_ = cmd.MarkFlagRequired("accepted-id")
	_ = cmd.MarkFlagRequired("checkpoint-id")
	return cmd
}
