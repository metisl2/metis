package txmanager

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/holiman/uint256"
)

// Expected hashes computed independently with viem keccak256(toRlp(fields)).
func TestIntentVectors(t *testing.T) {
	h := func(n int64) common.Hash { return common.BigToHash(big.NewInt(n)) }
	a := func(n int64) common.Address { return common.BigToAddress(big.NewInt(n)) }
	d := Domain{Genesis: h(1), ChainID: big.NewInt(10), Sender: a(2)}
	for _, tc := range []struct {
		i    Intent
		to   common.Address
		want string
	}{
		{Intent{Purpose: "execute", Messages: []common.Hash{h(6), h(5)}}, a(8), "0xb260a82e6f76a020e0a9fd2f5202e8bc96cee87ab7c23172b60f079588227a47"},
		{Intent{Purpose: "publishDA", Publication: &Publication{Network: h(6), Target: "target", BatchID: h(5), Offset: 1, VersionedHashes: []common.Hash{h(9)}}}, a(8), "0x83e76914c283e554a1215cace8494249788cc318f2444eed6fa9e056ac162f21"},
		{Intent{Purpose: "publishDA", Publication: &Publication{Network: h(6), Target: "target", BatchID: h(5), Offset: 1, VersionedHashes: []common.Hash{h(9), h(10)}}}, a(8), "0x1dbd8bc11af8bf1b1c8b6bc8c2af9cd2ce6a901f659f732316c15cdf8373afa7"},
		{Intent{Purpose: CancelPurpose, Cancels: h(7)}, a(2), "0xff40b7ae91bc19d21117adda4f2d5b7d33a160c375e181f6490bf9e295197b62"},
	} {
		tc.i.Authorization = h(4)
		if tc.i.Publication == nil {
			tc.i.ProtocolVersion = 1
		}
		tx := types.NewTx(&types.DynamicFeeTx{To: &tc.to})
		id, e := d.IntentID(7, tc.i, tx)
		if e != nil || id.Hex() != tc.want {
			t.Fatal(tc.i.Purpose, id, e)
		}
	}
}

func TestMarketQuote(t *testing.T) {
	b := big.NewInt
	for _, tt := range []struct {
		old, market, limit, expected int64
		pct                          uint64
	}{
		{0, 0, 15, 1, 10}, {1, 0, 15, 2, 10}, {11, 1, 15, 13, 10}, {11, 20, 15, 15, 10}, {14, 20, 15, 0, 10}, {11, 0, 20, 17, 50},
	} {
		old := types.NewTx(&types.DynamicFeeTx{GasTipCap: b(tt.old), GasFeeCap: b(30)})
		q, e := MarketQuote(b(1), b(tt.market), nil, Quote{Fee: b(60), Tip: b(tt.limit)}, old, tt.pct)
		if tt.expected == 0 {
			if !errors.Is(e, ErrFeeCap) {
				t.Fatal(tt, e)
			}
			continue
		}
		if e != nil || q.Tip.Int64() != tt.expected || q.Fee.Int64() < 33 {
			t.Fatal(tt, q, e)
		}
	}
	old := types.NewTx(&types.BlobTx{GasTipCap: uint256.NewInt(5), GasFeeCap: uint256.NewInt(8), BlobFeeCap: uint256.NewInt(5)})
	q, e := MarketQuote(b(1), b(1), b(2), Quote{b(10), b(16), b(10)}, old, 1)
	if e != nil || q.Tip.Int64() != 10 || q.Fee.Int64() != 16 || q.Blob.Int64() != 10 {
		t.Fatal(q, e)
	}
	for _, limits := range []Quote{{b(9), b(16), b(10)}, {b(10), b(15), b(10)}, {b(10), b(16), b(9)}} {
		if _, e = MarketQuote(b(1), b(1), b(2), limits, old, 1); !errors.Is(e, ErrFeeCap) {
			t.Fatal(limits, e)
		}
	}
	q, e = MarketQuote(b(7), b(2), nil, Quote{Tip: b(8), Fee: b(100)}, nil, 10)
	if e != nil || q.Tip.Int64() != 2 || q.Fee.Int64() != 16 {
		t.Fatal(q, e)
	}
}

