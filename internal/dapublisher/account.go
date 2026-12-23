package dapublisher

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/txmanager"
)

var errViewChanged = errors.New("L1 observation advanced")

type Configuration struct {
	Indexed                                                                                             bool
	BalanceWarningWei                                                                                   *big.Int
	Domain                                                                                              txmanager.Domain
	JournalRoot, RPC, Network, Route, ArchiveConfig, Prepared, TaskDirectory, StatusFile, MetricsListen string
	KeystoreFile, PasswordFile, KMSKeyARN                                                               string
	DailyBudgetWei, MinBalanceWei                                                                       *big.Int
	Recovery                                                                                            txmanager.RecoveryConfig
}

type Permission struct {
	Indexed                                                                    bool
	Authorization                                                              common.Hash
	Expires                                                                    time.Time
	GasLimit                                                                   uint64
	FeeCapWei, TipCapWei, BlobFeeCapWei, MaxNetworkFeeWei, CumulativeBudgetWei *big.Int
	AllowAutoReplace, AllowRebroadcast, AllowDuplicateSpend                    bool
	Target                                                                     da.SettlementTarget
	FirstGroup, LastGroup                                                      *uint32
}

type Task struct {
	BatchID    common.Hash
	GroupIndex uint32

	All bool
}

type intake struct {
	Task
	State string
}

// The account owns the connection, durable nonce coordinator and long-lived
// scan progress. Selection and spending authority never live on this object.
type account struct {
	Configuration
	source                 prepared.Source
	live                   *prepared.Live
	wake                   <-chan struct{}
	readView               func(context.Context) (settlementView, error)
	permit                 string
	client                 *ethclient.Client
	manager                *txmanager.Manager
	archive                func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error)
	progress               progress
	intake                 *intake
	watchAfter, queueAfter string
}

// An observer persists watches and checks existing liabilities. The account
// alone owns the signer, spending permission, submission and archive hook.
type observationJournal interface {
	Task(string) ([]byte, error)
	SaveTask(string, []byte) error
	SaveTrackedTasks(...txmanager.TrackedTask) error
	Record(uint64) (txmanager.Record, error)
	CheckpointEthereumFinality(context.Context, txmanager.View) (uint64, error)
}

type carrierReader interface {
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	TransactionByHash(context.Context, common.Hash) (*types.Transaction, bool, error)
	TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error)
	FilterLogs(context.Context, ethereum.FilterQuery) ([]types.Log, error)
	CallContractAtHash(context.Context, ethereum.CallMsg, common.Hash) ([]byte, error)
}

type publicationReader struct {
	client  carrierReader
	source  prepared.Source
	view    settlementView
	policy  txmanager.Policy
	journal observationJournal
}

func (a *publicationRound) reader() publicationReader {
	r := publicationReader{client: a.client, view: a.view}
	if a.source != nil || a.Prepared != "" {
		r.source = a.preparedSource()
	}
	if a.manager != nil {
		r.journal, r.policy = a.manager, a.manager.Policy
	}
	return r
}

type publicationRound struct {
	*account
	view         settlementView
	confirmation *confirmationProgress
	plan         *selectionPlan
	reported     *publicationObservation
	result       *publicationResult
}

type observationMode uint8

const (
	primary observationMode = iota
	observeOnly
	rotating
	operator
)

type positionCheck struct {
	publicationReader
	task *publicationObservation
	mode observationMode
}

// The record is the liability returned by reconciliation, including any
// earlier signed versions. Only the chosen position receives an action.
type publicationAction struct {
	nonce     uint64
	record    txmanager.Record
	operation txmanager.Operation
	*publicationRound
	task                     *publicationObservation
	selection                *selectionPlan
	action                   txmanager.Action
	signatureOnly, duplicate bool
}

func (a *publicationAction) submission() txmanager.Submission {
	s := txmanager.Submission{Manager: a.manager, Authorize: a.authorize}
	if archive := a.archive; archive != nil {
		s.BeforeBroadcast = func(ctx context.Context, tx *types.Transaction) (txmanager.View, error) {
			return archive(a, ctx, tx)
		}
	}
	return s
}

func (a *publicationRound) sample(ctx context.Context) error {
	if a.readView != nil {
		v, err := a.readView(ctx)
		if err != nil {
			return err
		}
		a.view = v
	} else {
		h, err := a.client.HeaderByNumber(ctx, nil)
		if err != nil {
			return err
		}
		a.view.Head = h
	}
	if a.Domain.Genesis != a.view.GenesisHash || a.Domain.ChainID.String() != a.view.ChainID {
		return errors.New("account and settlement domain differ")
	}
	_, err := a.view.verifySigningEndpoint(ctx, a.client)
	return err
}

func (a *account) workingKey() signing.WorkingKey {
	return signing.WorkingKey{Sender: a.Domain.Sender, KeystoreFile: a.KeystoreFile, PasswordFile: a.PasswordFile, KMSKeyARN: a.KMSKeyARN}
}

