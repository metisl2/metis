package bridgeclient

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol/bridge"
)

// Client plans one atomic Metis-to-Ethereum delivery per invocation.
// Mirrors are attempted in order. No discovery or cache decision survives
// the canonical view that authenticated it.
type Client struct {
	Network *genesis.Image
	Route   string
	HTTP    *http.Client
	Mirrors []*url.URL
	Limits  Limits
}

// Limits apply across all mirrors, candidates and Epochs of one request.
// StaticRequests counts redirects and Tile downloads as well as metadata.
type Limits struct {
	StaticRequests int
	CatalogPages   int
	EnvelopeBytes  int64
}

// Range selects a source interval. A nonzero RootRef pins one immutable
// reference within an Epoch. Proof optionally supplies its downloaded bytes.
type Range struct {
	StartNonce, Count uint64
	RootRef           common.Hash
	Proof             *Proof
}

type Terms struct {
	Gas                                uint64
	MaxFeePerGas, MaxPriorityFeePerGas *big.Int
}

// SplitRequired is the first position outside a single atomic transaction.
// The caller decides whether to submit separate transactions.
type SplitRequired struct {
	RangeIndex int
	Nonce      uint64
}

func (e *SplitRequired) Error() string {
	return fmt.Sprintf("single transaction limit reached at range %d nonce %d", e.RangeIndex, e.Nonce)
}

type SelectedRange struct {
	StartNonce, Count uint64
	Identity          bridge.RootIdentity
	RootRef           common.Hash // reference selected when the plan first authenticated this identity
	AcceptedID        common.Hash // zero when authenticated by the Dispatcher cache
	MessageIDs        []common.Hash
}

type DeliveryPlan struct {
	Transaction
	ChainID    *big.Int
	Payer      common.Address
	Terms      Terms
	Ranges     []SelectedRange
	Simulation hexutil.Bytes
}

// PlanDelivery preserves caller order. Successful simulation of an ordinary
// call does not imply that a Generic target succeeded.
func (c Client) PlanDelivery(ctx context.Context, ranges []Range, payer common.Address, terms Terms) (DeliveryPlan, error) {
	return c.plan(ctx, ranges, payer, terms, ordinary)
}

// PlanProtectedGeneric reverts the complete call on a failed Generic target.
func (c Client) PlanProtectedGeneric(ctx context.Context, nonce uint64, payer common.Address, terms Terms) (DeliveryPlan, error) {
	return c.plan(ctx, []Range{{StartNonce: nonce, Count: 1}}, payer, terms, protected)
}

type entryPoint uint8

const (
	ordinary entryPoint = iota
	protected
)

func splitRanges(input []Range, capacity uint64) ([]Range, error) {
	if len(input) == 0 || capacity == 0 {
		return nil, errors.New("missing delivery ranges or Epoch capacity")
	}
	var out []Range
	var messages uint64
	for i, r := range input {
		if r.Count == 0 || r.Count > math.MaxUint64-r.StartNonce {
			return nil, errors.New("invalid source interval")
		}
		if r.Proof != nil && r.RootRef == (common.Hash{}) {
			return nil, errors.New("saved proof requires an exact RootRef")
		}
		if r.RootRef != (common.Hash{}) && r.Count > capacity-r.StartNonce%capacity {
			return nil, errors.New("exact RootRef cannot span Epochs")
		}
		for r.Count > 0 {
			if len(out) == bridge.MaxBatchRanges || messages == bridge.MaxBatchMessages {
				return nil, &SplitRequired{i, r.StartNonce}
			}
			n := min(r.Count, capacity-r.StartNonce%capacity, bridge.MaxBatchMessages-messages)
			part := r
			part.Count = n
			out = append(out, part)
			messages += n
			r.Count -= n
			r.StartNonce += n
		}
	}
	return out, nil
}