func TestRecoveryClock(t *testing.T) {
	now := time.Unix(1000, 0)
	r := Record{Versions: []Version{{Created: now, Raw: []byte{1}, Attempts: 1, History: []Attempt{{At: now, Result: Unknown}}, NextReplay: now.Add(10 * time.Second)}}}
	p := Defaults(false)
	check := func(seconds int, allowReplay, allowReplace bool, want Action) {
		t.Helper()
		if got := r.Decide(now.Add(time.Duration(seconds)*time.Second), p, allowReplay, allowReplace, false); got != want {
			t.Fatal(seconds, got, want)
		}
	}
	check(9, true, true, Wait)
	check(10, true, true, Replay)
	check(200, false, true, Wait)
	v := &r.Versions[0]
	v.LastSeen, v.AcceptedAt = now, now
	check(10, true, true, Wait)
	check(60, true, true, Replace)
	check(60, true, false, Wait)
	v.UnseenSince = now.Add(60 * time.Second)
	check(61, true, false, Wait)
	check(70, true, false, Replay)
	v.LastSeen, v.AcceptedAt, v.UnseenSince = time.Time{}, time.Time{}, time.Time{}
	v.History[0].Result = classify(errors.New("transaction gas price below minimum: gas tip cap 1, minimum needed 2"))
	check(29, true, true, Wait)
	check(30, true, true, Replace)
	check(30, true, false, Wait)
	v.History[0].Result = Insufficient
	check(10, true, true, Replay)
	v.History[0].Result = Rejected
	check(200, true, true, Wait)
	v.History[0].Result = Unknown
	v.Attempts = 4
	check(200, true, true, Wait)
	v.AcceptedAt = now
	v.History[0].Result = Accepted
	check(59, true, true, Wait)
	check(60, true, true, Replace)
	check(60, true, false, Wait)
	v.Attempts = 1
	v.UnseenSince = now
	check(59, true, true, Replay)
	check(60, true, true, Replace)
	check(60, true, false, Replay)
	v.UnseenSince = time.Time{}
	v.History[0].Result = Underpriced
	check(29, true, true, Wait)
	check(30, true, true, Replace)
	r.AutoReplacements = 3
	check(200, true, true, Wait)
	r.AutoReplacements = 0
	v.Purpose = CancelPurpose
	check(200, true, true, Wait)
}

func TestUnknownManualBroadcastClock(t *testing.T) {
	p := Defaults(true)
	now := time.Unix(1000, 0)
	first := now.Add(-p.StaleAfter)
	r := Record{Versions: []Version{{
		OperationID: "manual", Created: first, Attempts: 2, UnseenSince: first,
		History: []Attempt{{At: first, Result: Unknown}, {At: now, Result: Unknown}},
	}}}
	if r.ManualRecoveryRequired(now.Add(p.StaleAfter-time.Second), p) {
		t.Fatal("alert used the first attempt instead of the latest one")
	}
	due := now.Add(p.StaleAfter)
	if !r.ManualRecoveryRequired(due, p) || r.Decide(due, p, true, true, true) != Wait {
		t.Fatal("missing manual recovery or allowed automatic spending")
	}
	// A pool sighting after a lost response starts the acceptance clock.
	v := &r.Versions[0]
	v.AcceptedAt, v.LastSeen, v.UnseenSince = due, due, due.Add(time.Second)
	if r.ManualRecoveryRequired(due.Add(p.Backoff+time.Second), p) || !r.ManualRecoveryRequired(due.Add(p.StaleAfter), p) {
		t.Fatal("alert did not follow observed acceptance")
	}
}

