package rpc

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/protocol"
)

// replayWitnessPartBytes bounds one metis_getReplayWitness result. Its hex form
// stays well under the 16 MiB response cap, and it divides the stored segment
// size so every part is read from a single row.
var replayWitnessPartBytes uint64 = 4 << 20

// ReplayConfig holds the exact network files the node was started with.
type ReplayConfig struct {
	Manifest    hexutil.Bytes `json:"manifest"`
	Authority   hexutil.Bytes `json:"authority"`
	Evidence    hexutil.Bytes `json:"evidence"`
	Commitments hexutil.Bytes `json:"commitments"`
}

// Option configures optional server APIs.
type Option func(*options)

type options struct{ replayConfig *ReplayConfig }

// WithReplayConfig serves metis_getReplayConfig from the startup network files.
func WithReplayConfig(c ReplayConfig) Option {
	return func(o *options) { o.replayConfig = &c }
}

var errNoReplayConfig = errors.New("replay config unavailable: node was not started from a network directory")

// L1Source is the L1 source publication installed at a height.
type L1Source struct {
	AnchorRoot  common.Hash    `json:"anchorRoot"`
	Finalized   common.Hash    `json:"finalized"`
	ForkVersion hexutil.Bytes  `json:"forkVersion"`
	Slot        hexutil.Uint64 `json:"slot"`
	Execution   common.Hash    `json:"execution"`
	Number      hexutil.Uint64 `json:"number"`
	State       common.Hash    `json:"state"`
	Time        hexutil.Uint64 `json:"time"`
	BaseFee     *hexutil.Big   `json:"baseFee"`
	BlobFee     *hexutil.Big   `json:"blobFee"`

	// AuthenticationVersion is the version the source was published under.
	// It enters AnchorRoot.
	AuthenticationVersion common.Hash `json:"authenticationVersion"`

	// Input is the SSZ anchor preimage whose hash tree root is AnchorRoot.
	Input hexutil.Bytes `json:"input"`
}

// ReplayInput carries one installed height's replay inputs. The Witness is
// fetched separately with metis_getReplayWitness in WitnessParts parts.
type ReplayInput struct {
	Head protocol.Head `json:"head"`

	// Record is the exact signed record, or null for a height the node
	// recovered without signatures. Replay is the record without signatures.
	Record           *hexutil.Bytes  `json:"record"`
	Replay           hexutil.Bytes   `json:"replay"`
	WitnessLength    hexutil.Uint64  `json:"witnessLength"`
	WitnessHash      common.Hash     `json:"witnessHash"`
	WitnessPartBytes hexutil.Uint64  `json:"witnessPartBytes"`
	WitnessParts     hexutil.Uint64  `json:"witnessParts"`
	Header           *hexutil.Bytes  `json:"header"`
	CandidateHeader  *hexutil.Bytes  `json:"candidateHeader"`
	Requests         []hexutil.Bytes `json:"requests"`
	History          json.RawMessage `json:"history"`
	PendingHistory   json.RawMessage `json:"pendingHistory"`
	Published        L1Source        `json:"published"`
}

