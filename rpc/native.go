package rpc

import (
	"context"
	"errors"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

type nativeAPI struct {
	openState func() (InstalledView, func())
	read      func() InstalledView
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

func (a *nativeAPI) GetSettlementHeads() (SettlementHeads, error) {
	node := a.read()
	v, err := node.SettlementView()
	if err != nil {
		return SettlementHeads{}, err
	}
	heads := SettlementHeads{Local: node.Head(), SettlementView: v}
	if h := v.ExecutionAnchor(true); h != nil {
		heads.ExecutionTags.Finalized = &ExecutionTag{Number: hexutil.Uint64(h.E), Hash: h.ExecutionHash}
	}
	if h := v.ExecutionAnchor(false); h != nil {
		source := "safeSettlement"
		if h == v.Finalized {
			source = "finalizedSettlement"
		}
		heads.ExecutionTags.Safe = &ExecutionTag{Number: hexutil.Uint64(h.E), Hash: h.ExecutionHash, Source: source}
	}
	return heads, nil
}

func (a *nativeAPI) GetCommonHead(height *hexutil.Uint64) (*protocol.Head, error) {
	node := a.read()
	target := heightOrLatest(node, height)
	if target > node.Head().H {
		return nil, nil
	}
	head, err := node.InstalledHeadAt(target)
	return &head, err
}

// GetSignedRecord returns the exact installed SSZ bytes, including the signed
// result, auction inputs, recovery decision and execution commitments.
func (a *nativeAPI) GetSignedRecord(height hexutil.Uint64) (hexutil.Bytes, error) {
	node := a.read()
	return node.InstalledRecord(uint64(height))
}

// GetReplayRecord returns the canonical unsigned inputs of an installed height.
func (a *nativeAPI) GetReplayRecord(height hexutil.Uint64) (hexutil.Bytes, error) {
	record, err := a.read().InstalledReplay(uint64(height))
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
	EverQualified      bool           `json:"everQualified"`
	Permission         bool           `json:"permission"`
	SlashRestricted    bool           `json:"slashRestricted"`
	Exiting            bool           `json:"exiting"`
	Exited             bool           `json:"exited"`
}

func (a *nativeAPI) GetSequencer(index hexutil.Uint64, height *hexutil.Uint64) (*Sequencer, error) {
	node, closeView := a.openState()
	defer closeView()
	head, native, err := node.NativeStateAt(heightOrLatest(node, height))
	if err != nil {
		return nil, err
	}
	m, ok := native.Members[uint64(index)]
	if !ok {
		return nil, nil
	}
	key, err := node.PublicKey(m.Key)
	if err != nil {
		return nil, err
	}
	pending, err := native.PendingRotationBySequencer(uint64(index))
	if err != nil {
		return nil, err
	}
	return &Sequencer{Head: head, OperatorAlgorithm: m.Key.Algorithm, Operator: key, Owner: common.Address(m.Owner), Beneficiary: common.Address(m.Beneficiary), Nominee: common.Address(m.Nominee), NominationSequence: hexutil.Uint64(m.RequestSequence), PendingKeySequence: hexutil.Uint64(pending), CreatedAt: hexutil.Uint64(m.CreationHeight), ActiveGwei: hexutil.Uint64(m.ActiveGwei), PendingGwei: hexutil.Uint64(m.PendingGwei), JailUntil: hexutil.Uint64(m.JailUntil), EverQualified: m.EverQualified, Permission: m.Permission, SlashRestricted: m.SlashRestricted, Exiting: m.Exiting, Exited: m.Exited}, nil
}

type Custody struct {
	Head                protocol.Head  `json:"head"`
	BondGwei            hexutil.Uint64 `json:"bondGwei"`
	RewardPoolGwei      hexutil.Uint64 `json:"rewardPoolGwei"`
	PendingPenaltyGwei  hexutil.Uint64 `json:"pendingPenaltyGwei"`
	UnpaidPrincipalGwei hexutil.Uint64 `json:"unpaidPrincipalGwei"`
}

func (a *nativeAPI) GetCustody(height *hexutil.Uint64) (*Custody, error) {
	node, closeView := a.openState()
	defer closeView()
	head, native, err := node.NativeStateAt(heightOrLatest(node, height))
	if err != nil {
		return nil, err
	}
	c := native.Custody
	return &Custody{head, hexutil.Uint64(c.BondGwei), hexutil.Uint64(c.RewardPoolGwei), hexutil.Uint64(c.PendingPenaltyGwei), hexutil.Uint64(c.UnpaidPrincipalGwei)}, nil
}

func (a *nativeAPI) GetPublishedAnchor(height hexutil.Uint64, executionHash common.Hash) (*protocol.SourcePublication, error) {
	node := a.read()
	return node.PublishedAnchorAt(uint64(height), executionHash)
}

func (a *nativeAPI) GetDAFeeConfig(height *hexutil.Uint64) (*protocol.DAFeeConfig, error) {
	node, closeView := a.openState()
	defer closeView()
	return node.DAFeeConfig(heightOrLatest(node, height))
}

func heightOrLatest(node InstalledView, height *hexutil.Uint64) uint64 {
	if height != nil {
		return uint64(*height)
	}
	return node.Head().H
}

type Request struct {
	PendingKeyID                                     *common.Hash  `json:"pendingKeyId,omitempty"`
	KeyRevealFee                                     *KeyRevealFee `json:"keyRevealFee,omitempty"`
	Head                                             protocol.Head
	ID                                               common.Hash
	Sequence, Entity, AmountGwei, MatureAt, EnqueueE hexutil.Uint64
	AcceptedHeight, AcceptedTime, QueuePosition      hexutil.Uint64
	Kind, Status                                     hexutil.Uint64
	Applicant, Recipient                             common.Address
}

func (a *nativeAPI) GetRequest(ctx context.Context, sequence hexutil.Uint64, height *hexutil.Uint64) (*Request, error) {
	view, closeView := a.openState()
	defer closeView()
	head, native, err := view.LedgerStateAt(ctx, heightOrLatest(view, height))
	if err != nil {
		return nil, err
	}
	r, ok := native.Request(uint64(sequence))
	if !ok {
		return nil, native.Tree.Err()
	}
	var pendingID *common.Hash
	if r.Status == state.PendingKey {
		pending, err := native.PendingKeyRequest(uint64(sequence))
		if err != nil {
			return nil, err
		}
		id := common.Hash(pending.KeyID)
		pendingID = &id
	}
	var fee *KeyRevealFee
	if (protocol.HubRequest{Kind: r.Kind}).KeyRequest() {
		fee, err = readKeyRevealFee(ctx, view, head, uint64(sequence))
		if err != nil {
			return nil, err
		}
		if fee == nil {
			return nil, errors.New("key request has no authenticated fee record")
		}
	}
	return &Request{PendingKeyID: pendingID, KeyRevealFee: fee, Head: head, ID: r.ID, Sequence: sequence, Entity: hexutil.Uint64(r.Entity), AmountGwei: hexutil.Uint64(r.Amount), MatureAt: hexutil.Uint64(r.MatureAt), EnqueueE: hexutil.Uint64(r.EnqueueE),
		AcceptedHeight: hexutil.Uint64(r.AcceptedHeight), AcceptedTime: hexutil.Uint64(r.AcceptedTime), QueuePosition: hexutil.Uint64(r.QueuePosition), Kind: hexutil.Uint64(r.Kind), Status: hexutil.Uint64(r.Status), Applicant: common.Address(r.Applicant), Recipient: common.Address(r.Recipient)}, nil
}

type KeyRevealFee struct {
	Head     protocol.Head  `json:"head"`
	Payer    common.Address `json:"payer"`
	Refund   common.Address `json:"refund"`
	DAFeeWei *hexutil.Big   `json:"daFeeWei"`
	TipWei   *hexutil.Big   `json:"tipWei"`
	Status   hexutil.Uint64 `json:"status"`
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
	return &KeyRevealFee{head, record.Payer, record.Refund, (*hexutil.Big)(record.DAFeeWei.ToBig()), (*hexutil.Big)(record.TipWei.ToBig()), hexutil.Uint64(record.Status)}, nil
}

// GetKeyRevealFee can read a queued fee before the request reaches the CL.
func (a *nativeAPI) GetKeyRevealFee(ctx context.Context, sequence hexutil.Uint64, height *hexutil.Uint64) (*KeyRevealFee, error) {
	view, closeView := a.openState()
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
	view, closeView := a.openState()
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
	const creationAuthorizedSlot = 7
	var key [64]byte
	copy(key[12:32], applicant[:])
	key[63] = creationAuthorizedSlot
	authorized := db.GetState(genesis.RequestHubAddress(), crypto.Keccak256Hash(key[:]))
	if authorized != (common.Hash{}) && authorized != (common.Hash{31: 1}) {
		return nil, errors.New("invalid creation authorization")
	}
	return &KeyRevealAdmission{head, authorized[31] == 1, hexutil.Uint64(creation), hexutil.Uint64(validator), hexutil.Uint64(count)}, db.Error()
}

type KeyRevealQuote struct {
	ParentBlockID     common.Hash    `json:"parentBlockId"`
	Height            hexutil.Uint64 `json:"height"`
	ProtocolProfile   common.Hash    `json:"protocolProfile"`
	ExecutionProfile  common.Hash    `json:"executionProfile"`
	KeyRevealDAGas    hexutil.Uint64 `json:"keyRevealDAGas"`
	DAGasPrice        hexutil.Uint64 `json:"daGasPrice"`
	KeyRevealDAFeeWei *hexutil.Big   `json:"keyRevealDAFeeWei"`
}

func (a *nativeAPI) GetKeyRevealQuote() (*KeyRevealQuote, error) {
	view, closeView := a.openState()
	defer closeView()
	height := view.Head().H
	if height == math.MaxUint64 {
		return nil, errors.New("next consensus height overflows")
	}
	quote, err := view.NextDAQuote(height)
	if err != nil || quote == nil {
		return nil, err
	}
	fee, err := execution.KeyRevealFee(uint256.NewInt(quote.PriceWei))
	if err != nil {
		return nil, err
	}
	return &KeyRevealQuote{quote.Source.Head.BlockID, hexutil.Uint64(height + 1), quote.ProtocolProfile, quote.ExecutionProfile, execution.KeyRevealDAGas, hexutil.Uint64(quote.PriceWei), (*hexutil.Big)(fee.ToBig())}, nil
}

type BeneficiaryReward struct {
	Head                                   protocol.Head
	TotalGwei, ReservedGwei, AvailableGwei *hexutil.Big
}

// Index zero selects validator bids. Positive indices select sequencer rewards.
func (a *nativeAPI) GetBeneficiaryReward(ctx context.Context, index hexutil.Uint64, beneficiary common.Address, height *hexutil.Uint64) (*BeneficiaryReward, error) {
	view, closeView := a.openState()
	defer closeView()
	head, native, err := view.LedgerStateAt(ctx, heightOrLatest(view, height))
	if err != nil {
		return nil, err
	}
	kind := state.SequencerRewardClaimable
	if index == 0 {
		kind = state.ValidatorBidClaimable
	}
	reward, _, err := native.Tree.Get(state.RewardKey{Index: uint64(index), Kind: kind, Beneficiary: state.Address(beneficiary)})
	if err != nil {
		return nil, err
	}
	total, reserved := reward.Total.ToBig(), reward.Reserved.ToBig()
	return &BeneficiaryReward{head, (*hexutil.Big)(total), (*hexutil.Big)(reserved), (*hexutil.Big)(new(big.Int).Sub(total, reserved))}, nil
}

type NativeConfig struct {
	Head                                                          protocol.Head
	ValidatorAlgorithm                                            uint16
	ValidatorOperator                                             hexutil.Bytes
	ValidatorBeneficiary                                          common.Address
	MemberCount, MinBondGwei, MaxBidGwei                          hexutil.Uint64
	FixedRewardGwei, SlashGwei, JailSeconds, MaturityDelaySeconds hexutil.Uint64
}

// GetNativeConfig returns the committed roles and economic parameters governing the successor.
func (a *nativeAPI) GetNativeConfig(height *hexutil.Uint64) (*NativeConfig, error) {
	node, closeView := a.openState()
	defer closeView()
	head, native, err := node.NativeStateAt(heightOrLatest(node, height))
	if err != nil {
		return nil, err
	}
	key, err := node.PublicKey(native.ValidatorKey)
	if err != nil {
		return nil, err
	}
	return &NativeConfig{Head: head, ValidatorAlgorithm: native.ValidatorKey.Algorithm, ValidatorOperator: key, ValidatorBeneficiary: common.Address(native.Validator),
		MemberCount: hexutil.Uint64(len(native.Members)), MinBondGwei: hexutil.Uint64(native.MinBond), MaxBidGwei: hexutil.Uint64(native.MaxBid),
		FixedRewardGwei: hexutil.Uint64(native.FixedReward), SlashGwei: hexutil.Uint64(native.SlashGwei), JailSeconds: hexutil.Uint64(native.JailSeconds), MaturityDelaySeconds: hexutil.Uint64(native.Delay)}, nil
}

func (a *nativeAPI) GetSystemCalls(ctx context.Context, height hexutil.Uint64) (*execution.SystemCalls, error) {
	view, closeView := a.openState()
	defer closeView()
	return view.SystemCalls(ctx, uint64(height))
}
