package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/metisl2/metis/internal/jsonfile"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/sdk/bridgeclient"
)

func proofCommand() *cobra.Command {
	var origin, domainFile, id string
	var nonce, width uint64
	var budget int64
	cmd := &cobra.Command{Use: "open", Short: "Open a historical range using static HTTP objects", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		origin, err := url.Parse(origin)
		if err != nil {
			return err
		}
		if origin.Scheme != "http" && origin.Scheme != "https" {
			return errors.New("expected HTTP origin")
		}
		var ref common.Hash
		if err = ref.UnmarshalText([]byte(id)); err != nil {
			return err
		}
		source, err := jsonfile.Read[bridge.SourceDomain](domainFile)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		proof, err := bridgeclient.BuildRange(ctx, http.DefaultClient, origin, source, ref, nonce, width, budget)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(proof)
	}}
	f := cmd.Flags()
	f.StringVar(&origin, "origin", "", "Static object HTTP base")
	f.StringVar(&domainFile, "source-domain", "", "Approved source descriptor JSON")
	f.StringVar(&id, "ref", "", "Immutable RootRefID")
	f.Uint64Var(&nonce, "nonce", 0, "First source nonce")
	f.Uint64Var(&width, "width", 1, "Contiguous message count")
	f.Int64Var(&budget, "envelope-budget", 1<<20, "Maximum aggregate Envelope bytes to fetch")
	for _, key := range []string{"origin", "source-domain", "ref", "nonce"} {
		_ = cmd.MarkFlagRequired(key)
	}
	return cmd
}
