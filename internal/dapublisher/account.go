package dapublisher

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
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
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/txmanager"
)

var errViewChanged = errors.New("L1 observation advanced")

type Configuration struct {
	BalanceWarningWei                                                                                   *big.Int
	Domain                                                                                              txmanager.Domain
	JournalRoot, RPC, Network, Route, ArchiveConfig, Prepared, TaskDirectory, StatusFile, MetricsListen string
	KeystoreFile, PasswordFile, KMSKeyARN                                                               string
	DailyBudgetWei, MinBalanceWei                                                                       *big.Int
	Recovery                                                                                            txmanager.RecoveryConfig
}

type Permission struct {
	Authorization                                                              common.Hash
	Expires                                                                    time.Time
	GasLimit                                                                   uint64
	FeeCapWei, TipCapWei, BlobFeeCapWei, MaxNetworkFeeWei, CumulativeBudgetWei *big.Int
	AllowAutoReplace, AllowRebroadcast, AllowDuplicateSpend                    bool
	Target                                                                     da.SettlementTarget
	FirstIndex, LastIndex                                                      *uint32
}

type Task struct {
	BatchID common.Hash
	Index   uint32
}

type intake struct {
	Task
	State string
}
type account struct {
	intake *intake
	Configuration
	readView             func(context.Context) (settlementView, error)
	permit               string
	client               *ethclient.Client
	manager              *txmanager.Manager
	view                 settlementView
	task                 *publicationObservation
	action               txmanager.Action
	manual               bool
	acknowledgeDuplicate bool
	signatureOnly        bool
	rotating             bool
}

