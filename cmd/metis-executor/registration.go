package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
)

const registrationWait = 2 * time.Minute

// Verify the approved registry's registered[id] (mapping at slot zero) in an
// authenticated execution state. A newly mined registration may still be pending.
func registrationCommand() *cobra.Command {
	var work, requested string
	var wait time.Duration
	cmd := &cobra.Command{Use: "verify-registration", Args: cobra.NoArgs, Short: "Verify registered checkpoint storage at Beacon finality", RunE: func(cmd *cobra.Command, _ []string) error {
		return verifyRegistration(cmd.Context(), cmd.OutOrStdout(), work, requested, wait)
	}}
	f := cmd.Flags()
	f.StringVar(&work, "work", "", "Deployment route and approved L1 authority directory")
	f.StringVar(&requested, "checkpoint", "", "CheckpointID")
	f.DurationVar(&wait, "wait", registrationWait, "Maximum wait for the registration to finalize")
	_ = cmd.MarkFlagRequired("work")
	_ = cmd.MarkFlagRequired("checkpoint")
	return cmd
}

func verifyRegistration(parent context.Context, out io.Writer, work, requested string, wait time.Duration) error {
	var id common.Hash
	if err := id.UnmarshalText([]byte(requested)); err != nil {
		return err
	}
	auth, err := jsonfile.Read[l1source.Authority](filepath.Join(work, "source", "authority.json"))
	if err != nil {
		return err
	}
	r, err := jsonfile.Read[publicationRoute](filepath.Join(work, "route.json"))
	if err != nil {
		return err
	}
	cut, err := r.registeredAnchor(parent, id, auth, wait)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct{ Checkpoint, Execution, State common.Hash }{id, cut.Execution, cut.State})
}

func (r publicationRoute) registeredAnchor(parent context.Context, id common.Hash, auth l1source.Authority, wait time.Duration) (l1source.Anchor, error) {
	if r.Registry == (common.Address{}) {
		return l1source.Anchor{}, errors.New("empty HistoryRegistry route")
	}
	reader := l1source.Reference{BeaconURL: r.Beacon, ExecutionURL: r.Execution}
	ctx := parent
	if wait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(parent, wait)
		defer cancel()
	}
	el, err := rpc.DialContext(ctx, r.Execution)
	if err != nil {
		return l1source.Anchor{}, err
	}
	defer el.Close()
	var one common.Hash
	one[31] = 1
	key := checkpoint.RegistrationSlot(id)
	for {
		a, err := reader.FinalizedExecution(ctx, auth)
		if err != nil && !errors.Is(err, l1source.ErrReferencePending) {
			return l1source.Anchor{}, err
		}
		if err == nil {
			registered, err := containsRegistration(ctx, el, a, r.Registry, key, one)
			if err != nil {
				return l1source.Anchor{}, err
			}
			if registered {
				return a, nil
			}
		}
		if wait <= 0 {
			return l1source.Anchor{}, l1source.ErrReferencePending
		}
		select {
		case <-ctx.Done():
			return l1source.Anchor{}, errors.Join(ctx.Err(), errors.New("registration not confirmed at authenticated finality"))
		case <-time.After(2 * time.Second):
		}
	}
}

func containsRegistration(ctx context.Context, el *rpc.Client, a l1source.Anchor, registry common.Address, key, one common.Hash) (bool, error) {
	var proof checkpoint.AccountOpening
	if err := el.CallContext(ctx, &proof, "eth_getProof", registry, []common.Hash{key}, rpc.BlockNumberOrHashWithHash(a.Execution, true)); err != nil {
		return false, err
	}
	account, err := proof.Open(a.State, registry)
	return account != nil && account.Words[key] == one, err
}