func (a *publicationRound) open(ctx context.Context, init bool) error {
	if a.Domain.Validate() != nil || !a.Domain.AllowReorg || a.Domain.GenesisHeight != 0 || a.JournalRoot == "" || a.RPC == "" {
		return errors.New("invalid Ethereum account configuration")
	}
	policy, err := a.Recovery.Policy(true)
	if err != nil {
		return err
	}
	a.client, err = policy.Dial(ctx, a.RPC)
	if err != nil {
		return err
	}
	if init {
		if err = a.sample(ctx); err != nil {
			return err
		}
		return txmanager.Initialize(ctx, a.JournalRoot, a.Domain, a.client, txmanager.View{Block: a.view.Head})
	}
	var key txmanager.Backend
	if a.permit != "" {
		k := a.workingKey()
		if err = k.Validate(); err != nil {
			return err
		}
		if a.Indexed {
			if _, err = dastore.Open(ctx, a.ArchiveConfig); err != nil {
				return fmt.Errorf("publication archive configuration: %w", err)
			}
		}
		key = k
	}
	m, err := txmanager.Open(a.JournalRoot, a.Domain, a.client, key)
	if err != nil {
		return err
	}
	a.manager = m
	if err = m.ConfigurePublication(a.Indexed); err != nil {
		return err
	}
	m.Policy = policy
	a.archive = (*publicationAction).archiveAndResample
	return nil
}

func (a *publicationAction) archiveAndResample(ctx context.Context, tx *types.Transaction) (txmanager.View, error) {
	archive, err := dastore.Open(ctx, a.ArchiveConfig)
	if err == nil {
		err = a.archivePublication(ctx, archive, tx)
	}
	if err != nil {
		return txmanager.View{}, errors.Join(txmanager.ErrArchive, err)
	}

	return a.publicationView(ctx)
}

// Keep the observation round pinned. In particular, the authenticated Gloas
// execution head can differ from the signing RPC's latest block.
func (a *publicationRound) publicationView(ctx context.Context) (txmanager.View, error) {
	latest := publicationRound{account: a.account, view: a.view}
	if err := latest.sample(ctx); err != nil {
		a.progress.Known = false
		return txmanager.View{}, err
	}
	if latest.view.SettlementTarget != a.view.SettlementTarget || latest.view.Network != a.view.Network || a.Indexed && latest.view.Anchor != a.view.Anchor {
		return txmanager.View{}, errViewChanged
	}
	return txmanager.View{Block: latest.view.Head}, nil
}

// Carrier verification and optional registration reads can span several
// blocks. Reuse their result only on a canonical extension with unchanged
// coverage and nonce. The signer and broadcaster still recheck authorization.
func (a *publicationAction) refreshForSpend(ctx context.Context, nonce uint64, mask *big.Int) error {
	current, err := a.publicationView(ctx)
	if err != nil {
		return err
	}
	previous := a.view.Head
	if current.Block.Hash() == previous.Hash() {
		return nil
	}
	if current.Block.Number.Cmp(previous.Number) <= 0 {
		return errViewChanged
	}
	if err := a.reader().checkCanonical(ctx, previous.Number.Uint64(), previous.Hash()); err != nil {
		return err
	}
	next, err := a.manager.Reconcile(ctx, current)
	if err != nil {
		return err
	}
	if next != nonce {
		return errViewChanged
	}
	coverage, err := a.reader().bitmap(ctx, a.task, current.Block)
	if err != nil {
		return err
	}
	if coverage.Cmp(mask) != 0 {
		return errViewChanged
	}
	a.view.Head = current.Block
	return a.checkCapacity()
}

func (a *account) close() {
	if a.manager != nil {
		_ = a.manager.Close()
	}
	if a.client != nil {
		a.client.Close()
	}
}

func (a *publicationAction) permission() (Permission, error) {
	return a.permissionFor(&a.task.GroupIndex)
}

func (p Permission) covers(index uint32) bool { return index >= *p.FirstGroup && index <= *p.LastGroup }

var errPermission = errors.New("invalid publication permission or group")

func (a *publicationRound) permissionFor(index *uint32) (Permission, error) {
	p, err := jsonfile.Strict[Permission](a.permit)
	if err != nil {
		return p, errors.Join(errPermission, err)
	}
	if p.Indexed != a.Indexed || p.Authorization == (common.Hash{}) || !time.Now().Before(p.Expires) || p.Target != a.view.SettlementTarget || p.FirstGroup == nil || p.LastGroup == nil || *p.LastGroup >= da.MaxGroups || *p.LastGroup < *p.FirstGroup || index != nil && !p.covers(*index) || p.GasLimit == 0 {
		return p, errPermission
	}
	for _, v := range []*big.Int{p.FeeCapWei, p.TipCapWei, p.BlobFeeCapWei, p.MaxNetworkFeeWei, p.CumulativeBudgetWei, a.DailyBudgetWei, a.MinBalanceWei} {
		if v == nil || v.Sign() < 0 {
			return p, fmt.Errorf("%w: missing or negative publication budget", errPermission)
		}
	}
	return p, nil
}

