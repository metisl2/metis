package cli

import (
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/telemetry"
)

func ObservationFlags(cmd *cobra.Command) *telemetry.Config {
	var c telemetry.Config
	flags := cmd.Flags()
	flags.StringVar(&c.Format, "log-format", "text", "node log format (text or json)")
	flags.StringVar(&c.Level, "log-level", "info", "minimum node log level (debug, info, warn or error)")
	flags.StringVar(&c.Endpoint, "trace-endpoint", "", "OTLP/HTTP traces URL")
	flags.Float64Var(&c.SampleRatio, "trace-sample-ratio", 0.01, "fraction of local root traces to sample")
	return &c
}
