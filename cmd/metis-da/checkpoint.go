package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

var escrowSelector = abimethod.Selector("escrow()")

func checkpointCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "checkpoint",
		Short:   "Build and verify proofs against an independently trusted Ethereum checkpoint ID",
		RunE:    cli.RequireSubcommand,
		PreRunE: cli.RequireSubcommand,
	}
	var id common.Hash
	var regPath, preset string
	cmd.PersistentFlags().StringVar(&preset, "preset", "mainnet", "immutable registry Beacon preset")
	var epoch uint64
	cmd.PersistentFlags().TextVar(&id, "checkpoint-id", common.Hash{}, "checkpoint ID authenticated by HistoryRegistry.registered")
	cmd.PersistentFlags().StringVar(&regPath, "registration", "", "registry ID preimage JSON")
	cmd.PersistentFlags().Uint64Var(&epoch, "gloas-epoch", 0, "immutable registry Gloas epoch")
	for _, name := range []string{"checkpoint-id", "registration", "gloas-epoch"} {
		_ = cmd.MarkPersistentFlagRequired(name)
	}
	anchor := func() (checkpoint.Anchor, error) {
		r, e := jsonfile.Read[checkpoint.Registration](regPath)
		if e != nil {
			return checkpoint.Anchor{}, e
		}
		return r.Anchor(id, epoch, l1source.Preset(preset))
	}
	verify := &cobra.Command{Use: "verify PROOF.json", Short: "Verify a historical execution header opening", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		a, e := anchor()
		if e != nil {
			return e
		}
		p, e := jsonfile.Read[checkpoint.Opening](args[0])
		if e != nil {
			return e
		}
		h, e := a.Verify(p)
		if e != nil {
			return e
		}
		_, e = fmt.Fprintln(c.OutOrStdout(), h.Number, h.Hash())
		return e
	}}
	block := &cobra.Command{Use: "verify-block BLOCK.ssz EXECUTION_HASH", Short: "Verify the block against a trusted checkpoint and its execution hash", Args: cobra.ExactArgs(2), RunE: func(_ *cobra.Command, args []string) error {
		r, err := jsonfile.Read[checkpoint.Registration](regPath)
		if err != nil {
			return err
		}
		var hash common.Hash
		if err = hash.UnmarshalText([]byte(args[1])); err != nil {
			return err
		}
		raw, err := os.ReadFile(args[0]) // #nosec G304 -- operator-provided archive path.
		if err != nil {
			return err
		}
		return r.VerifyBlock(id, epoch, l1source.Preset(preset), raw, hash)
	}}
	cmd.AddCommand(buildCheckpointCommand(anchor), verify, verifyAcceptedCommand(anchor), block)
	return cmd
}

type checkpointAcceptedOutput struct {
	protocol.Head
	Outbox protocol.OutboxCheckpoint
}

func verifyAcceptedCommand(anchor func() (checkpoint.Anchor, error)) *cobra.Command {
	var openings, routePath, evidence string
	var acceptedID common.Hash
	cmd := &cobra.Command{Use: "verify-accepted", Short: "Verify a specific Accepted record and optional account openings", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		a, err := anchor()
		if err != nil {
			return err
		}
		route, err := jsonfile.Read[checkpoint.AcceptedRoute](routePath)
		if err != nil {
			return err
		}
		p, err := jsonfile.Read[checkpoint.AcceptedEvidence](evidence)
		if err != nil {
			return err
		}
		accepted, err := a.VerifyAccepted(route, acceptedID, p)
		if err != nil {
			return err
		}
		head := checkpointAcceptedOutput{Head: accepted.Head, Outbox: accepted.Outbox}
		if openings == "" {
			return json.NewEncoder(c.OutOrStdout()).Encode(head)
		}
		return writeAccountCut(c.OutOrStdout(), openings, p.History.ExecutionRLP, head)
	}}
	cmd.Flags().StringVar(&openings, "accounts", "", "verify additional L1 and accepted L2 account/slot openings at the same cut")
	cmd.Flags().StringVar(&routePath, "route", "", "locally approved settlement route")
	cmd.Flags().TextVar(&acceptedID, "accepted-id", common.Hash{}, "independently selected AcceptedID")
	cmd.Flags().StringVar(&evidence, "accepted-evidence", "", "Accepted storage and historical execution proof")
	cli.RequireFlags(cmd, "route", "accepted-id", "accepted-evidence")
	return cmd
}