func (a *publicationAction) authorize(ctx context.Context, v txmanager.View, i txmanager.Intent, tx *types.Transaction) (*txmanager.SpendingApproval, error) {
	p, err := a.permission()
	if err != nil {
		return nil, err
	}
	o := a.task
	if i.Authorization != p.Authorization || i.Publication == nil || i.Publication.Target != p.Target.Key() || i.Publication.BatchID != o.BatchID || !o.matches(i.Publication) || !slices.Equal(i.Publication.VersionedHashes, tx.BlobHashes()) || i.Publication.Network != o.Network || tx.Type() != types.BlobTxType || *tx.To() != p.Target.Address || tx.Value().Sign() != 0 {
		return nil, fmt.Errorf("%w: publication exceeds permission", errPermission)
	}
	if tx.Gas() > p.GasLimit || tx.GasTipCap().Cmp(p.TipCapWei) > 0 || tx.GasFeeCap().Cmp(p.FeeCapWei) > 0 || tx.BlobGasFeeCap().Cmp(p.BlobFeeCapWei) > 0 {
		return nil, txmanager.ErrFeeCap
	}
	if !a.manual() && !a.action.Permitted(p.AllowRebroadcast, p.AllowAutoReplace) {
		return nil, fmt.Errorf("%w: publication recovery permission revoked", errPermission)
	}
	if _, err = o.frozenPublication(tx); err != nil {
		return nil, err
	}
	// TxManager repeats authorization after opening the signer. An ancestor
	// can still be canonical after a revocation. Reconcile a new round if
	// the authenticated view moved before committing this request.
	current, err := a.publicationView(ctx)
	if err != nil {
		return nil, err
	}
	head := current.Block
	if head.Hash() != v.Block.Hash() {
		return nil, errViewChanged
	}
	mask, err := a.reader().bitmap(ctx, o, head)
	if err != nil {
		return nil, err
	}
	if err := a.authorizeSource(ctx, head, p, i, tx.Nonce(), mask); err != nil {
		return nil, err
	}
	if err := a.checkCoverage(ctx, head, p, tx.Nonce(), isCompact(tx), mask); err != nil {
		return nil, err
	}
	if !a.manual() && head.Hash() != a.view.Head.Hash() {
		blob, err := a.client.BlobBaseFee(ctx)
		if err != nil {
			return nil, err
		}
		if head.BaseFee.Cmp(tx.GasFeeCap()) > 0 || blob.Cmp(tx.BlobGasFeeCap()) > 0 {
			// Let a single-group publisher replan at the new prices too.
			if p.AllowAutoReplace {
				return nil, errors.Join(errViewChanged, txmanager.ErrFeeCap)
			}
			return nil, txmanager.ErrFeeCap
		}
	}
	balance, err := a.client.BalanceAtHash(ctx, a.Domain.Sender, head.Hash())
	if err != nil {
		return nil, err
	}
	cost := tx.Cost()
	if cost.Cmp(p.MaxNetworkFeeWei) > 0 {
		return nil, txmanager.ErrBudget
	}
	if balance.Cmp(cost) < 0 {
		return nil, txmanager.ErrBalance
	}
	if err := a.checkPublicationGas(ctx, head, tx); err != nil {
		return nil, err
	}
	return &txmanager.SpendingApproval{Expires: p.Expires, Balance: balance, MinimumBalance: a.MinBalanceWei, Daily: a.DailyBudgetWei, Cumulative: p.CumulativeBudgetWei}, nil
}

// Local full-call floors include the proxy, cold first write, registration
// event and upgrade search. See the paired reorg receipts in M5.
const (
	osakaRegistrationGas     uint64 = 300_000
	amsterdamRegistrationGas uint64 = 400_000
)