func (c Client) plan(ctx context.Context, ranges []Range, payer common.Address, terms Terms, entry entryPoint) (DeliveryPlan, error) {
	if c.Network == nil || c.Route == "" {
		return DeliveryPlan{}, errors.New("missing approved deployment")
	}
	d, capacity, ok := c.Network.OutboxProfile()
	if !ok {
		return DeliveryPlan{}, errors.New("missing approved Outbox")
	}
	parts, err := splitRanges(ranges, capacity)
	if err != nil {
		return DeliveryPlan{}, err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	v, err := OpenExecutionView(ctx, c.Network, c.Route)
	if err != nil {
		return DeliveryPlan{}, err
	}
	defer v.Close()
	return c.planAt(ctx, v, d, capacity, parts, payer, terms, entry)
}

// Bound the transport, including the Tile reader's own requests.
type staticTransport struct {
	base      http.RoundTripper
	remaining atomic.Int64
}

var errStaticLimit = errors.New("static HTTP request limit exhausted")

func (t *staticTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.remaining.Add(-1) < 0 {
		return nil, errStaticLimit
	}
	return t.base.RoundTrip(r)
}

// Give one invocation a private request budget. Preserve the caller's
// transport, redirect policy and timeouts on the copied HTTP client.
func (c Client) staticReads(parts []Range) (*http.Client, *staticTransport, error) {
	if c.Limits.EnvelopeBytes <= 0 {
		return nil, nil, errEnvelopeBudget
	}
	for _, part := range parts {
		if part.Proof == nil && (len(c.Mirrors) == 0 || c.Limits.StaticRequests <= 0) {
			return nil, nil, errors.New("missing mirrors or static request budget")
		}
		if part.RootRef == (common.Hash{}) && c.Limits.CatalogPages <= 0 {
			return nil, nil, errors.New("missing catalog page budget")
		}
	}
	for _, m := range c.Mirrors {
		if m == nil || m.Host == "" || (m.Scheme != "http" && m.Scheme != "https") {
			return nil, nil, errors.New("invalid static mirror")
		}
	}
	if c.HTTP == nil {
		c.HTTP = http.DefaultClient
	}
	client := *c.HTTP
	tr := &staticTransport{base: client.Transport}
	if tr.base == nil {
		tr.base = http.DefaultTransport
	}
	tr.remaining.Store(int64(c.Limits.StaticRequests))
	client.Transport = tr
	return &client, tr, nil
}

func (c Client) planAt(ctx context.Context, v *ExecutionView, d bridge.SourceDomain, capacity uint64, parts []Range, payer common.Address, terms Terms, entry entryPoint) (DeliveryPlan, error) {
	if payer == (common.Address{}) || terms.Gas == 0 || terms.MaxFeePerGas == nil || terms.MaxPriorityFeePerGas == nil ||
		terms.MaxPriorityFeePerGas.Sign() < 0 || terms.MaxFeePerGas.Cmp(terms.MaxPriorityFeePerGas) < 0 || terms.MaxFeePerGas.BitLen() > 256 {
		return DeliveryPlan{}, errors.New("invalid payer or EIP-1559 terms")
	}
	client, tr, err := c.staticReads(parts)
	if err != nil {
		return DeliveryPlan{}, err
	}
	source, err := d.Hash()
	if err != nil {
		return DeliveryPlan{}, err
	}
	tree := imt.TreeID(bridge.RootIdentity{SourceDomain: source, OutboxInstanceId: d.OutboxInstanceId, BridgeVersion: d.BridgeVersion, EpochCapacity: capacity})
	terms.MaxFeePerGas = new(big.Int).Set(terms.MaxFeePerGas)
	terms.MaxPriorityFeePerGas = new(big.Int).Set(terms.MaxPriorityFeePerGas)
	plan := DeliveryPlan{ChainID: new(big.Int).Set(d.TargetChainId), Payer: payer, Terms: terms}
	reader := planReader{view: v, client: client, domain: d, tree: tree, capacity: capacity,
		limits: c.Limits, roots: make(map[bridge.RootIdentity]rootAuthentication)}
	if len(c.Mirrors) == 0 {
		// staticReads requires every range to have a proof in this case.
		c.Mirrors = []*url.URL{nil}
	}
	var selected []selection
	for _, part := range parts {
		var saved Proof
		if part.Proof != nil {
			saved, err = part.verifySaved(d, tree, &reader.limits.EnvelopeBytes)
			if err != nil {
				return DeliveryPlan{}, fmt.Errorf("saved proof at nonce %d: %w", part.StartNonce, err)
			}
		}
		var found selection
		for _, origin := range c.Mirrors {
			found, err = reader.selectAt(ctx, origin, part, saved)
			if err == nil || ctx.Err() != nil {
				break
			}
			if tr.remaining.Load() < 0 {
				return DeliveryPlan{}, errors.Join(errStaticLimit, err)
			}
		}
		if err != nil {
			return DeliveryPlan{}, fmt.Errorf("source nonce %d: %w", part.StartNonce, err)
		}
		selected = append(selected, found)
		plan.Ranges = append(plan.Ranges, SelectedRange{part.StartNonce, part.Count, found.Identity, found.auth.ref, found.auth.opening.AcceptedID, found.MessageIDs})
	}
	data, err := deliveryCalldata(d, selected, entry)
	if err != nil {
		return DeliveryPlan{}, err
	}
	return v.simulate(ctx, plan, data)
}

// Only authentication is shared across ranges. Each membership proof
// belongs to one exact interval, including when two ranges use one root.
type planReader struct {
	view     *ExecutionView
	client   *http.Client
	domain   bridge.SourceDomain
	tree     common.Hash
	capacity uint64
	limits   Limits
	roots    map[bridge.RootIdentity]rootAuthentication
}

func (r *planReader) selectAt(ctx context.Context, origin *url.URL, part Range, proof Proof) (selection, error) {
	open := func(ctx context.Context, candidate common.Hash, p Proof) (rootAuthentication, error) {
		if auth, ok := r.roots[p.Identity]; ok {
			return auth, nil
		}
		opening, err := r.view.opening(ctx, r.client, origin, p)
		if err != nil {
			return rootAuthentication{}, err
		}
		auth := rootAuthentication{ref: candidate, opening: opening}
		r.roots[p.Identity] = auth
		return auth, nil
	}
	if part.RootRef == (common.Hash{}) {
		return discoverRange(ctx, r.client, origin, r.domain, r.tree, part.StartNonce/r.capacity,
			part.StartNonce, part.Count, &r.limits, open)
	}
	if part.Proof == nil {
		p, err := readRoot(ctx, r.client, origin, r.domain, part.RootRef, common.Hash{}, part.StartNonce, part.Count)
		if err != nil {
			return selection{}, err
		}
		if imt.TreeID(p.Identity) != r.tree {
			return selection{}, errRootCoverage
		}
		proof, err = openEnvelopes(ctx, r.client, origin, r.domain, p, part.StartNonce, part.Count, &r.limits.EnvelopeBytes)
		if err != nil {
			return selection{}, err
		}
	}
	auth, err := open(ctx, part.RootRef, proof)
	if err != nil {
		return selection{}, err
	}
	return selection{Proof: proof, auth: auth}, nil
}

func deliveryCalldata(d bridge.SourceDomain, selected []selection, entry entryPoint) ([]byte, error) {
	if len(selected) == 0 {
		return nil, errors.New("empty delivery")
	}
	if entry == protected && (len(selected) != 1 || len(selected[0].Envelopes) != 1) {
		return nil, errors.New("protected delivery requires one message")
	}
	var err error
	var data []byte
	if len(selected) > 1 {
		data, err = batchCalldata(selected)
	} else {
		p := selected[0]
		if entry == protected {
			if _, _, _, err = bridge.DecodeGeneric(d, p.Envelopes[0]); err != nil {
				return nil, fmt.Errorf("protected delivery requires Generic: %w", err)
			}
			data, err = p.auth.opening.ProtectedGenericCalldata(p.Identity, p.Envelopes[0], p.Aux)
		} else {
			data, err = p.auth.opening.ExecutionCalldata(p.Identity, p.Envelopes, p.Aux)
		}
	}
	return data, err
}

func (v *ExecutionView) simulate(ctx context.Context, plan DeliveryPlan, data []byte) (DeliveryPlan, error) {
	payer, terms := plan.Payer, plan.Terms
	var err error
	at := rpc.BlockNumberOrHashWithHash(v.cut.ExecutionHead.Hash(), true)
	args := map[string]any{"from": payer, "to": v.dispatcher, "data": hexutil.Bytes(data), "gas": hexutil.Uint64(terms.Gas),
		"maxFeePerGas": (*hexutil.Big)(terms.MaxFeePerGas), "maxPriorityFeePerGas": (*hexutil.Big)(terms.MaxPriorityFeePerGas)}
	if err = v.el.Client().CallContext(ctx, &plan.Simulation, "eth_call", args, at); err != nil {
		return DeliveryPlan{}, fmt.Errorf("delivery simulation: %w", err)
	}
	plan.Transaction, err = v.transaction(ctx, data)
	if err != nil {
		return DeliveryPlan{}, err
	}
	return plan, nil
}
