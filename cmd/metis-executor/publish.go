package main

import (
	"github.com/metisl2/metis/internal/executorrun"

	"github.com/spf13/cobra"
)

func publishCommand() *cobra.Command {
	var db, stage, manifest, region, work, network, contracts string
	var urls, buckets [2]string
	var height uint64
	var repair bool
	cmd := &cobra.Command{Use: "publish", Short: "Publish an indexed Outbox and verified finality bundle", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return executorrun.Publish(cmd.Context(), db, stage, manifest, region, work, network, contracts, urls, buckets, height, repair)
	}}
	f := cmd.Flags()
	f.StringVar(&work, "work", "", "Approved settlement deployment and Accepted evidence directory (defaults to manifest directory)")
	f.StringVar(&network, "network", "", "approved Genesis network directory")
	f.StringVar(&contracts, "artifacts", "contracts/out", "Approved Genesis contract artifacts")
	f.BoolVar(&repair, "repair", false, "Reconcile every exact dependency of this historical root on both stores")
	f.StringVar(&db, "db", "", "Executor index directory")
	f.Uint64Var(&height, "height", 0, "Indexed Accepted height")
	f.StringVar(&region, "region", "us-east-1", "S3 region")
	f.StringVar(&stage, "stage", "", "Verified authentication object directory")
	f.StringVar(&manifest, "manifest", "", "Frozen RootRef manifest")
	for i, name := range []string{"origin", "mirror"} {
		f.StringVar(&urls[i], name, "", "S3 endpoint")
		f.StringVar(&buckets[i], name+"-bucket", "", "S3 bucket")
	}
	for _, name := range []string{"db", "height", "stage", "manifest", "network", "origin-bucket", "mirror-bucket"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}