func (a *publicationAction) checkPublicationGas(ctx context.Context, head *types.Header, tx *types.Transaction) error {
	// Estimation can clamp the gas allowance without rejecting the supplied
	// limit. Blob replacements must retain this exact signed limit.
	rules := a.view.Chain.Rules(head.Number, head.Difficulty.Sign() == 0, head.Time)
	if err := core.CheckGasLimitCap(tx.Gas(), rules); err != nil {
		return err
	}
	if tx.Gas() > head.GasLimit {
		return txpool.ErrGasLimit
	}
	// The publication permission already requires zero value.
	if _, _, err := core.CheckIntrinsicGas(tx.Data(), tx.AccessList(), nil, a.Domain.Sender, tx.To(), common.U2560, tx.Gas(), rules, false); err != nil {
		return err
	}
	if a.signatureOnly {
		// A lost response can be recovered above the frozen fee caps.
		// Sending still requires simulation at the signed fees.
		return nil
	}
	gas, err := a.client.EstimateGasAtBlockHash(ctx, ethereum.CallMsg{
		From: a.Domain.Sender, To: tx.To(), Data: tx.Data(), Gas: tx.Gas(), AccessList: tx.AccessList(),
		GasTipCap: tx.GasTipCap(), GasFeeCap: tx.GasFeeCap(), BlobGasFeeCap: tx.BlobGasFeeCap(), BlobHashes: tx.BlobHashes(),
	}, head.Hash())
	if err != nil {
		return err
	}
	if gas > tx.Gas() {
		return fmt.Errorf("estimated gas %d exceeds publication gas limit %d", gas, tx.Gas())
	}
	return nil
}

func (a *publicationAction) checkCoverage(ctx context.Context, head *types.Header, p Permission, nonce uint64, compact bool, mask *big.Int) error {
	o := a.task
	a.duplicate = false
	if compact {
		if mask.Sign() == 0 {
			return errRegistrationMissing
		}
		if o.Nonce == nil || *o.Nonce != nonce {
			// The manager calls the authorizer again after journaling, including
			// after archive confirmation. Only an unfrozen candidate needs eligibility.
			if _, err := a.manager.Record(nonce); errors.Is(err, pebble.ErrNotFound) {
				if !a.compactEvidence(ctx, nonce, head, mask) {
					return errViewChanged
				}
			} else if err != nil {
				return err
			}
		}
	}
	if !o.covered(mask) {
		if a.action == txmanager.ActionResumeSigning && !a.signatureOnly {
			return errors.New("signing recovery requires verified external coverage")
		}
		return nil
	}
	if !a.manual() {
		return errViewChanged
	}
	receipt, err := a.reader().lookupCarrier(ctx, o, head)
	if err != nil {
		return err
	}
	if receipt == nil {
		return errViewChanged
	}
	a.duplicate = true
	return a.checkDuplicate(p, nonce)
}

func (a *publicationAction) checkDuplicate(p Permission, nonce uint64) error {
	o := a.task
	if !p.AllowDuplicateSpend || o.Nonce == nil || *o.Nonce != nonce {
		return fmt.Errorf("%w: group already covered", errPermission)
	}
	r, err := a.manager.Record(nonce)
	if err != nil {
		return err
	}
	if !a.operation.AcknowledgeDuplicate {
		return fmt.Errorf("%w: duplicate publication requires --ack-duplicate-spend", errPermission)
	}
	if a.action == txmanager.ActionResumeSigning {
		return r.Versions[len(r.Versions)-1].CheckSignLimit(a.manager.Policy)
	}
	if r.HasBroadcastAttempt() {
		return nil
	}
	// Repeated signing precludes retirement. The operator can explicitly
	// fund a bump or finish that same bump after another lost response.
	if (a.action == txmanager.Replace || a.action == txmanager.ResumeReplacement) && r.RecoveredPublicationSignature() {
		return nil
	}
	return errors.New("unexposed version cannot duplicate coverage")
}

func (a publicationReader) checkCanonical(ctx context.Context, height uint64, hash common.Hash) error {
	h, err := a.client.HeaderByNumber(ctx, new(big.Int).SetUint64(height))
	if err != nil {
		return err
	}
	if h.Hash() != hash {
		return errViewChanged
	}
	return nil
}

func (a publicationReader) loadIndex(ctx context.Context, o *publicationObservation) error {
	if len(o.BatchHashes) == 0 {
		if a.source == nil {
			return errors.New("new publication requires a Prepared URL")
		}
		read := ctx
		if a.policy.RPCTimeout > 0 {
			var cancel context.CancelFunc
			read, cancel = context.WithTimeout(ctx, a.policy.RPCTimeout)
			defer cancel()
		}
		prepared, err := readPreparedManifest(read, a.source, o.BatchID, o.GroupIndex, o.Network)
		if err != nil {
			return err
		}
		o.bindIndex(prepared.Manifest, prepared.BlobVersionedHashes, prepared.PreparedAt)
	}
	return nil
}

func (a publicationReader) observe(ctx context.Context, o *publicationObservation) error {
	if err := a.loadIndex(ctx, o); err != nil {
		return err
	}
	mask, err := a.bitmap(ctx, o, a.view.Head)
	var receipt *types.Receipt
	if err == nil && o.covered(mask) {
		receipt, err = a.lookupCarrier(ctx, o, a.view.Head)
	}
	if err != nil {
		return err
	}
	if err := a.checkCanonical(ctx, a.view.Head.Number.Uint64(), a.view.Head.Hash()); err != nil {
		return err
	}
	if mask != nil && o.covered(mask) && receipt == nil {
		return errViewChanged
	}
	o.reconcile(receipt)
	return nil
}

