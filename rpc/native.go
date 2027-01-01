package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

type nativeAPI struct {
	openState OpenState
	read      func(context.Context) historyView
	replay    chan struct{}

	// replayConfig is what metis_getReplayConfig serves, if the node has it.
	replayConfig *ReplayConfig
}

func newNativeAPI(read func(context.Context) historyView, open OpenState) *nativeAPI {
	// All transports share one full replay. Ordinary ledger reads at the head
	// and its predecessor need neither replay nor a place in this queue.
	return &nativeAPI{read: read, openState: open, replay: make(chan struct{}, 1)}
}

// Wait before pinning the state generation. A queued reader must never keep
// a retiring store alive, or hold up the writer that will replace it.
func (a *nativeAPI) openReplay(ctx context.Context) (InstalledView, func(), error) {
	select {
	case <-ctx.Done():
		return nil, nil, context.Cause(ctx)
	case a.replay <- struct{}{}:
	}
	if err := context.Cause(ctx); err != nil {
		<-a.replay
		return nil, nil, err
	}
	view, release, err := a.openState(ctx)
	if err != nil {
		<-a.replay
		return nil, nil, err
	}
	return view, func() { release(); <-a.replay }, nil
}

func (a *nativeAPI) openLedger(ctx context.Context, height *hexutil.Uint64) (InstalledView, func(), error) {
	if err := context.Cause(ctx); err != nil {
		return nil, nil, err
	}
	view, release, err := a.openState(ctx)
	if err != nil {
		return nil, nil, err
	}
	h := view.Head().H
	if height == nil || h == 0 || uint64(*height) >= h-1 {
		return view, release, nil
	}
	// Only an explicit historical H can wait. Resolve it again in the newly
	// pinned generation so its retention floor and execution root agree.
	release()
	return a.openReplay(ctx)
}

type SettlementHeads struct {
	ExecutionTags ExecutionTags `json:"executionTags"`
	Local         protocol.Head
	protocol.SettlementView
}

type ExecutionTags struct {
	Safe      *ExecutionTag `json:"safe"`
	Finalized *ExecutionTag `json:"finalized"`
}

type ExecutionTag struct {
	Number hexutil.Uint64 `json:"number"`
	Hash   common.Hash    `json:"hash"`
	Source string         `json:"source,omitempty"`
}

func (a *nativeAPI) GetSettlementHeads(ctx context.Context) (SettlementHeads, error) {
	node := a.read(ctx)
	v, err := node.SettlementView()
	if err != nil {
		return SettlementHeads{}, err
	}
	heads := SettlementHeads{Local: node.Head(), SettlementView: v}
	anchors := v.ExecutionAnchors()
	if h := anchors.Finalized; h != nil {
		heads.ExecutionTags.Finalized = &ExecutionTag{Number: hexutil.Uint64(h.E), Hash: h.ExecutionHash}
	}
	if h := anchors.Safe; h != nil {
		source := "safeSettlement"
		if h == v.Finalized {
			source = "finalizedSettlement"
		}
		heads.ExecutionTags.Safe = &ExecutionTag{Number: hexutil.Uint64(h.E), Hash: h.ExecutionHash, Source: source}
	}
	return heads, nil
}

// GetSignedRecord returns the exact installed SSZ bytes, including the signed
// result, auction inputs, recovery decision and execution commitments.
func (a *nativeAPI) GetSignedRecord(ctx context.Context, height hexutil.Uint64) (hexutil.Bytes, error) {
	node := a.read(ctx)
	return node.InstalledRecord(uint64(height))
}

// GetReplayRecord returns the canonical unsigned inputs of an installed height.
func (a *nativeAPI) GetReplayRecord(ctx context.Context, height hexutil.Uint64) (hexutil.Bytes, error) {
	record, err := a.read(ctx).InstalledReplay(uint64(height))
	if err != nil {
		return nil, err
	}
	return protocol.MarshalSSZ(&record)
}