// GetReplayInput returns the retained inputs of installed height h. The
// candidate header is that of a candidate rejected for its execution hash or
// its block size; it is null for other heights. The requests are the ordered
// execution requests of the header or the candidate header, null when the
// height has neither.
//
// On a successful call, candidateHeader is null unless replay requires the
// header of a rejected candidate. If the Witness has been pruned, the call
// fails with -32001, as it does when another row the replay of h needs is
// gone: the candidate opening, the execution header, or the History of a
// source the record plans.
//
// It reads installed rows only, so it does not wait for a state generation.
// The result holds the signed record and the replay record, which can pass
// the 32 MiB a geth WebSocket client reads by default: see node-rpc.md.
func (a *nativeAPI) GetReplayInput(ctx context.Context, height hexutil.Uint64) (*ReplayInput, error) {
	in, err := a.read(ctx).ReplayInput(ctx, uint64(height))
	if err != nil {
		return nil, replayError(err)
	}
	p := in.Published
	parts := (in.Witness.Length + replayWitnessPartBytes - 1) / replayWitnessPartBytes
	out := &ReplayInput{
		Head: in.Head, Replay: in.Replay,
		WitnessLength: hexutil.Uint64(in.Witness.Length), WitnessHash: in.Witness.Hash,
		WitnessPartBytes: hexutil.Uint64(replayWitnessPartBytes), WitnessParts: hexutil.Uint64(parts),
		History: in.History, PendingHistory: in.PendingHistory,
		Published: L1Source{
			AnchorRoot: p.AnchorRoot, Finalized: p.BeaconRoot, ForkVersion: p.ForkVersion[:], Slot: hexutil.Uint64(p.BeaconSlot),
			Execution: p.ExecutionHash, Number: hexutil.Uint64(p.ExecutionNumber), State: p.StateRoot, Time: hexutil.Uint64(p.L1ExecutionTime),
			BaseFee: (*hexutil.Big)(p.BaseFee), BlobFee: (*hexutil.Big)(p.BlobBaseFee), AuthenticationVersion: p.AuthenticationVersion, Input: in.AnchorInput,
		},
	}
	if in.Record != nil {
		out.Record = (*hexutil.Bytes)(&in.Record)
	}
	if in.Header != nil {
		out.Header = (*hexutil.Bytes)(&in.Header)
	}
	if in.CandidateHeader != nil {
		out.CandidateHeader = (*hexutil.Bytes)(&in.CandidateHeader)
	}
	if in.Requests != nil {
		out.Requests = make([]hexutil.Bytes, len(in.Requests))

		for i, request := range in.Requests {
			out.Requests[i] = request
		}
	}

	return out, nil
}

// ReplayParent opens the state of an installed height for a replay resumed after it.
type ReplayParent struct {
	// Header is the SSZ result header of the height.
	Header hexutil.Bytes `json:"header"`

	// ExecutionHeader is the RLP of the execution header that the result
	// header names by hash; it gives the head's execution height and root.
	ExecutionHeader hexutil.Bytes `json:"executionHeader"`

	// SourceFrontier opens the published L1 source leaf against the height's consensus root.
	SourceFrontier hexutil.Bytes `json:"sourceFrontier"`

	// OriginNodes open L1Origin's latest record against the height's execution root.
	OriginNodes []hexutil.Bytes `json:"originNodes"`
}

// GetReplayParent returns what a replay resumed after installed height h
// authenticates in the state of h: the published L1 source, and the latest
// L1Origin record. The Witness of h+1 opens them only if h+1 touches them.
func (a *nativeAPI) GetReplayParent(ctx context.Context, height hexutil.Uint64) (*ReplayParent, error) {
	// It opens the state of a past height, so it waits its turn as the
	// other readers of past state do.
	view, closeView, err := a.openReplay(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()

	in, err := view.ReplayParent(ctx, uint64(height))
	if err != nil {
		return nil, replayError(err)
	}

	out := &ReplayParent{
		Header: in.Header, ExecutionHeader: in.ExecutionHeader, SourceFrontier: in.SourceFrontier,
		OriginNodes: make([]hexutil.Bytes, len(in.OriginNodes)),
	}
	for i, node := range in.OriginNodes {
		out.OriginNodes[i] = node
	}
	return out, nil
}

// GetReplayWitness returns zero-based part of the Witness of installed height h.
func (a *nativeAPI) GetReplayWitness(ctx context.Context, height, part hexutil.Uint64) (hexutil.Bytes, error) {
	if uint64(part) > ^uint64(0)/replayWitnessPartBytes {
		return nil, invalidParams(chainview.ErrWitnessPartSpan.Error())
	}
	raw, err := a.read(ctx).ReplayWitnessPart(ctx, uint64(height), uint64(part)*replayWitnessPartBytes, replayWitnessPartBytes)
	return raw, replayError(err)
}

// GetReplayConfig returns the exact manifest.json, authority.json,
// evidence.json and commitments.json bytes of the startup network directory.
func (a *nativeAPI) GetReplayConfig() (*ReplayConfig, error) {
	if a.replayConfig == nil {
		return nil, errNoReplayConfig
	}
	return a.replayConfig, nil
}

func replayError(err error) error {
	if errors.Is(err, chainview.ErrNoReplayInput) || errors.Is(err, chainview.ErrUnpublished) || errors.Is(err, chainview.ErrWitnessPartSpan) {
		return invalidParams(err.Error())
	}
	return err
}