// A lost response leaves no signed predecessor for a fee bump. Retry
// only the frozen digest, then let a later round price any replacement.
func (a *publicationAction) planRecovery(p Permission, r txmanager.Record, old *types.Transaction, blob *big.Int) error {
	overBase := a.view.Head.BaseFee.Cmp(old.GasFeeCap()) > 0 || blob.Cmp(old.BlobGasFeeCap()) > 0
	last := r.Versions[len(r.Versions)-1]
	if !a.manual() {
		policy := a.manager.Policy
		a.action = r.Decide(time.Now(), policy, p.AllowRebroadcast, p.AllowAutoReplace, overBase)
		if a.action == txmanager.Wait && overBase && len(last.Raw) != 0 && len(last.History) == 0 && !r.CanAutoReplace(policy, p.AllowAutoReplace) {
			return txmanager.ErrFeeCap
		}
	}
	switch a.action {
	case txmanager.ActionResumeSigning, txmanager.Resume, txmanager.ResumeReplacement:
		a.signatureOnly = overBase && len(last.Raw) == 0 && last.SigningAttempts > 0
	}
	return nil
}

func (a *publicationAction) prepare(ctx context.Context, n uint64, p Permission, r txmanager.Record) (*types.Transaction, error) {
	o := a.task
	a.signatureOnly = false
	var old *types.Transaction
	var err error
	if len(r.Versions) > 0 {
		last := r.Versions[len(r.Versions)-1]
		old, err = last.Request()
		if err != nil {
			return nil, err
		}
		if a.manual() && a.action != txmanager.Replace && len(last.Raw) != 0 {
			return old, nil
		}
	}
	var compact bool
	if !a.manual() {
		mask, err := a.reader().bitmap(ctx, o, a.view.Head)
		if err != nil {
			return nil, err
		}
		compact = old == nil && mask.Sign() != 0 && a.compactEvidence(ctx, n, a.view.Head, mask)
		if a.Indexed || mask.Sign() != 0 {
			if err := a.refreshForSpend(ctx, n, mask); err != nil {
				return nil, err
			}
		}
	}
	blob, err := a.client.BlobBaseFee(ctx)
	if err != nil {
		return nil, err
	}
	if old != nil {
		if err := a.planRecovery(p, r, old, blob); err != nil {
			return nil, err
		}
		if a.action != txmanager.Replace {
			return old, nil
		}
	}
	tip, err := a.client.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, err
	}
	q, err := txmanager.MarketQuote(a.view.Head.BaseFee, tip, blob, txmanager.Quote{Tip: p.TipCapWei, Fee: p.FeeCapWei, Blob: p.BlobFeeCapWei}, old, a.manager.Policy.PriceBumpPercent)
	if errors.Is(err, txmanager.ErrFeeCap) && !a.manual() && a.action == txmanager.Replace && r.ReplayAfterFeeCap(time.Now(), a.manager.Policy, p.AllowRebroadcast, old, a.view.Head.BaseFee, blob) {
		a.action = txmanager.Replay
		return old, nil
	}
	if err != nil {
		return nil, err
	}
	tx := &types.BlobTx{Nonce: n, ChainID: uint256.MustFromBig(a.Domain.ChainID), To: o.Target.Address, Value: new(uint256.Int), GasFeeCap: uint256.MustFromBig(q.Fee), GasTipCap: uint256.MustFromBig(q.Tip), BlobFeeCap: uint256.MustFromBig(q.Blob), Gas: p.GasLimit}
	if old != nil {
		tx.BlobHashes = old.BlobHashes()
		tx.Sidecar = old.BlobTxSidecar()
		tx.Data = old.Data()
		tx.Gas = old.Gas()
	} else if err := a.fillPublication(ctx, tx, compact); err != nil {
		return nil, err
	}
	return types.NewTx(tx), nil
}

func (o *publicationObservation) adopt(n uint64, r txmanager.Record) {
	o.pendingSince = time.Time{}
	if r.Included == nil && len(r.Versions) > 0 {
		o.pendingSince = r.Versions[0].Created
	}
	if r.Included != nil || o.Nonce == nil || *o.Nonce != n {
		o.RegistrationMissingSince = time.Time{}
	}
	// The active nonce can move backwards during a reorg. Only a new
	// journal round extends the renewal history.
	if o.LatestNonce == nil {
		o.LatestNonce = o.Nonce
	}
	if o.LatestNonce == nil || n > *o.LatestNonce {
		if o.LatestNonce != nil {
			o.PreviousNonces = append(o.PreviousNonces, *o.LatestNonce)
		}
		o.LatestNonce = &n
	}
	o.Nonce = &n
	o.Authorization = r.Intent.Authorization
	for _, v := range r.Versions {
		if v.Hash != (common.Hash{}) && !slices.Contains(o.SignedVersions, v.Hash) {
			o.SignedVersions = append(o.SignedVersions, v.Hash)

		}
		if len(v.History) > 0 && o.FirstBroadcastAttempt == nil {
			o.FirstBroadcastAttempt = &broadcastObservation{v.Hash, v.History[0].At}
		}
		if !v.AcceptedAt.IsZero() && o.FirstBroadcastObserved == nil {
			o.FirstBroadcastObserved = &broadcastObservation{v.Hash, v.AcceptedAt}
		}
	}
}