type Sequencer struct {
	Head               protocol.Head  `json:"head"`
	OperatorAlgorithm  uint16         `json:"operatorAlgorithm"`
	Operator           hexutil.Bytes  `json:"operator"`
	Owner              common.Address `json:"owner"`
	Beneficiary        common.Address `json:"beneficiary"`
	Nominee            common.Address `json:"nominee"`
	NominationSequence hexutil.Uint64 `json:"nominationSequence"`
	PendingKeySequence hexutil.Uint64 `json:"pendingKeySequence"`
	CreatedAt          hexutil.Uint64 `json:"createdAt"`
	ActiveGwei         hexutil.Uint64 `json:"activeGwei"`
	PendingGwei        hexutil.Uint64 `json:"pendingGwei"`
	JailUntil          hexutil.Uint64 `json:"jailUntil"`
	BidBalanceGwei     hexutil.Uint64 `json:"bidBalanceGwei"`
	Registered         bool           `json:"registered"`
	SequencerIndex     hexutil.Uint64 `json:"sequencerIndex"`
	Permission         bool           `json:"permission"`
	SlashRestricted    bool           `json:"slashRestricted"`
	Exiting            bool           `json:"exiting"`
	Exited             bool           `json:"exited"`
}

func (a *nativeAPI) GetSequencer(ctx context.Context, index hexutil.Uint64, height *hexutil.Uint64) (*Sequencer, error) {
	node, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	head, native, err := node.NativeStateAt(heightOrLatest(node, height))
	if err != nil || !native.HasMemberIndex(uint64(index)) {
		closeView()
		return nil, err
	}
	// Compact role snapshots include every registered member and its rotation
	// index. Only a retired member can require replay of the historical ledger.
	if head.H != node.Head().H && !native.IsRegistered(uint64(index)) {
		closeView()
		target := hexutil.Uint64(head.H)
		node, closeView, err = a.openLedger(ctx, &target)
		if err != nil {
			return nil, err
		}
		defer closeView()
		pinned, ledger, err := node.LedgerStateAt(ctx, head.H)
		if err != nil {
			return nil, err
		}
		if pinned != head {
			return nil, errors.New("ledger differs from installed role snapshot")
		}
		native = ledger
	} else {
		defer closeView()
	}
	m, ok, err := native.MemberAt(uint64(index))
	if !ok || err != nil {
		return nil, err
	}
	key, err := node.PublicKey(m.Key)
	if err != nil {
		return nil, err
	}
	pending, err := native.PendingRotationBySequencer(uint64(index))
	if err != nil {
		return nil, err
	}
	return &Sequencer{Head: head, OperatorAlgorithm: m.Key.Algorithm, Operator: key, Owner: common.Address(m.Owner), Beneficiary: common.Address(m.Beneficiary), Nominee: common.Address(m.Nominee), NominationSequence: hexutil.Uint64(m.RequestSequence), PendingKeySequence: hexutil.Uint64(pending), CreatedAt: hexutil.Uint64(m.CreationHeight), ActiveGwei: hexutil.Uint64(m.ActiveGwei), PendingGwei: hexutil.Uint64(m.PendingGwei), JailUntil: hexutil.Uint64(m.JailUntil), BidBalanceGwei: hexutil.Uint64(m.BidBalanceGwei), Registered: native.IsRegistered(uint64(index)), SequencerIndex: index, Permission: m.Permission, SlashRestricted: m.SlashRestricted, Exiting: m.Exiting, Exited: m.Exited}, nil
}

type Custody struct {
	BidBalanceGwei      hexutil.Uint64 `json:"bidBalanceGwei"`
	Head                protocol.Head  `json:"head"`
	BondGwei            hexutil.Uint64 `json:"bondGwei"`
	RewardPoolGwei      hexutil.Uint64 `json:"rewardPoolGwei"`
	PendingPenaltyGwei  hexutil.Uint64 `json:"pendingPenaltyGwei"`
	UnpaidPrincipalGwei hexutil.Uint64 `json:"unpaidPrincipalGwei"`
}

func (a *nativeAPI) GetCustody(ctx context.Context, height *hexutil.Uint64) (*Custody, error) {
	node, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	head, native, err := node.NativeStateAt(heightOrLatest(node, height))
	if err != nil {
		return nil, err
	}
	c := native.Custody
	return &Custody{hexutil.Uint64(c.BidBalanceGwei), head, hexutil.Uint64(c.BondGwei), hexutil.Uint64(c.RewardPoolGwei), hexutil.Uint64(c.PendingPenaltyGwei), hexutil.Uint64(c.UnpaidPrincipalGwei)}, nil
}