func writeAccountCut(out io.Writer, openings string, executionHeader []byte, head checkpointAcceptedOutput) error {
	var header types.Header
	if err := rlp.DecodeBytes(executionHeader, &header); err != nil {
		return err
	}
	cut, err := jsonfile.Read[struct {
		L1, L2            map[common.Address]checkpoint.AccountOpening
		HubImplementation common.Address
		HubCode           hexutil.Bytes
		EscrowCreation    hexutil.Bytes
	}](openings)
	if err != nil {
		return err
	}
	l1, err := checkpoint.OpenAccounts(header.Root, cut.L1)
	if err != nil {
		return err
	}
	l2, err := checkpoint.OpenAccounts(head.ExecutionRoot, cut.L2)
	if err != nil {
		return err
	}
	impl, ok := l1[cut.HubImplementation]
	if !ok || impl.CodeHash != crypto.Keccak256Hash(cut.HubCode) {
		return errors.New("historical Hub implementation code mismatch")
	}
	// The approved implementation's escrow() getter reads a constructor immutable.
	raw, _, err := runtime.Execute(cut.HubCode, escrowSelector[:], &runtime.Config{GasLimit: 100000})
	if err != nil || len(raw) != common.HashLength {
		return errors.New("cannot read historical Hub custody")
	}
	escrow := common.BytesToAddress(raw)
	if len(cut.EscrowCreation) > 0 {
		// This constructor fixes the two permitted bridge contracts and the native token.
		code, _, _, err := runtime.Create(cut.EscrowCreation, &runtime.Config{GasLimit: 10_000_000})
		slot, ok := l1[escrow].Words[checkpoint.ImplementationSlot]
		account, opened := l1[common.BytesToAddress(slot[:])]
		if err != nil || !ok || !opened || account.CodeHash != crypto.Keccak256Hash(code) {
			return errors.New("historical escrow differs from approved constructor")
		}
	}
	return json.NewEncoder(out).Encode(struct {
		checkpointAcceptedOutput
		L1Hash common.Hash
		Escrow common.Address
		L1, L2 map[common.Address]checkpoint.OpenedAccount
	}{head, header.Hash(), escrow, l1, l2})
}

func buildCheckpointCommand(anchor func() (checkpoint.Anchor, error)) *cobra.Command {
	var statePath, periodPath, blockPath, elPath string
	var slot uint64
	var expected common.Hash
	build := &cobra.Command{Use: "build", Short: "Build a historical execution header opening from archived inputs", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		a, e := anchor()
		if e != nil {
			return e
		}
		state, e := os.ReadFile(statePath) // #nosec G304 -- operator-provided archive path.
		if e != nil {
			return e
		}
		block, e := os.ReadFile(blockPath) // #nosec G304 -- operator-provided archive path.
		if e != nil {
			return e
		}
		h, e := jsonfile.Read[types.Header](elPath)
		if e != nil {
			return e
		}
		var period []byte
		if periodPath != "" {
			period, e = os.ReadFile(periodPath) // #nosec G304 -- operator-provided archive path.
			if e != nil {
				return e
			}
		}
		p, e := a.Build(slot, state, block, period, &h)
		if e != nil {
			return e
		}
		if c.Flags().Changed("expected-block-root") && p.Block.Hash() != expected {
			return fmt.Errorf("authenticated historical Beacon root differs from signed source")
		}
		return json.NewEncoder(c.OutOrStdout()).Encode(p)
	}}
	build.Flags().TextVar(&expected, "expected-block-root", common.Hash{}, "Beacon block root committed by the source fact")
	build.Flags().StringVar(&statePath, "state", "", "checkpoint BeaconState SSZ")
	build.Flags().StringVar(&blockPath, "block", "", "historical signed beacon block SSZ")
	build.Flags().StringVar(&elPath, "execution", "", "historical execution RPC header JSON")
	build.Flags().StringVar(&periodPath, "period", "", "historical period boundary BeaconState SSZ")
	build.Flags().Uint64Var(&slot, "slot", 0, "historical beacon block slot")
	for _, name := range []string{"state", "block", "execution", "slot"} {
		_ = build.MarkFlagRequired(name)
	}
	return build
}