// inspect updates the watch and verifies coverage without any submission
// callbacks. A non-nil record hands final persistence to the selected action.
func (a *positionCheck) inspect(ctx context.Context, next uint64, reconcileErr error) (eligible *txmanager.Record, err error) {
	o := a.task
	m := a.journal
	if err = o.load(m); err != nil {
		if errors.Is(err, errInvalidRange) {
			return nil, errors.Join(err, o.saveTracked(m, false))
		}
		return nil, err
	}
	if err = o.saveTracked(m, true); err != nil {
		return nil, err
	}
	watch := true
	defer func() {
		if eligible == nil {
			err = errors.Join(err, o.saveTracked(m, watch))
		}
	}()

	r, err := a.loadPosition(next, reconcileErr)
	if err != nil {
		return nil, err
	}
	observe := ctx
	if a.mode == rotating {
		var cancel context.CancelFunc
		observe, cancel = context.WithTimeout(ctx, a.policy.RPCTimeout)
		defer cancel()
	}
	if err = a.observe(observe, o); err != nil {
		// A singleton can enter the rotation before Prepared is available.
		// Only a verified Manifest can prove the group will never exist.
		watch = !errors.Is(err, errInvalidRange)
		return nil, errors.Join(reconcileErr, err)
	}
	if reconcileErr != nil {
		return nil, reconcileErr
	}
	if err = a.verifyLocalCoverage(observe, r); err != nil {
		return nil, err
	}
	if o.Nonce != nil && r.Included == nil {
		if wait, e := a.observePending(observe, next, r); wait || e != nil {
			return nil, e
		}
	}
	if o.Included != nil && a.mode != operator {
		if a.mode == rotating {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, a.policy.RPCTimeout)
			defer cancel()
		}
		final, err := a.finalizedCoverage(ctx, r.Included)
		watch = !final
		return nil, err
	}
	if a.mode == rotating || a.mode == observeOnly {
		return nil, nil
	}
	return &r, nil
}

func (a *publicationRound) watch(ctx context.Context, t Task, next uint64, reconcileErr error) error {
	o := a.position(t.BatchID, t.GroupIndex)
	if a.reported == nil {
		a.reported = o
	}
	_, err := (&positionCheck{a.reader(), o, rotating}).inspect(ctx, next, reconcileErr)
	return err
}

func (a *publicationRound) choose(ctx context.Context, t Task, next uint64, reconcileErr error, op txmanager.Operation) (*publicationAction, error) {
	o := a.position(t.BatchID, t.GroupIndex)
	a.reported = o
	mode := primary
	if op.Action != "" {
		mode = operator
	} else if a.permit == "" {
		mode = observeOnly
	}
	checked := positionCheck{a.reader(), o, mode}
	record, err := checked.inspect(ctx, next, reconcileErr)
	if err != nil || record == nil {
		return nil, err
	}
	// Spending can refresh its own head without moving the observation
	// round used for other groups. The liability stays on the same account.
	fixed := &publicationRound{account: a.account, view: a.view}
	return &publicationAction{publicationRound: fixed, task: o, selection: a.plan, nonce: next, record: *record, operation: op}, nil
}

func (a *publicationAction) commit(ctx context.Context) (err error) {
	defer func() { err = errors.Join(err, a.task.saveTracked(a.manager, true)) }()
	return a.sendPosition(ctx, a.nonce, a.record)
}

func (a *publicationRound) process(ctx context.Context, t Task, next uint64, reconcileErr error) error {
	action, err := a.choose(ctx, t, next, reconcileErr, txmanager.Operation{})
	if err != nil || action == nil {
		return err
	}
	return action.commit(ctx)
}

func (a *positionCheck) observePending(ctx context.Context, next uint64, r txmanager.Record) (bool, error) {
	o := a.task
	if a.mode != rotating {
		if !o.matches(r.Intent.Publication) {
			return true, txmanager.ErrBusy
		}
		if err := a.checkRegistration(ctx, next, r); err != nil {
			return true, err
		}
	}
	if a.mode == operator {
		return false, nil
	}
	return o.Included != nil || r.ManualRecoveryRequired(time.Now(), a.policy), nil
}