func (a *nativeAPI) GetPublishedAnchor(ctx context.Context, height hexutil.Uint64, executionHash common.Hash) (*protocol.SourcePublication, error) {
	node := a.read(ctx)
	return node.PublishedAnchorAt(uint64(height), executionHash)
}

func (a *nativeAPI) GetDAFeeConfig(ctx context.Context, height *hexutil.Uint64) (*protocol.DAFeeConfig, error) {
	node, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	return node.DAFeeConfig(heightOrLatest(node, height))
}

type Request struct {
	RejectionReason                                  *string         `json:"rejectionReason"`
	Phase                                            string          `json:"phase"`
	DepositStatus                                    *hexutil.Uint64 `json:"depositStatus,omitempty"`
	Original                                         *QueuedRequest  `json:"original,omitempty"`
	PendingSinceH                                    hexutil.Uint64  `json:"pendingSinceH,omitempty"`
	ExpiresAtH                                       hexutil.Uint64  `json:"expiresAtH,omitempty"`
	AwaitingExpiryCleanup                            bool            `json:"awaitingExpiryCleanup,omitempty"`
	PendingKeyID                                     *common.Hash    `json:"pendingKeyId,omitempty"`
	KeyRevealFee                                     *KeyRevealFee   `json:"keyRevealFee,omitempty"`
	Head                                             protocol.Head   `json:"Head"`
	ID                                               common.Hash
	Sequence, Entity, AmountGwei, MatureAt, EnqueueE hexutil.Uint64
	AcceptedHeight, AcceptedTime, QueuePosition      hexutil.Uint64
	Kind, Status                                     hexutil.Uint64
	Applicant, Recipient                             common.Address
}

// QueuedRequest contains original fields that are omitted from CL dispositions.
type QueuedRequest struct {
	EnqueuedExecutionTime hexutil.Uint64
	Instance              common.Hash
	EnqueuedHeight        hexutil.Uint64
	Values                [5]hexutil.Uint64
	Beneficiary           common.Address
	KeyID                 common.Hash
}

type requestFields Request
type queuedWire struct {
	requestFields
	Status, MatureAt, EnqueueE, AcceptedHeight, AcceptedTime, QueuePosition *hexutil.Uint64
}

// Unconsumed requests have no CL disposition or queue position. In
// particular a null position must be distinguished from the first payment.
func (r *Request) MarshalJSON() ([]byte, error) {
	if r == nil {
		return []byte("null"), nil
	}
	if r.Phase == "queued" {
		return json.Marshal(queuedWire{requestFields: requestFields(*r)})
	}
	return json.Marshal(requestFields(*r))
}

func (r *Request) UnmarshalJSON(data []byte) error {
	var item queuedWire
	if err := json.Unmarshal(data, &item); err != nil {
		return err
	}
	if item.Phase == "queued" {
		*r = Request(item.requestFields)
		return nil
	}
	return json.Unmarshal(data, (*requestFields)(r))
}