func TestReplayAfterFeeCap(t *testing.T) {
	now := time.Unix(1000, 0)
	p := Defaults(true)
	accepted := now.Add(-p.StaleAfter)
	old := types.NewTx(&types.BlobTx{GasTipCap: uint256.NewInt(2), GasFeeCap: uint256.NewInt(8), BlobFeeCap: uint256.NewInt(5)})
	absent := now.Add(-p.Backoff)
	for _, tc := range []struct {
		name       string
		allow      bool
		unseen     time.Time
		attempts   uint64
		base, blob int64
		want       bool
	}{
		{"at limits", true, absent, 3, 8, 5, true},
		{"permission withdrawn", false, absent, 1, 8, 5, false},
		{"pending", true, time.Time{}, 1, 8, 5, false},
		{"backoff", true, absent.Add(time.Nanosecond), 1, 8, 5, false},
		{"replay exhausted", true, absent, 4, 8, 5, false},
		{"execution underpriced", true, absent, 1, 9, 5, false},
		{"blob underpriced", true, absent, 1, 8, 6, false},
	} {
		v := Version{Created: accepted, AcceptedAt: accepted, LastSeen: accepted, UnseenSince: tc.unseen, Attempts: tc.attempts, History: []Attempt{{At: accepted, Result: Accepted}}}
		r := Record{Versions: []Version{v}}
		if got := r.ReplayAfterFeeCap(now, p, tc.allow, old, big.NewInt(tc.base), big.NewInt(tc.blob)); got != tc.want {
			t.Errorf("%s: replay = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestAccountAndPermissionExposure(t *testing.T) {
	id, cancel := common.Hash{1}, common.Hash{2}
	d := Domain{ChainID: big.NewInt(1), Sender: common.Address{1}, Genesis: common.Hash{1}}
	root := t.TempDir()
	if err := createJournal(root, d); err != nil {
		t.Fatal(err)
	}
	m, err := Open(root, d, feeCut{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	version := func(auth common.Hash, cost int64) Version {
		return Version{Authorization: auth, SigningAttempts: 1, Reservation: &Reservation{OperatingTotalWei: big.NewInt(cost), ValueWei: new(big.Int), MaxExecutionFeeWei: big.NewInt(cost)}}
	}
	r := Record{Versions: []Version{version(id, 100), version(id, 140), version(cancel, 120)}}
	if err = m.save(0, r, nil); err != nil {
		t.Fatal(err)
	}
	if err = m.save(1, Record{Versions: []Version{version(id, 40)}}, nil); err != nil {
		t.Fatal(err)
	}
	account, permit, err := m.pendingSpend(0, 0, cancel, new(big.Int))
	if err != nil || account.Int64() != 180 || permit.Int64() != 120 {
		t.Fatal(account, permit, err)
	}
	r.Included = &Inclusion{Authorization: cancel, ExecutionFee: big.NewInt(85)}
	next := uint64(1)
	if err = m.save(0, r, &next); err != nil {
		t.Fatal(err)
	}
	remaining, err := m.AccountExposure()
	if err != nil || remaining.OperatingTotalWei.Int64() != 40 {
		t.Fatal(remaining, err)
	}
	cost, err := spendTotal(m.db, permissionKey(cancel))
	if err != nil || cost.Int64() != 85 {
		t.Fatal(cost, err)
	}
}

func TestBroadcastClassification(t *testing.T) {
	for _, tt := range []struct {
		message string
		result  Result
	}{
		{"already known", Accepted}, {"replacement transaction underpriced", Underpriced},
		{"transaction gas price below minimum: gas tip cap 1, minimum needed 2", Underpriced},
		{"transaction gas price below minimum: blob fee cap 0, minimum needed 1", Underpriced},
		{"nonce too low: address 0x1", LowNonce}, {"nonce too high", HighNonce},
		{"insufficient funds for gas * price + value: have 1", Insufficient},
		{"intrinsic gas too low: have 0", Rejected}, {"unknown upstream: nonce too low", Unknown}, {"503 Service Unavailable", Unknown},
	} {
		if got := classify(errors.New(tt.message)); got != tt.result {
			t.Fatal(tt, got)
		}
	}
}

func TestInterruptedReplacement(t *testing.T) {
	for _, raw := range [][]byte{nil, {1}} {
		r := Record{Versions: []Version{{SigningAttempts: 1, Raw: raw}}}
		if r.HasBroadcastAttempt() || r.Decide(time.Now(), Defaults(true), false, false, false) != Resume {
			t.Fatal("first send blocked")
		}
		r.Versions = append([]Version{{Attempts: 1}}, r.Versions...)
		if r.Decide(time.Now(), Defaults(true), true, false, false) != Wait {
			t.Fatal("revoked replacement resumed")
		}
		action := r.Decide(time.Now(), Defaults(true), false, true, false)
		if action != ResumeReplacement || action.Permitted(true, false) || !r.HasBroadcastAttempt() {
			t.Fatal("lost replacement or prior attempt")
		}
	}
}

func TestUnbroadcastFeeIncrease(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, blob := range []bool{false, true} {
		p := Defaults(blob)
		r := Record{Versions: []Version{{Created: now, SigningAttempts: 1}}}
		decide := func(at time.Time, allowed bool) Action { return r.Decide(at, p, true, allowed, true) }
		due := now.Add(p.BumpCooldown)
		if decide(due, true) != Resume {
			t.Fatal("unknown signing result must resume the exact request")
		}
		r.Versions[0].Raw = []byte{1}
		if decide(now, true) != Wait || decide(due, false) != Wait || decide(due, true) != Replace {
			t.Fatal("signed first send ignored cooldown or replacement permission", blob)
		}
		r.Versions = append(r.Versions, Version{Created: due, SigningAttempts: 1})
		due = due.Add(p.BumpCooldown)
		if decide(due, true) != ResumeReplacement || decide(due, false) != Wait {
			t.Fatal("unknown replacement must keep its original authorization")
		}
		r.Versions[1].Raw = []byte{2}
		r.AutoReplacements = 1
		if decide(due, true) != Replace {
			t.Fatal("signed replacement stuck before first broadcast")
		}
		r.AutoReplacements = p.MaxAutoReplacements
		if decide(due, true) != Wait || r.Decide(due, p, true, true, false) != ResumeReplacement {
			t.Fatal("replacement limit or falling fee ignored")
		}
	}
}

func TestPublicationSidecar(t *testing.T) {
	blobs := make([]kzg4844.Blob, 2)
	blobs[1][8] = 1
	commitments := make([]kzg4844.Commitment, 2)
	for j := range blobs {
		c, err := kzg4844.BlobToCommitment(&blobs[j])
		if err != nil {
			t.Fatal(err)
		}
		commitments[j] = c
	}
	sidecar := types.NewBlobTxSidecar(types.BlobSidecarVersion0, blobs, commitments, nil)
	if err := sidecar.ToV1(); err != nil {
		t.Fatal(err)
	}
	hashes := sidecar.BlobHashes()
	p := &Publication{Network: common.Hash{1}, Target: "test", BatchID: common.Hash{2}, Offset: 3, VersionedHashes: hashes}
	tx := types.NewTx(&types.BlobTx{Sidecar: sidecar, BlobFeeCap: uint256.NewInt(1), BlobHashes: hashes})
	if err := checkBlob(tx, p); err != nil {
		t.Fatal(err)
	}
	reversed := []common.Hash{hashes[1], hashes[0]}
	wrongTx := types.NewTx(&types.BlobTx{Sidecar: sidecar, BlobFeeCap: uint256.NewInt(1), BlobHashes: reversed})
	if checkBlob(wrongTx, p) == nil {
		t.Fatal("accepted reordered transaction hashes")
	}
	for _, change := range []string{"order", "length", "proof", "truncated", "commitment", "blob"} {
		s := sidecar.Copy()
		switch change {
		case "order":
			s.Blobs[0], s.Blobs[1] = s.Blobs[1], s.Blobs[0]
			s.Commitments[0], s.Commitments[1] = s.Commitments[1], s.Commitments[0]
			for j := range kzg4844.CellProofsPerBlob {
				k := j + kzg4844.CellProofsPerBlob
				s.Proofs[j], s.Proofs[k] = s.Proofs[k], s.Proofs[j]
			}
			if err := kzg4844.VerifyCellProofs(s.Blobs, s.Commitments, s.Proofs); err != nil {
				t.Fatal("reordered sidecar must be valid on its own", err)
			}
		case "length":
			s.Blobs = s.Blobs[:1]
		case "proof":
			s.Proofs[len(s.Proofs)-1][4] ^= 1
		case "truncated":
			s.Proofs = s.Proofs[:len(s.Proofs)-1]
		case "commitment":
			s.Commitments[1][4] ^= 1
		case "blob":
			s.Blobs[1][3] ^= 1
		}
		if checkBlob(tx.WithBlobTxSidecar(s), p) == nil {
			t.Fatal("accepted invalid sidecar", change)
		}
	}
}