// Finality may have advanced on a different branch since observe. Retire
// the watch only if both the carrier and any local charge survived.
func (a *positionCheck) finalizedCoverage(ctx context.Context, local *txmanager.Inclusion) (bool, error) {
	height, err := a.journal.CheckpointEthereumFinality(ctx, txmanager.View{Block: a.view.Head})
	if err != nil {
		return false, err
	}
	carrier := a.task.Included
	if height < carrier.BlockNumber || local != nil && height < local.Height {
		return false, nil
	}
	if err := a.checkCanonical(ctx, carrier.BlockNumber, carrier.BlockHash); err != nil {
		if errors.Is(err, errViewChanged) {
			a.task.reconcile(nil)
		}
		return false, err
	}
	if local != nil && local.Block != carrier.BlockHash {
		if err := a.checkCanonical(ctx, local.Height, local.Block); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (a *positionCheck) loadPosition(next uint64, reconcileErr error) (r txmanager.Record, err error) {
	o, m := a.task, a.journal
	if reconcileErr == nil && (o.Nonce == nil || *o.Nonce != next) {
		// Several rounds may have been reverted together. Recover the lowest
		// outstanding round first even if the task last pointed at a later one.
		prior, e := m.Record(next)
		if e != nil && !errors.Is(e, pebble.ErrNotFound) {
			return r, e
		}
		if o.matches(prior.Intent.Publication) {
			o.adopt(next, prior)
			return prior, nil
		}
		// Otherwise the newest round controls renewal. It may already
		// be consumed, or still be pending above an orphaned external
		// nonce. In the latter case sendPosition must wait for the gap.
		if o.LatestNonce != nil {
			o.Nonce = o.LatestNonce
		}
	}
	if o.Nonce != nil {
		r, err = m.Record(*o.Nonce)
		if errors.Is(err, pebble.ErrNotFound) {
			o.Nonce = nil
			r = txmanager.Record{}
		} else if err != nil {
			return r, err
		} else {
			pub := r.Intent.Publication
			if pub == nil {
				return r, txmanager.ErrBusy
			}
			if !o.matches(pub) {
				// The observation was saved before Submit. If another group
				// acquired the nonce after a crash, only its journal entry owns
				// the liability. Never import its versions into this task.
				o.Nonce = nil
				o.Authorization = common.Hash{}
				return txmanager.Record{}, nil
			}
			o.adopt(*o.Nonce, r)
		}
	}
	return r, nil
}

func (a *positionCheck) verifyLocalCoverage(ctx context.Context, r txmanager.Record) error {
	o := a.task
	if r.Included != nil && !r.Included.External && r.Included.Status == types.ReceiptStatusSuccessful {
		if o.Included == nil {
			return errors.New("successful transaction lacks canonical coverage")
		}
		if o.Included.TxHash != r.Included.Hash {
			receipt, e := canonicalReceipt(ctx, a.client, r.Included.Hash)
			if e != nil {
				return e
			}
			if receipt == nil || receipt.BlockHash != r.Included.Block {
				return errViewChanged
			}
			abi, e := registryABI()
			if e != nil {
				return e
			}
			if !o.frozenPosition().matchesReceipt(abi.Events["DAPublished"], receipt) {
				return errors.New("local carrier event differs from frozen group")
			}
		}
	}
	return nil
}

func (a *publicationAction) manual() bool { return a.operation.Action != "" }

func (a *publicationAction) sendPosition(ctx context.Context, next uint64, r txmanager.Record) error {
	o := a.task
	p, err := a.permission()
	if err != nil {
		return err
	}
	if o.Nonce != nil && r.PublicationSource != txmanager.PublicationSource(a.Indexed) {
		return errSource
	}
	if r.Included != nil {
		if a.manual() || (!r.Included.External && r.Included.Status != types.ReceiptStatusFailed) || p.Authorization == r.Intent.Authorization {
			return errors.New("consumed group requires verified coverage or renewed publication authority")
		}
		return a.submitPosition(ctx, next, p, txmanager.Record{})
	}
	if o.Nonce != nil {
		if next != *o.Nonce || p.Authorization != r.Intent.Authorization {
			return txmanager.ErrBusy
		}
		if a.manual() {
			a.action = r.ManualAction(a.operation.Action)
		}
	} else if a.manual() {
		return txmanager.ErrBusy
	}
	return a.submitPosition(ctx, next, p, r)
}

func (a *publicationAction) checkPositionSpend(ctx context.Context, v txmanager.View, p Permission, r txmanager.Record, intent txmanager.Intent, tx *types.Transaction) (*types.Transaction, error) {
	err := a.submission().CheckSpend(ctx, v, intent, tx)
	if a.manual() || a.action != txmanager.Replace || !errors.Is(err, txmanager.ErrBudget) {
		return tx, err
	}
	old, e := r.Versions[len(r.Versions)-1].Request()
	if e != nil {
		return nil, e
	}
	blob, e := a.client.BlobBaseFee(ctx)
	if e != nil {
		return nil, e
	}
	if !r.ReplayAfterFeeCap(time.Now(), a.manager.Policy, p.AllowRebroadcast, old, v.Block.BaseFee, blob) {
		return nil, err
	}
	a.action = txmanager.Replay
	return old, a.submission().CheckSpend(ctx, v, intent, old)
}

func (a *publicationAction) submitPosition(ctx context.Context, next uint64, p Permission, r txmanager.Record) error {
	m := a.manager
	if err := a.checkCapacity(); err != nil {
		return err
	}
	tx, err := a.prepare(ctx, next, p, r)
	if err != nil || a.action == txmanager.Wait {
		return err
	}
	v := txmanager.View{Block: a.view.Head}
	tx, intent, err := a.approvedPublication(ctx, v, p, r, tx)
	if err != nil {
		return err
	}
	if len(r.Versions) == 0 {
		if _, e := m.Record(next); e == nil {
			return txmanager.ErrBusy
		} else if !errors.Is(e, pebble.ErrNotFound) {
			return e
		}
		a.task.ProvisionalNonce = &next
		if err = a.task.saveTracked(m, true); err != nil {
			return err
		}
	}
	if a.signatureOnly {
		err = a.submission().RecoverPublicationSignature(ctx, v, next)
	} else {
		_, err = a.submission().Submit(ctx, v, intent, tx, a.action == txmanager.Replace)
	}
	current, e := m.Record(next)
	if errors.Is(e, pebble.ErrNotFound) {
		a.task.ProvisionalNonce = nil
		return err
	}
	if e == nil {
		if !a.task.matches(current.Intent.Publication) {
			return txmanager.ErrBusy
		}
		a.task.adopt(next, current)
		a.task.ProvisionalNonce = nil
	}
	return errors.Join(err, e)
}

func (a *publicationAction) approvedPublication(ctx context.Context, v txmanager.View, p Permission, r txmanager.Record, tx *types.Transaction) (*types.Transaction, txmanager.Intent, error) {
	o := a.task
	fresh := len(r.Versions) == 0
	var err error
	intent := r.Intent
	if fresh {
		intent = txmanager.Intent{Purpose: publishDAMethod, Authorization: p.Authorization, Publication: &txmanager.Publication{Network: o.Network, Target: o.Target.Key(), BatchID: o.BatchID, Offset: o.span().Offset, VersionedHashes: tx.BlobHashes()}}
	}
	tx, err = a.checkPositionSpend(ctx, v, p, r, intent, tx)
	if err != nil {
		return nil, intent, err
	}
	// A full continuation can become a registration after a reorg.
	// Reserve for scheduled forks only before freezing. Every send still
	// requires successful simulation at the original gas limit.
	if fresh && !isCompact(tx) {
		floor := osakaRegistrationGas
		if a.view.Chain.AmsterdamTime != nil {
			floor = amsterdamRegistrationGas
		}
		if tx.Gas() < floor {
			return nil, intent, fmt.Errorf("publication gas limit %d below registration reserve %d", tx.Gas(), floor)
		}
	}
	return tx, intent, nil
}

func (a *publicationAction) authorizeSource(ctx context.Context, head *types.Header, p Permission, i txmanager.Intent, nonce uint64, mask *big.Int) error {
	record, readErr := a.manager.Record(nonce)
	frozen := readErr == nil
	if frozen {
		if record.PublicationSource != txmanager.PublicationSource(a.Indexed) || record.Intent.Authorization != i.Authorization || !a.task.matches(record.Intent.Publication) {
			return errSource
		}
	} else if !errors.Is(readErr, pebble.ErrNotFound) {
		return readErr
	}
	// A manual operation targets the exact journaled request. Its original
	// authorization and on-chain coverage still apply after Accepted advances.
	if a.Indexed && a.manual() && !frozen {
		return txmanager.ErrBusy
	}
	if a.Indexed && !a.manual() {
		return a.revalidate(ctx, head, p, frozen, mask)
	}
	return nil
}

func (a *publicationAction) fillPublication(ctx context.Context, tx *types.BlobTx, compact bool) error {
	o := a.task
	if a.source == nil && a.Prepared == "" {
		return errors.New("new publication requires a Prepared URL")
	}
	// Optional historical reads must not consume the Prepared timeout.
	ctx, cancel := context.WithTimeout(ctx, a.manager.Policy.RPCTimeout)
	defer cancel()
	base := a.preparedSource()
	prepared, err := readPreparedManifest(ctx, base, o.BatchID, o.GroupIndex, o.Network)
	if err != nil {
		return err
	}
	if prepared.Manifest != o.Manifest || !slices.Equal(prepared.BlobVersionedHashes, o.BatchHashes) {
		return errors.New("prepared blob list changed")
	}
	tx.BlobHashes = o.hashes()
	tx.Sidecar, tx.Data, err = readPublication(ctx, base, prepared, o.GroupIndex, compact)
	if err != nil {
		return err
	}
	return nil
}