func (a *nativeAPI) GetRequest(ctx context.Context, sequence hexutil.Uint64, height *hexutil.Uint64) (*Request, error) {
	view, closeView, err := a.openLedger(ctx, height)
	if err != nil {
		return nil, err
	}
	defer closeView()
	head, native, err := view.LedgerStateAt(ctx, heightOrLatest(view, height))
	if err != nil {
		return nil, err
	}
	db, err := view.ExecutionChain().StateAtContext(ctx, head.ExecutionRoot, new(big.Int).SetUint64(head.E))
	if err != nil {
		return nil, err
	}
	frozen := view.EstimateContext()
	header := view.ExecutionChain().GetHeader(head.ExecutionHash, head.E)
	if header == nil {
		return nil, storage.ErrHeaderUnavailable
	}
	allocated, err := execution.OpenRequestQueue(db, frozen, head.H, header.Time, native.ConsumedSequence)
	if err != nil || sequence == 0 || uint64(sequence) > allocated {
		return nil, err
	}
	item, err := execution.ReadInstalledRequest(db, frozen, &native, head.H, uint64(sequence))
	if err != nil {
		return nil, err
	}
	r := item.Record
	result := &Request{
		Phase: "consumed", RejectionReason: new(r.RejectionReason.String()), Head: head, ID: r.ID, Sequence: sequence, Kind: hexutil.Uint64(r.Kind), Status: hexutil.Uint64(r.Status),
		Applicant: common.Address(r.Applicant), Recipient: common.Address(r.Recipient), Entity: hexutil.Uint64(r.Entity), AmountGwei: hexutil.Uint64(r.Amount),
		MatureAt: hexutil.Uint64(r.MatureAt), EnqueueE: hexutil.Uint64(r.EnqueueE), AcceptedHeight: hexutil.Uint64(r.AcceptedHeight),
		AcceptedTime: hexutil.Uint64(r.AcceptedTime), QueuePosition: hexutil.Uint64(r.QueuePosition),
		PendingSinceH: hexutil.Uint64(r.PendingSinceH), ExpiresAtH: hexutil.Uint64(r.ExpiresAtH),
		AwaitingExpiryCleanup: r.Status == state.PendingKey && head.H >= r.ExpiresAtH,
	}
	if q := item.Queued; q != nil {
		result.Phase = "queued"
		result.RejectionReason = nil
		result.Original = &QueuedRequest{EnqueuedExecutionTime: hexutil.Uint64(q.EnqueuedExecutionTime), Instance: q.Instance, EnqueuedHeight: hexutil.Uint64(q.EnqueuedHeight), Beneficiary: q.Beneficiary, KeyID: q.KeyID}
		for i, v := range q.Values {
			result.Original.Values[i] = hexutil.Uint64(v)
		}
	}
	if r.Status == state.PendingKey {
		pending, err := native.PendingKeyRequest(uint64(sequence))
		if err != nil {
			return nil, err
		}
		result.PendingKeyID = new(common.Hash(pending.KeyID))
	}
	if d := item.Deposit; d != nil {
		result.DepositStatus = new(hexutil.Uint64(d.Status))
	}
	if fee := item.Fee; fee != nil {
		result.KeyRevealFee = feeResult(head, *fee)
	}
	return result, nil
}

type KeyRevealFee struct {
	Head          protocol.Head  `json:"head"`
	Payer         common.Address `json:"payer"`
	Refund        common.Address `json:"refund"`
	TipWei        *hexutil.Big   `json:"tipWei"`
	RefundableWei *hexutil.Big   `json:"refundableWei"`
	Status        hexutil.Uint64 `json:"status"`
}

func readKeyRevealFee(ctx context.Context, view InstalledView, head protocol.Head, sequence uint64) (*KeyRevealFee, error) {
	db, err := view.ExecutionChain().StateAtContext(ctx, head.ExecutionRoot, new(big.Int).SetUint64(head.E))
	if err != nil {
		return nil, err
	}
	record, err := execution.ReadKeyRevealFee(db, genesis.DepositEscrowAddress(), sequence)
	if err != nil || record.Status == execution.KeyRevealFeeMissing {
		return nil, err
	}
	return feeResult(head, record), nil
}

func feeResult(head protocol.Head, record execution.KeyRevealFeeRecord) *KeyRevealFee {
	return &KeyRevealFee{head, record.Payer, record.Refund, (*hexutil.Big)(record.TipWei.ToBig()), (*hexutil.Big)(record.RefundableWei.ToBig()), hexutil.Uint64(record.Status)}
}

// GetKeyRevealFee can read a queued fee before the request reaches the CL.
func (a *nativeAPI) GetKeyRevealFee(ctx context.Context, sequence hexutil.Uint64, height *hexutil.Uint64) (*KeyRevealFee, error) {
	view, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	head, err := view.InstalledHeadAt(heightOrLatest(view, height))
	if err != nil {
		return nil, err
	}
	return readKeyRevealFee(ctx, view, head, uint64(sequence))
}

type KeyRevealAdmission struct {
	Head                     protocol.Head  `json:"head"`
	CreationAuthorized       bool           `json:"creationAuthorized"`
	PendingCreationSequence  hexutil.Uint64 `json:"pendingCreationSequence"`
	PendingValidatorSequence hexutil.Uint64 `json:"pendingValidatorSequence"`
	PendingCount             hexutil.Uint64 `json:"pendingCount"`
}

