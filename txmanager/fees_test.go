package txmanager

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

type feeCut struct {
	Chain
	header  *types.Header
	winning common.Hash
}

func (c feeCut) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return c.header, nil
}

func (c feeCut) TransactionReceipt(_ context.Context, h common.Hash) (*types.Receipt, error) {
	if h != c.winning {
		return nil, ethereum.NotFound
	}
	return &types.Receipt{TxHash: h, BlockHash: c.header.Hash(), BlockNumber: c.header.Number, EffectiveGasPrice: big.NewInt(2), GasUsed: 5}, nil
}

func (c feeCut) DACharge(_ context.Context, h, block common.Hash, execution *big.Int) (*big.Int, error) {
	if h != c.winning || block != c.header.Hash() || execution.Cmp(big.NewInt(10)) != 0 {
		return nil, errors.New("wrong charge")
	}
	return big.NewInt(15), nil
}

func TestDAExposureAndReceiptAcrossVersions(t *testing.T) {
	chain := feeCut{header: &types.Header{Number: big.NewInt(6)}, winning: common.Hash{9}}
	domain := Domain{ChainID: big.NewInt(44), Genesis: common.Hash{2}, Sender: common.Address{3}}
	nonce := uint64(0)
	dir := t.TempDir()
	if err := createJournal(dir, domain); err != nil {
		t.Fatal(err)
	}
	open := func() *Manager {
		m, err := openJournal(dir, domain, chain, nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := open()
	defer func() { _ = m.Close() }()
	auth := common.Hash{4}
	version := func(n uint64, cap int64, price uint64, margin int64) Version {
		tx := types.NewTx(&types.DynamicFeeTx{ChainID: domain.ChainID, Nonce: n, Gas: 10, GasFeeCap: big.NewInt(cap), Value: big.NewInt(3)})
		estimated := new(big.Int).SetUint64(price * 2)
		q := &DAQuote{ExecutionTime: 1, Parent: common.Hash{1}, ProtocolVersion: 1, Units: 2, PriceWei: price, EstimateWei: estimated, EstimatedNetworkFeeWei: new(big.Int).Add(estimated, big.NewInt(10)), ReserveWei: new(big.Int).Add(estimated, big.NewInt(margin))}
		risk, err := reservation(tx, q)
		if err != nil {
			t.Fatal(err)
		}
		blob, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return Version{Unsigned: blob, Authorization: auth, Reservation: risk}
	}
	first := version(0, 4, 5, 2) // signed hard cost 43, DA reserve 12; actual DA will be 15.
	first.SigningAttempts = 2    // one response lost before a later successful retry
	first.Raw = []byte{1}
	first.Hash = chain.winning
	bump := version(0, 8, 2, 2) // higher competing authorized total 89; signature reply unknown.
	rec := Record{Versions: []Version{first, bump}}
	if err := m.save(0, rec, nil); err != nil {
		t.Fatal(err)
	}
	if err := m.save(1, Record{Versions: []Version{version(1, 2, 3, 1)}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	// These synthetic liabilities intentionally lack authentic signatures.
	if bad, e := Open(dir, domain, chain, nil, nil); e == nil {
		_ = bad.Close()
		t.Fatal("opened unauthenticated pending records")
	}
	m = open()
	risk, err := m.AccountExposure()
	if err != nil || !risk.UnboundedDA || risk.UnknownSignatures != 3 || risk.MaxSignedFieldsWei.Cmp(big.NewInt(106)) != 0 || risk.OperatingTotalWei.Cmp(big.NewInt(119)) != 0 {
		t.Fatal("same nonce max, distinct nonce sum", risk, err)
	}
	// Lower fee version wins. Do not use the most recently staged DA budget.
	rec.Included, err = m.findInclusion(t.Context(), View{chain.header}, rec.Versions)
	if err != nil || rec.Included == nil || rec.Included.ActualDAWei.Cmp(big.NewInt(15)) != 0 || rec.Included.DAOverReserveWei.Cmp(big.NewInt(3)) != 0 {
		t.Fatal(rec.Included, err)
	}
	advance := nonce + 1
	if err = m.save(nonce, rec, &advance); err != nil {
		t.Fatal(err)
	}
	if err = m.checkSpending(auth); err == nil {
		t.Fatal("overrun authorized new work")
	}
	if err = m.checkSpending(common.Hash{5}); err != nil {
		t.Fatal("independent authorization", err)
	}
	if err = m.save(nonce, rec, &nonce); err != nil {
		t.Fatal(err)
	}
	if err = m.checkSpending(auth); err != nil {
		t.Fatal("reorg retained orphaned charge", err)
	}
	restored, err := m.AccountExposure()
	if err != nil || restored.OperatingTotalWei.Cmp(risk.OperatingTotalWei) != 0 {
		t.Fatal("reorg lost signed liability", restored, err)
	}
	// The same block can become canonical again. Restore its charge
	// without counting another inclusion or another overrun.
	pending, err := m.Record(nonce)
	if err != nil {
		t.Fatal(err)
	}
	pending.Included = rec.Included
	if err = m.save(nonce, pending, &advance); err != nil {
		t.Fatal(err)
	}
	snapshot, err := m.Snapshot(0, nil)
	c := snapshot.Counters
	if err != nil || c.Inclusion != 1 || c.Reorg != 1 || c.DAOverrun != 1 || c.NetworkFeeWei.Cmp(big.NewInt(25)) != 0 || c.CanonicalFeeWei.Cmp(big.NewInt(25)) != 0 {
		t.Fatal("reinstated receipt", c, err)
	}
	for _, tc := range []struct {
		name, version string
	}{
		{"missing", `{}`},
		{"null", `{"Reservation":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The first version is a valid Ethereum reservation without a DA quote.
			raw := []byte(`{"Versions":[{"Reservation":{"ValueWei":1,"MaxExecutionFeeWei":2,"OperatingTotalWei":3,"DAExposure":"NO_ADDITIONAL_DA_FEE"}},` + tc.version + `]}`)
			if err := m.db.Set(nonceKey(2), raw, pebble.Sync); err != nil {
				t.Fatal(err)
			}
			const want = "nonce 2 version 2: missing fee reservation"
			if _, err := m.Record(2); err == nil || err.Error() != want {
				t.Fatalf("read nonce: got %v, want %q", err, want)
			}
			if _, err := m.AccountExposure(); err == nil || err.Error() != want {
				t.Fatalf("account exposure: got %v, want %q", err, want)
			}
		})
	}
}

// Actual canonical fees and pending liabilities are deliberately distinct.
// One older version can win across midnight and later be removed by a reorg.
func TestSpendingLimitsAcrossReconciliation(t *testing.T) {
	chain := feeCut{header: &types.Header{Number: big.NewInt(6), Time: secondsPerUTCDay - 1}}
	dir := t.TempDir()
	domain := Domain{ChainID: big.NewInt(44), Genesis: common.Hash{2}, Sender: common.Address{3}}
	if err := createJournal(dir, domain); err != nil {
		t.Fatal(err)
	}
	open := func() *Manager {
		m, err := openJournal(dir, domain, chain, nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := open()
	defer func() { _ = m.Close() }()
	id, other := common.Hash{1}, common.Hash{2}
	pending := func(auth common.Hash, total int64) Version {
		return Version{Authorization: auth, SigningAttempts: 1, Reservation: &Reservation{OperatingTotalWei: big.NewInt(total)}}
	}
	r := Record{Versions: []Version{pending(id, 40), pending(other, 60), pending(id, 50)}}
	if err := m.save(0, r, nil); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = open()
	check := func(name string, nonce uint64, auth common.Hash, day, limit, balance, floor, candidate int64, pass bool) {
		t.Helper()
		p := &SpendingApproval{Balance: big.NewInt(balance), Daily: big.NewInt(day), Cumulative: big.NewInt(limit), MinimumBalance: big.NewInt(floor)}
		err := m.authorizeSpend(t.Context(), View{chain.header}, auth, nonce, big.NewInt(candidate), p)
		if pass && err != nil || !pass && !errors.Is(err, ErrBudget) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	check("competing versions at same nonce", 0, id, 60, 50, 70, 10, 45, true)
	check("unknown signature and new nonce", 1, id, 89, 90, 100, 10, 30, false)
	check("authorization total", 1, id, 90, 79, 100, 10, 30, false)
	check("minimum retained at equality", 1, id, 90, 80, 100, 10, 30, true)
	check("minimum retained one wei short", 1, id, 90, 80, 99, 10, 30, false)
	r.Included = &Inclusion{Authorization: id, BlockTime: chain.header.Time, ExecutionFee: big.NewInt(12), ActualDAWei: big.NewInt(3)}
	next := uint64(1)
	if err := m.save(0, r, &next); err != nil {
		t.Fatal(err)
	}
	check("actual receipt replaces all versions", 1, id, 44, 45, 100, 0, 30, false)
	chain.header.Time++
	check("next UTC day", 1, id, 30, 45, 100, 0, 30, true)
	check("authorization survives midnight", 1, id, 30, 44, 100, 0, 30, false)
	check("new authorization", 1, other, 30, 30, 100, 0, 30, true)
	next = 0
	if err := m.save(0, r, &next); err != nil {
		t.Fatal(err)
	}
	check("reorg restores unresolved competitors", 1, id, 90, 80, 100, 10, 30, true)
	check("reorg restores liability", 1, id, 89, 80, 100, 10, 30, false)
}