func (a *account) sample(ctx context.Context) error {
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

func (a *account) open(ctx context.Context, init bool) error {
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
	var authorize txmanager.Authorize
	if a.permit != "" {
		k := a.workingKey()
		if err = k.Validate(); err != nil {
			return err
		}
		key = k
		authorize = a.authorize
	}
	m, err := txmanager.Open(a.JournalRoot, a.Domain, a.client, key, authorize)
	if err != nil {
		return err
	}
	a.manager = m
	m.Policy = policy
	m.BeforeBroadcast = a.archiveAndResample
	return nil
}

func (a *account) archiveAndResample(ctx context.Context, tx *types.Transaction) (txmanager.View, error) {
	archives, err := dastore.Open(ctx, a.ArchiveConfig)
	if err == nil {
		err = a.archivePublication(ctx, archives, tx)
	}
	if err != nil {
		return txmanager.View{}, errors.Join(txmanager.ErrArchive, err)
	}

	// The remaining observation work in this round still uses its original
	// nonce and head. Authenticate a separate view for this send.
	latest := *a
	if err = latest.sample(ctx); err != nil {
		return txmanager.View{}, err
	}
	if latest.view.SettlementTarget != a.task.Target || latest.view.Network != a.task.Network {
		return txmanager.View{}, errViewChanged
	}
	return txmanager.View{Block: latest.view.Head}, nil
}

func (a *account) close() {
	if a.manager != nil {
		_ = a.manager.Close()
	}
	if a.client != nil {
		a.client.Close()
	}
}

func (a *account) permission() (Permission, error) {
	var index *uint32
	if a.task != nil {
		index = &a.task.Index
	}
	return a.permissionFor(index)
}

func (p Permission) covers(index uint32) bool { return index >= *p.FirstIndex && index <= *p.LastIndex }

func (a *account) permissionFor(index *uint32) (Permission, error) {
	p, err := jsonfile.Strict[Permission](a.permit)
	if err != nil {
		return p, err
	}
	if p.Authorization == (common.Hash{}) || !time.Now().Before(p.Expires) || p.Target != a.view.SettlementTarget || p.FirstIndex == nil || p.LastIndex == nil || *p.LastIndex < *p.FirstIndex || index != nil && !p.covers(*index) || p.GasLimit == 0 {
		return p, errors.New("invalid publication permission or position")
	}
	for _, v := range []*big.Int{p.FeeCapWei, p.TipCapWei, p.BlobFeeCapWei, p.MaxNetworkFeeWei, p.CumulativeBudgetWei, a.DailyBudgetWei, a.MinBalanceWei} {
		if v == nil || v.Sign() < 0 {
			return p, errors.New("missing or negative publication budget")
		}
	}
	return p, nil
}

func (a *account) authorize(ctx context.Context, v txmanager.View, i txmanager.Intent, tx *types.Transaction) (*txmanager.SpendingApproval, error) {
	p, err := a.permission()
	if err != nil {
		return nil, err
	}
	o := a.task
	if i.Authorization != p.Authorization || i.Profile != p.Target.Profile || i.Publication == nil || i.Publication.Target != p.Target.Key() || i.Publication.BatchID != o.BatchID || i.Publication.Index != o.Index || i.Publication.Network != o.Network || tx.Type() != types.BlobTxType || *tx.To() != p.Target.Address || tx.Value().Sign() != 0 {
		return nil, errors.New("publication exceeds permission")
	}
	if tx.Gas() > p.GasLimit || tx.GasTipCap().Cmp(p.TipCapWei) > 0 || tx.GasFeeCap().Cmp(p.FeeCapWei) > 0 || tx.BlobGasFeeCap().Cmp(p.BlobFeeCapWei) > 0 {
		return nil, txmanager.ErrFeeCap
	}
	if !a.manual && !a.action.Permitted(p.AllowRebroadcast, p.AllowAutoReplace) {
		return nil, errors.New("publication recovery permission revoked")
	}
	if _, _, err = frozenPublication(tx, o.BatchID, o.Index, o.BatchHashes); err != nil {
		return nil, err
	}
	head, err := a.client.HeaderByNumber(ctx, v.Block.Number)
	if err != nil {
		return nil, err
	}
	if head.Hash() != v.Block.Hash() {
		return nil, errViewChanged
	}
	if err := a.checkCoverage(ctx, head, p, tx.Nonce()); err != nil {
		return nil, err
	}
	if !a.manual && head.Hash() != a.view.Head.Hash() {
		blob, err := a.client.BlobBaseFee(ctx)
		if err != nil {
			return nil, err
		}
		if head.BaseFee.Cmp(tx.GasFeeCap()) > 0 || blob.Cmp(tx.BlobGasFeeCap()) > 0 {
			// Let a single-position publisher replan at the new prices too.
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

func (a *account) checkPublicationGas(ctx context.Context, head *types.Header, tx *types.Transaction) error {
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

func (a *account) checkCoverage(ctx context.Context, head *types.Header, p Permission, nonce uint64) error {
	o := a.task
	receipt, err := a.findRegistration(ctx, o, head)
	if err != nil {
		return err
	}
	if receipt == nil {
		if a.action == txmanager.ActionResumeSigning && !a.signatureOnly {
			return errors.New("signing recovery requires verified external coverage")
		}
		return nil
	}
	if !a.manual {
		// A peer can win while we archive. Let the next observation report
		// the verified carrier while retaining the local nonce liability.
		return errViewChanged
	}
	if !p.AllowDuplicateSpend || o.Nonce == nil || *o.Nonce != nonce {
		return errors.New("position already covered")
	}
	r, err := a.manager.Record(nonce)
	if err != nil {
		return err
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
		if !a.acknowledgeDuplicate {
			return errors.New("replacing a recovered publication requires --ack-duplicate-spend")
		}
		return nil
	}
	return errors.New("unexposed version cannot duplicate coverage")
}

func (a *account) checkCanonical(ctx context.Context, height uint64, hash common.Hash) error {
	h, err := a.client.HeaderByNumber(ctx, new(big.Int).SetUint64(height))
	if err != nil {
		return err
	}
	if h.Hash() != hash {
		return errViewChanged
	}
	return nil
}

func (a *account) observe(ctx context.Context, o *publicationObservation) error {
	if len(o.BlobHashes) == 0 {
		if a.Prepared == "" {
			return errors.New("new publication requires a Prepared URL")
		}
		read := ctx
		if a.manager != nil {
			var cancel context.CancelFunc
			read, cancel = context.WithTimeout(ctx, a.manager.Policy.RPCTimeout)
			defer cancel()
		}
		prepared, err := readPreparedManifest(read, strings.TrimRight(a.Prepared, "/")+"/batches/"+o.BatchID.Hex(), o.BatchID, o.Index, o.Network)
		if err != nil {
			return err
		}
		o.BatchHashes = prepared.BlobVersionedHashes
		o.BatchBlobCount = len(o.BatchHashes)
		o.PreparedAt = prepared.PreparedAt
		o.BlobHashes = o.BatchHashes[o.Index : o.Index+1]
	}
	receipt, err := a.findRegistration(ctx, o, a.view.Head)
	if err != nil {
		return err
	}
	if err := a.checkCanonical(ctx, a.view.Head.Number.Uint64(), a.view.Head.Hash()); err != nil {
		return err
	}
	o.reconcile(receipt)
	return nil
}

// A lost response leaves no signed predecessor for a fee bump. Retry
// only the frozen digest, then let a later round price any replacement.
func (a *account) planRecovery(p Permission, r txmanager.Record, old *types.Transaction, blob *big.Int) error {
	overBase := a.view.Head.BaseFee.Cmp(old.GasFeeCap()) > 0 || blob.Cmp(old.BlobGasFeeCap()) > 0
	last := r.Versions[len(r.Versions)-1]
	if !a.manual {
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

func (a *account) prepare(ctx context.Context, n uint64, p Permission, r txmanager.Record) (*types.Transaction, error) {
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
		if a.manual && a.action != txmanager.Replace && len(last.Raw) != 0 {
			return old, nil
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
	if errors.Is(err, txmanager.ErrFeeCap) && !a.manual && a.action == txmanager.Replace && r.ReplayAfterFeeCap(time.Now(), a.manager.Policy, p.AllowRebroadcast, old, a.view.Head.BaseFee, blob) {
		a.action = txmanager.Replay
		return old, nil
	}
	if err != nil {
		return nil, err
	}
	tx := &types.BlobTx{Nonce: n, ChainID: uint256.MustFromBig(a.Domain.ChainID), To: o.Target.Address, Value: new(uint256.Int), GasFeeCap: uint256.MustFromBig(q.Fee), GasTipCap: uint256.MustFromBig(q.Tip), BlobFeeCap: uint256.MustFromBig(q.Blob), BlobHashes: o.BlobHashes, Gas: p.GasLimit}
	if old != nil {
		tx.Sidecar = old.BlobTxSidecar()
		tx.Data = old.Data()
		tx.Gas = old.Gas()
	} else {
		if a.Prepared == "" {
			return nil, errors.New("new publication requires a Prepared URL")
		}
		ctx, cancel := context.WithTimeout(ctx, a.manager.Policy.RPCTimeout)
		defer cancel()
		base := strings.TrimRight(a.Prepared, "/") + "/batches/" + o.BatchID.Hex()
		prepared, err := readPreparedManifest(ctx, base, o.BatchID, o.Index, o.Network)
		if err != nil {
			return nil, err
		}
		if !slices.Equal(prepared.BlobVersionedHashes, o.BatchHashes) {
			return nil, errors.New("prepared blob list changed")
		}
		tx.Sidecar, tx.Data, err = readPublication(ctx, base, prepared, o.Index)
		if err != nil {
			return nil, err
		}
	}
	return types.NewTx(tx), nil
}

func (o *publicationObservation) adopt(n uint64, r txmanager.Record) {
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

func (a *account) process(ctx context.Context, t Task, next uint64, reconcileErr error, op txmanager.Operation) (err error) {
	o := &publicationObservation{BatchID: t.BatchID, Index: t.Index, Publisher: a.Domain.Sender, Network: a.view.Network, Target: a.view.SettlementTarget}
	a.task = o
	a.action = ""
	a.manual = op.Action != ""
	a.acknowledgeDuplicate = op.AcknowledgeDuplicate
	m := a.manager
	if err = o.load(m); err != nil {
		return err
	}
	if err = o.saveTracked(m, true); err != nil {
		return err
	}
	watch := true
	defer func() { err = errors.Join(err, o.saveTracked(m, watch)) }()

	r, err := a.loadPosition(next, reconcileErr)
	if err != nil {
		return err
	}
	observe := ctx
	if a.rotating {
		var cancel context.CancelFunc
		observe, cancel = context.WithTimeout(ctx, m.Policy.RPCTimeout)
		defer cancel()
	}
	if err = a.observe(observe, o); err != nil {
		return errors.Join(reconcileErr, err)
	}
	if reconcileErr != nil {
		return reconcileErr
	}
	if err = a.verifyLocalCoverage(observe, r); err != nil {
		return err
	}
	if !a.manual && o.Nonce != nil && r.Included == nil {
		last := r.Versions[len(r.Versions)-1]
		manualRecovery := r.ManualRecoveryRequired(time.Now(), m.Policy)
		if manualRecovery || o.Included != nil {
			o.operatorRecoveryRequired = (manualRecovery || !r.HasBroadcastAttempt()) && last.CheckSignLimit(m.Policy) == nil
			return nil
		}
	}
	if o.Included != nil && !a.manual {
		if a.rotating {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, m.Policy.RPCTimeout)
			defer cancel()
		}
		final, err := a.finalizedCoverage(ctx, r.Included)
		watch = !final
		return err
	}
	if !a.manual && a.permit == "" {
		return nil
	}
	return a.sendPosition(ctx, next, r, op)
}

// Finality may have advanced on a different branch since observe. Retire
// the watch only if both the carrier and any local charge survived.
func (a *account) finalizedCoverage(ctx context.Context, local *txmanager.Inclusion) (bool, error) {
	height, err := a.manager.CheckpointEthereumFinality(ctx, txmanager.View{Block: a.view.Head})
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

func (a *account) loadPosition(next uint64, reconcileErr error) (r txmanager.Record, err error) {
	o, m := a.task, a.manager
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
				// The observation was saved before Submit. If another position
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

func (a *account) verifyLocalCoverage(ctx context.Context, r txmanager.Record) error {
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
			position := frozenPosition{o.Target.Address, o.BatchID, o.Index, o.BlobHashes}
			ok, e := position.registeredReceipt(abi.Events["DAPublished"], receipt, o.BlobHashes)
			if e != nil {
				return e
			}
			if !ok {
				return errors.New("local carrier event differs from frozen position")
			}
		}
	}
	return nil
}

func (a *account) sendPosition(ctx context.Context, next uint64, r txmanager.Record, op txmanager.Operation) error {
	o := a.task
	p, err := a.permission()
	if err != nil {
		return err
	}
	if r.Included != nil {
		if a.manual || (!r.Included.External && r.Included.Status != types.ReceiptStatusFailed) || p.Authorization == r.Intent.Authorization {
			return errors.New("consumed position requires verified coverage or renewed publication authority")
		}
		return a.submitPosition(ctx, next, p, txmanager.Record{})
	}
	if o.Nonce != nil {
		if next != *o.Nonce || p.Authorization != r.Intent.Authorization {
			return txmanager.ErrBusy
		}
		if a.manual {
			a.action = r.ManualAction(op.Action)
		}
	} else if a.manual {
		return txmanager.ErrBusy
	}
	return a.submitPosition(ctx, next, p, r)
}

func (a *account) checkPositionSpend(ctx context.Context, v txmanager.View, p Permission, r txmanager.Record, intent txmanager.Intent, tx *types.Transaction) (*types.Transaction, error) {
	err := a.manager.CheckSpend(ctx, v, intent, tx)
	if a.manual || a.action != txmanager.Replace || !errors.Is(err, txmanager.ErrBudget) {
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
	return old, a.manager.CheckSpend(ctx, v, intent, old)
}

func (a *account) submitPosition(ctx context.Context, next uint64, p Permission, r txmanager.Record) error {
	o, m := a.task, a.manager
	tx, err := a.prepare(ctx, next, p, r)
	if err != nil || a.action == txmanager.Wait {
		return err
	}
	intent := txmanager.Intent{Purpose: publishDAMethod, Profile: o.Target.Profile, Authorization: p.Authorization, Publication: &txmanager.Publication{Network: o.Network, Target: o.Target.Key(), BatchID: o.BatchID, Index: o.Index, Commitment: o.BlobHashes[0]}}
	v := txmanager.View{Block: a.view.Head}
	if tx, err = a.checkPositionSpend(ctx, v, p, r, intent, tx); err != nil {
		return err
	}
	if len(r.Versions) == 0 {
		if _, e := m.Record(next); e == nil {
			return txmanager.ErrBusy
		} else if !errors.Is(e, pebble.ErrNotFound) {
			return e
		}
		o.ProvisionalNonce = &next
		if err = o.save(m); err != nil {
			return err
		}
	}
	if a.signatureOnly {
		err = m.RecoverPublicationSignature(ctx, v, next)
	} else {
		_, err = m.Submit(ctx, v, intent, tx, a.action == txmanager.Replace)
	}
	current, e := m.Record(next)
	if errors.Is(e, pebble.ErrNotFound) {
		o.ProvisionalNonce = nil
		return err
	}
	if e == nil {
		o.adopt(next, current)
		o.ProvisionalNonce = nil
	}
	return errors.Join(err, e)
}