func (a *nativeAPI) GetKeyRevealAdmission(ctx context.Context, applicant common.Address, height *hexutil.Uint64) (*KeyRevealAdmission, error) {
	view, closeView, err := a.openLedger(ctx, height)
	if err != nil {
		return nil, err
	}
	defer closeView()
	head, native, err := view.LedgerStateAt(ctx, heightOrLatest(view, height))
	if err != nil {
		return nil, err
	}
	creation, err := native.PendingCreationByApplicant(applicant)
	if err != nil {
		return nil, err
	}
	validator, err := native.PendingValidatorKey()
	if err != nil {
		return nil, err
	}
	count, err := native.PendingKeyCount()
	if err != nil {
		return nil, err
	}
	db, err := view.ExecutionChain().StateAtContext(ctx, head.ExecutionRoot, new(big.Int).SetUint64(head.E))
	if err != nil {
		return nil, err
	}
	var key [64]byte
	copy(key[12:32], applicant[:])
	key[63] = execution.HubCreationAuthorizedSlot
	authorized := db.GetState(genesis.RequestHubAddress(), crypto.Keccak256Hash(key[:]))
	if authorized != (common.Hash{}) && authorized != (common.Hash{31: 1}) {
		return nil, errors.New("invalid creation authorization")
	}
	return &KeyRevealAdmission{head, authorized[31] == 1, hexutil.Uint64(creation), hexutil.Uint64(validator), hexutil.Uint64(count)}, db.Error()
}

type ExecutionLimits struct {
	MinGasLimit              hexutil.Uint64 `json:"minGasLimit"`
	MaxGasLimit              hexutil.Uint64 `json:"maxGasLimit"`
	GasLimitBoundDivisor     hexutil.Uint64 `json:"gasLimitBoundDivisor"`
	MinTransactions          hexutil.Uint64 `json:"minTransactions"`
	MaxEncodedTransactions   hexutil.Uint64 `json:"maxEncodedTransactions"`
	MinCandidateBytes        hexutil.Uint64 `json:"minCandidateBytes"`
	MaxEncodedCandidateBytes hexutil.Uint64 `json:"maxEncodedCandidateBytes"`
	MaxEncodedTxBytes        hexutil.Uint64 `json:"maxEncodedTxBytes"`
	MaxRlpBlockBytes         hexutil.Uint64 `json:"maxRlpBlockBytes"`
}
type ExecutionConfig struct {
	CurrentGasLimit   hexutil.Uint64  `json:"currentGasLimit"`
	NextGasLimit      hexutil.Uint64  `json:"nextGasLimit"`
	TargetGasLimit    hexutil.Uint64  `json:"targetGasLimit"`
	MaxTransactions   hexutil.Uint64  `json:"maxTransactions"`
	MaxCandidateBytes hexutil.Uint64  `json:"maxCandidateBytes"`
	Limits            ExecutionLimits `json:"limits"`
}
type NativeConfig struct {
	ProductionSource                      *string         `json:"productionSource"`
	WinningSequencerIndex                 *hexutil.Uint64 `json:"winningSequencerIndex"`
	ExecutionTime                         hexutil.Uint64  `json:"executionTime"`
	ProtocolVersion                       hexutil.Uint64  `json:"protocolVersion"`
	Execution                             ExecutionConfig `json:"execution"`
	KeyRevealTimeout                      hexutil.Uint64
	Head                                  protocol.Head `json:"Head"`
	ValidatorAlgorithm                    uint16
	ValidatorOperator                     hexutil.Bytes
	ValidatorBeneficiary                  common.Address
	MemberCount                           hexutil.Uint64   `json:"memberCount"`
	MaxSequencers                         hexutil.Uint64   `json:"maxSequencers"`
	LastSequencerIndex                    *hexutil.Uint64  `json:"lastSequencerIndex"`
	RegisteredSequencerIndices            []hexutil.Uint64 `json:"registeredSequencerIndices"`
	ActiveSequencerIndices                []hexutil.Uint64 `json:"activeSequencerIndices"`
	AuctionHeight                         *hexutil.Uint64  `json:"auctionHeight"`
	AuctionID                             *common.Hash     `json:"auctionId"`
	OpenTime                              *hexutil.Uint64  `json:"openTime"`
	MinBondGwei                           hexutil.Uint64   `json:"minBondGwei"`
	MaxBidGwei                            hexutil.Uint64   `json:"maxBidGwei"`
	MaxBondGwei                           hexutil.Uint64   `json:"maxBondGwei"`
	MaxBondBoostBPS                       hexutil.Uint64   `json:"maxBondBoostBPS"`
	SlashBPS                              hexutil.Uint64   `json:"slashBPS"`
	JailSeconds                           hexutil.Uint64   `json:"jailSeconds"`
	FixedRewardGwei, MaturityDelaySeconds hexutil.Uint64
}

