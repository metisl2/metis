package main

import (
	"github.com/metisl2/metis/internal/executorrun"

	"github.com/spf13/cobra"
)

func publishCommand() *cobra.Command {
	var db, stage, manifest, region, work, network, contracts string
	var endpoint, bucket string
	var height uint64
	var repair bool
	cmd := &cobra.Command{Use: "publish", Short: "Publish an indexed Outbox and verified finality bundle", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return executorrun.Publish(cmd.Context(), db, stage, manifest, region, work, network, contracts, endpoint, bucket, height, repair)
	}}
	f := cmd.Flags()
	f.StringVar(&work, "work", "", "Approved settlement deployment and Accepted evidence directory (defaults to manifest directory)")
	f.StringVar(&network, "network", "", "approved Genesis network directory")
	f.StringVar(&contracts, "artifacts", "contracts/out", "Approved Genesis contract artifacts")
	f.BoolVar(&repair, "repair", false, "Reconcile every exact dependency of this historical root in S3")
	f.StringVar(&db, "db", "", "Executor index directory")
	f.Uint64Var(&height, "height", 0, "Indexed Accepted height")
	f.StringVar(&region, "region", "us-east-1", "S3 region")
	f.StringVar(&stage, "stage", "", "Verified authentication object directory")
	f.StringVar(&manifest, "manifest", "", "Frozen RootRef manifest")
	f.StringVar(&endpoint, "origin", "", "S3 endpoint")
	f.StringVar(&bucket, "origin-bucket", "", "S3 bucket")
	for _, name := range []string{"db", "height", "stage", "manifest", "network", "origin-bucket"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}