// GetNativeConfig returns the committed roles and economic parameters governing the successor.
func (a *nativeAPI) GetNativeConfig(ctx context.Context, height *hexutil.Uint64) (*NativeConfig, error) {
	node, closeView, err := a.openState(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	head, native, err := node.NativeStateAt(heightOrLatest(node, height))
	if err != nil {
		return nil, err
	}
	key, err := node.PublicKey(native.ValidatorKey)
	if err != nil {
		return nil, err
	}
	header, err := node.ExecutionChain().InstalledHeader(head.E)
	if err != nil {
		return nil, err
	}
	if header == nil || header.Hash() != head.ExecutionHash {
		return nil, execution.HistoryUnavailable("execution header", "E", head.E)
	}
	next, err := native.Execution.NextGasLimit(header.GasLimit)
	if err != nil {
		return nil, err
	}
	policy := ExecutionConfig{
		CurrentGasLimit:   hexutil.Uint64(header.GasLimit),
		NextGasLimit:      hexutil.Uint64(next),
		TargetGasLimit:    hexutil.Uint64(native.Execution.TargetGasLimit),
		MaxTransactions:   hexutil.Uint64(native.Execution.MaxTransactions),
		MaxCandidateBytes: hexutil.Uint64(native.Execution.MaxCandidateBytes),
		Limits: ExecutionLimits{
			MinGasLimit:              hexutil.Uint64(protocol.MinGasLimit),
			MaxGasLimit:              hexutil.Uint64(params.MaxGasLimit),
			GasLimitBoundDivisor:     hexutil.Uint64(params.GasLimitBoundDivisor),
			MinTransactions:          hexutil.Uint64(protocol.MinTransactions),
			MaxEncodedTransactions:   hexutil.Uint64(protocol.MaxCandidateTransactions),
			MinCandidateBytes:        hexutil.Uint64(protocol.MinCandidateBytes),
			MaxEncodedCandidateBytes: hexutil.Uint64(protocol.MaxCandidateBytes),
			MaxEncodedTxBytes:        hexutil.Uint64(protocol.MaxEncodedTxBytes),
			MaxRlpBlockBytes:         hexutil.Uint64(params.MaxBlockSize),
		},
	}
	result := &NativeConfig{ExecutionTime: hexutil.Uint64(header.Time), ProtocolVersion: hexutil.Uint64(node.EstimateContext().Schedule.VersionAt(header.Time)), Execution: policy, Head: head, KeyRevealTimeout: hexutil.Uint64(native.KeyRevealTimeout), ValidatorAlgorithm: native.ValidatorKey.Algorithm, ValidatorOperator: key, ValidatorBeneficiary: common.Address(native.Validator),
		MemberCount: hexutil.Uint64(len(native.Registered)), MaxSequencers: protocol.MaxSequencers,
		RegisteredSequencerIndices: make([]hexutil.Uint64, len(native.Registered)),
		MinBondGwei:                hexutil.Uint64(native.MinBond), MaxBidGwei: hexutil.Uint64(native.MaxBid), MaxBondGwei: hexutil.Uint64(native.MaxBondGwei), MaxBondBoostBPS: hexutil.Uint64(native.MaxBondBoostBPS),
		FixedRewardGwei: hexutil.Uint64(native.FixedReward), SlashBPS: hexutil.Uint64(native.SlashBPS), JailSeconds: hexutil.Uint64(native.JailSeconds), MaturityDelaySeconds: hexutil.Uint64(native.Delay)}
	if native.HasSequencerIndex {
		result.LastSequencerIndex = new(hexutil.Uint64(native.LastSequencerIndex))
	}
	for i, index := range native.Registered {
		result.RegisteredSequencerIndices[i] = hexutil.Uint64(index)
	}
	if head.H == 0 {
		return result, nil
	}
	return result.withProduction(node)
}

// Eligibility and the winning index describe the parent at build time.
// Registry fields in the same reply describe the installed post-state.
func (result *NativeConfig) withProduction(node InstalledView) (*NativeConfig, error) {
	head := result.Head
	replay, err := node.InstalledReplay(head.H)
	if err != nil {
		return nil, err
	}
	parent, prior, err := node.NativeStateAt(head.H - 1)
	if err != nil {
		return nil, err
	}
	if replay.BuildContext().Height != head.H || replay.BuildContext().Parent != parent || replay.Header.ConsensusRoot != head.ConsensusRoot || replay.Header.ExecutionHash != head.ExecutionHash {
		return nil, errors.New("installed build context differs from queried history")
	}
	c := replay.BuildContext()
	result.ExecutionTime = hexutil.Uint64(c.ExecutionTime)
	result.ProtocolVersion = hexutil.Uint64(c.ProtocolVersion)
	active, err := prior.Eligible(c.OpenTime)
	if err != nil {
		return nil, err
	}
	if (len(active) == 0) != replay.IsValidator() {
		return nil, errors.New("installed producer differs from parent eligibility")
	}
	if a, ok := replay.Auction(); !ok {
		result.ProductionSource = new("validator")
	} else {
		result.ProductionSource = new("auction")
		result.WinningSequencerIndex = new(hexutil.Uint64(a.Winner.Bid.SequencerIndex))
		id, err := a.Open.AuctionID()
		if err != nil {
			return nil, err
		}
		if id != a.Selection.AuctionID {
			return nil, errors.New("installed Selection refers to a different Open")
		}
		result.AuctionID = &id
		result.AuctionHeight = new(hexutil.Uint64(head.H))
	}
	result.OpenTime = new(hexutil.Uint64(replay.BuildContext().OpenTime))

	result.ActiveSequencerIndices = make([]hexutil.Uint64, len(active))
	for i, index := range active {
		result.ActiveSequencerIndices[i] = hexutil.Uint64(index)
	}
	return result, nil
}

func (a *nativeAPI) GetSystemCalls(ctx context.Context, height hexutil.Uint64) (*execution.SystemCalls, error) {
	view, closeView, err := a.openReplay(ctx)
	if err != nil {
		return nil, err
	}
	defer closeView()
	return view.SystemCalls(ctx, uint64(height))
}

type KeyUsage struct {
	Head           protocol.Head   `json:"head"`
	KeyID          common.Hash     `json:"keyId"`
	InUse          bool            `json:"inUse"`
	Role           *string         `json:"role"`
	SequencerIndex *hexutil.Uint64 `json:"sequencerIndex"`
}

// GetKeyUsage checks current bindings at one installed height, including exited members.
func (a *nativeAPI) GetKeyUsage(ctx context.Context, id common.Hash, height *hexutil.Uint64) (*KeyUsage, error) {
	if id == (common.Hash{}) {
		return nil, invalidParams("zero KeyID")
	}
	view, closeView, err := a.openLedger(ctx, height)
	if err != nil {
		return nil, err
	}
	defer closeView()
	head, native, err := view.LedgerStateAt(ctx, heightOrLatest(view, height))
	if err != nil {
		return nil, err
	}
	result := &KeyUsage{Head: head, KeyID: id}
	if native.ValidatorKey.KeyID == protocol.Hash(id) {
		result.InUse = true
		result.Role = new("validator")
		return result, nil
	}
	index, found, err := native.SequencerByKey(protocol.Hash(id))
	if err != nil {
		return nil, err
	}
	if found {
		result.InUse = true
		result.Role = new("sequencer")
		result.SequencerIndex = new(hexutil.Uint64(index))
	}
	return result, nil
}
