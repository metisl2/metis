package node

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha3"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/execution"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/storage"
)

func TestMaximumNormalRevealDictionary(t *testing.T) {
	t.Parallel()
	f := newRequestNodes(t, testgenesis.Approved(t))
	f.normal(f.creationTransactions(protocol.MaxKeyRevealsPerCandidate, f.n.native.MinBond)...)
	reveals := f.creationReveals(1, protocol.MaxKeyRevealsPerCandidate)
	f.withReveals(reveals)
	schedule := f.n.image.Schedule
	m, blobs, err := da.BuildBatch([][]byte{f.steps[len(f.steps)-1].Record}, schedule, f.n.image.GenesisAnchorRoot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	records, dictionary, err := da.RecoverBatchWithKeys(m, blobs, nil, schedule, f.n.image.GenesisAnchorRoot())
	if err != nil || len(records) != 1 || len(dictionary) != 16 {
		t.Fatalf("recovered %d records and %d keys: %v", len(records), len(dictionary), err)
	}
	dictionaryBytes := 4
	for _, reveal := range reveals {
		key := protocol.SigningKey{Algorithm: reveal.Algorithm, PublicKey: reveal.PublicKey}
		id := key.ID(protocol.NetworkInstanceID(f.n.image.NetworkInstanceID()))
		if !key.Equal(dictionary[id]) {
			t.Fatalf("missing opening for request %d", reveal.Sequence)
		}
		dictionaryBytes += 38 + len(key.PublicKey)
	}
	// A single NONE segment also fits if the canonical record consumes its entire record envelope.
	framedRecord := 4 + protocol.MaxRecordBytes
	worstCarrier := 4 + 22 + framedRecord + dictionaryBytes
	if framedRecord > da.MaxSegmentBytes || worstCarrier > da.MaxBatchBytes || (worstCarrier+da.BlobCapacity-1)/da.BlobCapacity > da.MaxBatchBlobs {
		t.Fatal("maximum record and all distinct reveal keys exceed carrier capacity")
	}
}

func TestMaximumEvidenceRecord(t *testing.T) {
	t.Parallel()

	// Keep 14 authenticated openings in the carrier's public-key dictionary.
	image, m := auctionGenesis(t, 50)
	f := newRequestHistory(t, image)
	f.Manifest = m
	growSequencers(t, f, m, protocol.MaxSequencers)
	offers := fullResourceBidSet(t, f)
	before := f.n.head
	evidence := sha3.SumSHAKE256([]byte("Metis M0.8 maximum candidate"), protocol.MinCandidateBytes)
	// An invalid first SSZ offset leaves all original bytes attributable to the signer.
	const transactionsOffset = 0 // CandidateInput starts with the transaction offset.
	copy(evidence[transactionsOffset:transactionsOffset+4], []byte{255, 255, 255, 255})
	offers = append(offers, malformedResourceOffer(f, evidence))
	raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: offers})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	checkFullAuctionReceipts(t, f, r)
	if r.Header.Kind != uint8(protocol.InvalidPayload) || r.Decision.Predicate != consensus.InvalidCandidateSSZ || !bytes.Equal(r.OriginalInput, evidence) {
		t.Fatal("incorrect signed maximum evidence")
	}
	schedule := f.n.image.Schedule
	single, blobs, err := da.BuildBatch([][]byte{raw}, schedule, f.n.image.GenesisAnchorRoot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	singleRecords, err := da.RecoverBatch(single, blobs, schedule, f.n.image.GenesisAnchorRoot())
	if err != nil || len(singleRecords) != 1 || !sameReplayBytes(singleRecords[0], raw) {
		t.Fatal("raw record recovery", err)
	}
	if single.EncodedLength != 492 || len(blobs) != 1 || singleRecords[0].SizeSSZ() != 804 || singleRecords[0].ExpandedSize() != 1049380 {
		t.Fatal("incorrect public or native size", single)
	}
	full, err := singleRecords[0].WithCandidate(evidence)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := full.WithWitnesses(r.RawSignatures(), r.SignerKeys, r.KeyRevealWitnesses)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := protocol.MarshalSSZ(restored)
	if err != nil || !bytes.Equal(recovered, raw) {
		t.Fatal("native reassembly", err)
	}
	altered := *r
	altered.OriginalInput = bytes.Clone(evidence)
	altered.OriginalInput[len(evidence)/2] ^= 1
	replaced, err := protocol.MarshalSSZ(&altered)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.replica.Import(t.Context(), replaced); err == nil || f.replica.Head() != before {
		t.Fatal("replaced evidence advanced the common head", err)
	}
	f.installRecord(recovered)
	if f.replica.head.E != before.E || f.replica.head.ExecutionRoot != before.ExecutionRoot || f.replica.native.Custody.PendingPenaltyGwei != 3 {
		t.Fatal("incorrect imported penalty or execution head")
	}
	records := make([][]byte, f.replica.head.H)
	for i := range records {
		records[i], err = f.replica.Records().InstalledRecord(uint64(i + 1))
		if err != nil {
			t.Fatal(err)
		}
	}
	manifest, carriers, err := da.BuildBatch(records, schedule, f.n.image.GenesisAnchorRoot(), nil)
	if err != nil || manifest.LastBlockID != f.replica.head.BlockID || len(carriers) != 1 || manifest.EncodedLength != 40746 {
		t.Fatal("batch does not bind installed history", err)
	}
	if _, _, err := da.BuildBatch([][]byte{records[0], records[2]}, schedule, f.n.image.GenesisAnchorRoot(), nil); err == nil {
		t.Fatal("accepted skipped record")
	}
	batch, err := manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	// Reframe the same history in one NONE segment for an independent carrier layout.
	original, err := da.Unpack(carriers, int(manifest.EncodedLength))
	if err != nil {
		t.Fatal(err)
	}
	var body []byte
	rest := original[4 : 4+binary.LittleEndian.Uint32(original)]
	var prior byte
	for range records {
		if binary.LittleEndian.Uint16(rest) != 0 || binary.LittleEndian.Uint32(rest[2:]) != 1 {
			t.Fatal("expected one NONE record")
		}
		n := binary.LittleEndian.Uint32(rest[22:])
		record := rest[26 : 26+n]
		rest = rest[26+n:]
		skip := 0
		if prior != 0 {
			skip = 152
			if prior != byte(protocol.Normal) {
				skip += 32
			}
		}
		body = binary.LittleEndian.AppendUint32(body, uint32(len(record)-skip))
		body = append(body, record[0])
		body = append(body, record[1+skip:]...)
		prior = record[0] & 3
	}
	if len(rest) != 0 {
		t.Fatal("extra records")
	}
	joined := binary.LittleEndian.AppendUint16(nil, 0)
	joined = binary.LittleEndian.AppendUint32(joined, uint32(len(records)))
	joined = binary.LittleEndian.AppendUint64(joined, uint64(len(body)))
	joined = binary.LittleEndian.AppendUint64(joined, uint64(len(body)))
	stream := binary.LittleEndian.AppendUint32(nil, uint32(len(joined)+len(body)))
	stream = append(stream, joined...)
	stream = append(stream, body...)
	stream = append(stream, original[4+binary.LittleEndian.Uint32(original):]...)
	if len(stream) != 40224 {
		t.Fatal("single segment size", len(stream))
	}
	repacked, err := da.Pack(stream)
	if err != nil {
		t.Fatal(err)
	}
	alternate := manifest
	alternate.EncodedLength = uint64(len(stream))
	reframedHashes, err := da.BlobHashes(repacked)
	if err != nil {
		t.Fatal(err)
	}
	alternate.BlobHashesRoot = da.BlobHashRoot(reframedHashes)
	blobHashes, err := da.BlobHashes(carriers)
	if err != nil {
		t.Fatal(err)
	}
	repackedID, err := alternate.ID()
	if err != nil || repackedID == batch {
		t.Fatal("reframed batch identity", err)
	}
	for _, carrier := range []struct {
		m      da.BatchManifest
		hashes []common.Hash
		blobs  []kzg4844.Blob
	}{{manifest, blobHashes, carriers}, {alternate, reframedHashes, repacked}} {
		decoded, err := da.RecoverIndexedBatch(carrier.m, carrier.blobs, carrier.hashes, schedule, f.n.image.GenesisAnchorRoot())
		if err != nil || len(decoded) != len(records) {
			t.Fatal("complete Blob recovery", len(decoded), err)
		}
		for i := range decoded {
			if !sameReplayBytes(decoded[i], records[i]) {
				t.Fatal("reframed replay", i)
			}
		}
	}
	vector, err := json.MarshalIndent(struct {
		Network, Settlement, Batch, ReframedBatch        common.Hash
		Manifest, ReframedManifest                       da.BatchManifest
		BlobVersionedHashes, ReframedBlobVersionedHashes []common.Hash
	}{r.Header.NetworkInstanceID, common.HexToHash("0x02"), batch, repackedID, manifest, alternate, blobHashes, reframedHashes}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	vector = append(vector, '\n')
	const path = "../spec/testvectors/da/maximum-record-blobs.json"
	if output := os.Getenv("METIS_MAX_RECORD_BLOBS"); output != "" {
		if err := os.WriteFile(output, vector, 0600); err != nil {
			t.Fatal(err)
		}
	} else if want, err := os.ReadFile(path); err != nil || !bytes.Equal(vector, want) {
		t.Fatalf("maximum record Blob vector mismatch: %v", err)
	}
	blobs[0][3] ^= 1
	if _, err := da.RecoverBatch(single, blobs, schedule, f.n.image.GenesisAnchorRoot()); err == nil {
		t.Fatal("accepted false record count")
	}
	t.Logf("record=%d segment=%d blobs=%d id=%s penaltyGwei=%d", len(raw), single.EncodedLength, len(blobs), f.replica.head.BlockID, f.replica.native.Custody.PendingPenaltyGwei)
}

// The SSZ fixed section includes offsets and the decision evidence union.
func TestRecordSizeEnvelope(t *testing.T) {
	const signatureBytes = 3309
	const base = 16 + 804 + 2*(4+signatureBytes) // Four offsets, unsigned auction and signatures.
	for _, kind := range []protocol.CommitResult{protocol.Normal, protocol.NoReveal, protocol.InvalidPayload} {
		for _, round := range []uint64{0, 1} {
			r := protocol.Record{Header: protocol.ResultHeader{Kind: uint8(kind)}}
			r.Winner.Signature = make([]byte, signatureBytes)
			r.Signature = make([]byte, signatureBytes)
			if kind != protocol.NoReveal {
				r.OriginalInput = make([]byte, protocol.MaxCandidateBytes)
			}
			want := base + len(r.OriginalInput)
			r.Decision.DecisionWindowStart = round + 7
			raw, err := protocol.MarshalSSZ(&r)
			if err != nil || len(raw) != want || want > protocol.MaxRecordBytes {
				t.Fatalf("kind %d round %d: size %d want %d: %v", kind, round, len(raw), want, err)
			}
		}
	}
}

func auctionGenesis(t *testing.T, count int) (*genesis.Image, *genesis.Manifest) {
	t.Helper()
	m, err := jsonfile.Read[genesis.Manifest]("../spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	m.MinBondGwei, m.MaxBidGwei, m.Economics.SlashBPS = 100, 200, 1
	m.MaxBondGwei, m.MaxBondBoostBPS = 1000, 2000
	for _, member := range m.Sequencers {
		m.LiquidGwei += member.BondGwei + member.BidBalanceGwei
	}
	m.Sequencers = m.Sequencers[:min(count, len(m.Sequencers))]
	for i := range count {
		if i >= len(m.Sequencers) {
			key, err := crypto.ToECDSA(common.Hash{31: byte(100 + i)}.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			fixture := testkeys.Key{Private: key}
			pub, owner := fixture.PublicKey(), fixture.Address()
			digest := protocol.SequencerGenesisProofDigest(protocol.NetworkInstanceID(m.Instance), uint64(i), owner, owner, pub)
			pop, err := fixture.SignDigest(t.Context(), digest)
			if err != nil {
				t.Fatal(err)
			}
			m.Sequencers = append(m.Sequencers, genesis.Member{Owner: owner,
				Algorithm: pub.Algorithm, Key: pub.PublicKey, ProofOfPossession: hexutil.Bytes(pop), Beneficiary: owner,
			})
		}
		member := &m.Sequencers[i]
		member.BondGwei, member.BidBalanceGwei = 200, 200
		m.LiquidGwei -= member.BondGwei + member.BidBalanceGwei
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	return testgenesis.FreshPackage(t, file), &m
}

func fullResourceBidSet(t *testing.T, f *requestHistory) []consensus.Offer {
	t.Helper()
	offers := []consensus.Offer{{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1}}}
	for i := 2; i < protocol.MaxSequencers; i++ {
		signer := sequencerSigner(t, t.TempDir(), byte(100+i))
		t.Cleanup(func() {
			if err := signer.Close(); err != nil {
				t.Error(err)
			}
		})
		offers = append(offers, consensus.Offer{Index: uint64(i), Signer: signer, Input: protocol.Quote{BidGwei: 1}})
	}
	return offers
}

// Genesis and dynamic growth exercise the same bidder set. Separate applicant
// keys pay for creation and later activate a positive bidding budget.
func TestBatchedSequencerGrowth(t *testing.T) {
	t.Parallel()
	img, manifest := auctionGenesis(t, 2)
	f := newRequestHistory(t, img)
	f.Manifest = manifest
	growSequencers(t, f, manifest, 18, 34, 50, 64)
	offers := append(fullResourceBidSet(t, f), consensus.Offer{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 2}})
	raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: offers})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	checkFullAuctionReceipts(t, f, r)
	f.installRecord(raw)
}

func growSequencers(t *testing.T, f *requestHistory, manifest *genesis.Manifest, targets ...int) {
	t.Helper()
	hub := f.n.frozen.Hub
	const bond = 200
	const applicantSeed = 30
	const operatorSeed = 100
	// Two 4M gas calls fit inside each applicant's 12M Gwei allotment at
	// the development BaseFee. Reserve the creation Bond separately.
	ownerCall := func(key testkeys.Key, nonce uint64, value *big.Int, method string, args ...any) []byte {
		t.Helper()
		data, err := f.hub.Pack(method, args...)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := types.SignNewTx(key.Private, types.LatestSigner(f.n.config), &types.DynamicFeeTx{
			ChainID: f.n.config.ChainID, Nonce: nonce, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2 * params.GWei),
			Gas: 4_000_000, To: &hub, Value: value, Data: data,
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	key := func(seed int) testkeys.Key {
		t.Helper()
		private, err := crypto.ToECDSA(common.Hash{31: byte(seed)}.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return testkeys.Key{Private: private}
	}
	start := len(manifest.Sequencers)
	initial := f.tx(3, manifest.HubOwner, 80_000_000, "")
	for _, end := range targets {
		var txs [][]byte
		if start == len(manifest.Sequencers) {
			txs = append(txs, initial)
		}
		first := f.n.native.ConsumedSequence + 1
		for i := start; i < end; i++ {
			payer, operator := key(applicantSeed+i), key(operatorSeed+i)
			value := new(big.Int).Add(f.keyRevealCharge(), big.NewInt(bond*params.GWei))
			txs = append(txs, f.tx(3, payer.Address(), 12_000_000+bond, ""),
				f.tx(4, hub, 0, "authorizeSequencerCreation", payer.Address()),
				ownerCall(payer, 0, value, "createSequencer", payer.Address(), uint64(bond), hubKeyReveal{f.keyID(operator.PublicKey().PublicKey), payer.Address(), new(big.Int)}))
		}
		f.normal(txs...)
		if len(f.n.native.Registered) != start {
			t.Fatal("admission allocated a member")
		}
		var reveals []revealFixture
		for i := start; i < end; i++ {
			reveals = append(reveals, f.reveal(first+uint64(i-start), key(operatorSeed+i).Private))
		}
		f.withReveals(reveals)
		if len(f.n.native.Registered) != end {
			t.Fatal("activation count", len(f.n.native.Registered), end)
		}
		for i := uint64(start); i < uint64(end); i++ {
			if f.n.native.ValidateBid(i, 0) != nil || f.n.native.ValidateBid(i, 1) == nil {
				t.Fatal("incorrect initial bidding capacity", i)
			}
		}
		start = end
	}
	for start := len(manifest.Sequencers); start < protocol.MaxSequencers; start += protocol.MaxRequestPrefix {
		var txs [][]byte
		for i := start; i < min(start+protocol.MaxRequestPrefix, protocol.MaxSequencers); i++ {
			txs = append(txs, ownerCall(key(applicantSeed+i), 1, big.NewInt(2*params.GWei), "topUpBid", uint64(i)))
		}
		f.normal(txs...)
	}
}

// These fixtures submit the highest bid last, after every other eligible member.
func checkFullAuctionReceipts(t *testing.T, f *requestHistory, r *protocol.Record) {
	t.Helper()
	receipts, err := f.val.BidReceipts(r.Open)
	if err != nil || len(receipts) != protocol.MaxSequencers {
		t.Fatalf("H%d: got %d bid receipts, want %d: %v", r.Open.Height, len(receipts), protocol.MaxSequencers, err)
	}
	seen := make(map[uint64]bool)
	round := f.replica.round()
	for _, receipt := range receipts {
		index := receipt.Bid.SequencerIndex
		if seen[index] {
			t.Fatalf("H%d: duplicate SequencerIndex %d", r.Open.Height, index)
		}
		seen[index] = true
		if err := round.ValidateEntry(&r.Open, r.Selection.AuctionID, receipt); err != nil {
			t.Fatalf("H%d: ineligible fixture bid from Sequencer %d: %v", r.Open.Height, index, err)
		}
	}
	last := receipts[len(receipts)-1]
	if last.Bid != r.Winner.Bid || last.Descriptor != r.Winner.Descriptor || !bytes.Equal(last.Signature, r.Winner.Signature) {
		t.Fatalf("H%d: the last and highest bid did not win", r.Open.Height)
	}
}

// Exercise full bid sets, the Amsterdam data floor and a signed recovery notice.
func TestMaximumRecoveryRecords(t *testing.T) {
	maximumRecovery(t, protocol.Normal, protocol.NoReveal, protocol.InvalidPayload)
}

func TestMaximumRecoveryNormal(t *testing.T)         { maximumRecovery(t, protocol.Normal) }
func TestMaximumRecoveryNoReveal(t *testing.T)       { maximumRecovery(t, protocol.NoReveal) }
func TestMaximumRecoveryInvalidPayload(t *testing.T) { maximumRecovery(t, protocol.InvalidPayload) }

func maximumRecovery(t *testing.T, outcomes ...protocol.CommitResult) {
	t.Helper()
	t.Parallel()
	var image *genesis.Image
	var m *genesis.Manifest
	if source := os.Getenv("METIS_GENESIS_SOURCE_DIR"); source != "" {
		manifest, err := genesis.ReadManifest(filepath.Join(source, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		if len(manifest.Sequencers) == protocol.MaxSequencers {
			image, m = testgenesis.Approved(t), &manifest
		}
	}
	if image == nil {
		image, m = auctionGenesis(t, protocol.MaxSequencers)
	}
	f := newRequestHistory(t, image)
	f.Manifest = m
	if len(outcomes) > 1 {
		f.normal()
		f.normal()
	}
	others := fullResourceBidSet(t, f)
	to := common.HexToAddress("0xabcd")
	input := protocol.Quote{BidGwei: 2}
	// Fill each transaction's data floor with the largest calldata fitting its gas share.
	const count = 8
	perTx := f.n.CurrentHeader().GasLimit / count
	sender, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	h := f.n.CurrentHeader()
	rules := f.n.config.Rules(h.Number, true, h.Time)
	base, err := core.FloorDataGas(rules, crypto.PubkeyToAddress(sender.PublicKey), &to, common.U2560, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, (perTx-base)/(params.TxTokenPerNonZeroByte*params.TxCostFloorPerToken7976))
	for i := range uint64(count) {
		tx, err := types.SignNewTx(sender, types.LatestSigner(f.n.config), &types.DynamicFeeTx{ChainID: f.n.config.ChainID, Nonce: f.nonce[3] + i, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2_000_000_000), Gas: perTx, To: &to, Data: data})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		input.Transactions = append(input.Transactions, raw)
	}
	original, err := protocol.MarshalSSZ(&input.CandidateInput)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range outcomes {
		winner := consensus.Offer{Index: 0, Signer: f.seq, Input: input}
		// Jail the second sequencer on the silent height, leaving the original winner eligible.
		offers := append([]consensus.Offer(nil), others...)
		if kind == protocol.NoReveal {
			offers[0] = consensus.Offer{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 1}}
			winner = consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 2}}
		}
		if kind == protocol.InvalidPayload {
			// Advance the parent beyond the second sequencer’s jail before collecting all bids.
			if len(outcomes) > 1 {
				f.clock += testClock(f.n.native.JailSeconds + 1)
				f.normal()
			}
			winner = malformedResourceOffer(f, bytes.Repeat([]byte{0xff}, protocol.MinCandidateBytes))
		}
		deliver := winner.Deliver
		outage := errors.New("delivery interrupted")
		winner.Deliver = func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
			return consensus.Delivery{}, outage
		}
		offers = append(offers, winner)
		before := f.n.Head()
		if _, err = f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: offers}); !errors.Is(err, outage) || f.n.Head() != before {
			t.Fatal("interrupted selection", err)
		}
		f.clock += 10
		offers[len(offers)-1].Deliver = deliver
		if kind == protocol.NoReveal {
			offers[len(offers)-1].Deliver = func(ctx context.Context, _ protocol.SignedSelection, d protocol.DeliveryRecovery) (consensus.Delivery, error) {
				return consensus.Delivery{WindowClosed: true}, f.clock.WaitUntil(ctx, d.Notice.Notice.RevealDeadline)
			}
		}
		raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: offers})
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		checkFullAuctionReceipts(t, f, r)
		// The signed archive adds two list offsets and two bounded signing keys.
		const witnessBytes = 2*4 + 2*(4+2+4+1952)
		want := 7438 + protocol.MinCandidateBytes + witnessBytes
		if kind == protocol.Normal {
			want = 7438 + len(original) + witnessBytes
		}
		if kind == protocol.NoReveal {
			want = 7438 + witnessBytes
		}
		if len(raw) != want || r.Header.Kind != uint8(kind) || r.Decision.DecisionWindowStart <= r.Selection.RevealDeadline+protocol.NoticeLeadSeconds {
			t.Fatalf("kind %d: len %d window %d", kind, len(raw), r.Decision.DecisionWindowStart)
		}
		if kind == protocol.InvalidPayload {
			over := *r
			over.Winner.Descriptor.OriginalByteLength++
			rawOver, err := protocol.MarshalSSZ(&over)
			if err != nil {
				t.Fatal(err)
			}
			parent := f.replica.Head()
			if err := f.replica.Import(t.Context(), rawOver); err == nil || err.Error() != "invalid candidate descriptor" || f.replica.Head() != parent {
				t.Fatalf("oversized descriptor at parent: %v", err)
			}
		}
		t.Logf("kind=%d original=%d record=%d", kind, len(r.OriginalInput), len(raw))
		f.installRecord(raw)
		_, encoded, err := f.n.Export(f.n.head.H)
		if err != nil {
			t.Fatal(err)
		}
		var w consensus.Witness
		if err := rlp.DecodeBytes(encoded, &w); err != nil {
			t.Fatal(err)
		}
		if len(w.NativeValues) != len(m.Sequencers)+1 || len(w.Proof.Leaves) == 0 || kind != protocol.Normal && w.EL != nil && len(w.EL.State) != 0 {
			t.Fatalf("unexpected discipline witness: %d leaves", len(w.Proof.Leaves))
		}
		t.Logf("kind=%d nativeLeaves=%d bitmapBytes=%d helperBytes=%d witnessRLP=%d", kind, len(w.Proof.Leaves), len(w.Proof.Bitmap), len(w.Proof.Helpers), len(encoded))
	}
	for i := range f.steps {
		step := &f.steps[i]
		record, err := protocol.DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := record.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		step.AuthStatementRoots, err = inputs.AuthRoots()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func malformedResourceOffer(f *requestHistory, evidence []byte) consensus.Offer {
	return attributedOffer(f, evidence, common.Hash{})
}
func attributedOffer(f *requestHistory, evidence []byte, hash common.Hash) consensus.Offer {
	return consensus.Offer{Index: 0, Submit: func(ctx context.Context, o protocol.Open, _ protocol.NativeSignature) (protocol.SignedBid, error) {
		id, err := o.AuctionID()
		if err != nil {
			return protocol.SignedBid{}, err
		}
		d := protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, evidence)
		b := protocol.Bid{ExecutionHash: hash, SequencerKeyID: f.n.native.Members[0].Key.KeyID, AuctionID: id, SequencerIndex: 0, Amount: 2, Payload: protocol.PayloadCommitment(protocol.Hash(id), d, nil)}
		plan, err := f.n.PublicPlan(o.PublicationPlan)
		if err != nil {
			return protocol.SignedBid{}, err
		}
		sig, err := f.seq.SignBid(ctx, &o, plan, &b, evidence, &f.clock)
		return protocol.SignedBid{Bid: b, Signature: sig, Descriptor: d}, err
	}, Deliver: func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
		return consensus.Delivery{OriginalInput: evidence}, nil
	}}
}

// A small signed prefix and one executable data payload cross exactly one
// physical Blob boundary. The exported source is consumed by the KZG pair test.
func TestTwoBlobFixtureHistory(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	f.normal()
	to := fixtureAddress(f.other)
	data := make([]byte, da.BlobCapacity+da.BlobCapacity/2)
	rules := f.n.config.Rules(new(big.Int).SetUint64(f.n.head.E+1), true, f.n.head.Time+1)
	gas, err := core.FloorDataGas(rules, to, &to, common.U2560, data, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.resourceTx(0, gas, &to, data))
	first, second := f.steps[0].Record, f.steps[1].Record
	_, blobs, err := da.BuildBatch([][]byte{first, second}, f.n.image.Schedule, f.n.image.GenesisAnchorRoot(), nil)
	if err != nil || len(blobs) != 2 {
		t.Fatalf("two-Blob signed carrier: %d blobs, %v", len(blobs), err)
	}
	if path := os.Getenv("METIS_BLOB_PAIR_SOURCE"); path != "" {
		var packed bytes.Buffer
		zipped := gzip.NewWriter(&packed)
		for _, record := range [][]byte{first, second} {
			if err := binary.Write(zipped, binary.LittleEndian, uint32(len(record))); err != nil { // #nosec G115 -- two bounded signed records.
				t.Fatal(err)
			}
			if _, err = zipped.Write(record); err != nil {
				t.Fatal(err)
			}
		}
		if err := zipped.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, packed.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// Exercise 133 or 256 publication positions with signed NORMALs. Adding seven
// Blob payloads at a time keeps the partial tail below the soft target.
func TestSettlementBlobCapacity(t *testing.T) {
	dir := os.Getenv("METIS_CAPACITY_HISTORY")
	if dir == "" {
		t.Skip("requires a capacity archive destination")
	}
	buildCapacityHistory(t, dir, 0)
}

// TestPublicationGasInputs uses the same signed NORMAL workload as the live
// capacity test. Retain complete recovered inputs for both publication schemes.
func TestPublicationGasInputs(t *testing.T) {
	sizes := []int{1, 2, 5, 6, 7, 8, 11, 12, 13, 18, 19, 24, 25, 65, 78, 79, 128, 129, 133, 193, 248, 249, 255, 256}
	// A repeated size would overwrite the same JSON and Blob files.
	seen := make(map[int]bool, len(sizes))
	for _, n := range sizes {
		if seen[n] {
			t.Fatalf("duplicate publication size %d", n)
		}
		seen[n] = true
	}
	if len(sizes) != 24 {
		t.Fatalf("expected 24 publication sizes, got %d", len(sizes))
	}

	dir := os.Getenv("METIS_PUBLICATION_INPUTS")
	if dir == "" {
		t.Skip("requires a benchmark destination")
	}
	for _, n := range sizes {
		t.Run(strconv.Itoa(n), func(t *testing.T) { buildCapacityHistory(t, dir, n) })
	}
}

func buildCapacityHistory(t *testing.T, dir string, goal int) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	to := fixtureAddress(f.other)
	const lengthPrefixBytes = 4
	encoded, expanded := 2*lengthPrefixBytes, 2*lengthPrefixBytes
	// All heights in this fixture are Auction NORMAL with an empty dictionary.
	// Model the exact NONE seal points independently of BuildBatch's one-record segments.
	segment := 0
	account := func() int {
		r, err := protocol.DecodeRecord(f.steps[len(f.steps)-1].Record)
		if err != nil || r.Header.Kind != byte(protocol.Normal) || r.Validator != nil || len(r.KeyRevealWitnesses) != 0 {
			t.Fatal("unexpected capacity source", err)
		}
		inputs, err := r.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		n := lengthPrefixBytes + inputs.SizeSSZ()
		expanded += n
		if segment+n > da.MaxSegmentBytes {
			segment = 0
		}
		added := lengthPrefixBytes + 265 + len(inputs.OriginalInput)
		if segment == 0 {
			added += 152 + 22
		}
		segment += n
		encoded += added
		if encoded >= 6*da.BlobCapacity-da.BlobCapacity/8 {
			segment = 0
		}
		return added
	}
	// Lower the base fee with light blocks. Keep intermediate batch tails away
	// from the collector's soft sealing threshold so the real publisher can
	// exercise the requested bitmap in this single range.
	warmup, targetBlobs := 32, da.MaxBatchBlobs
	switch os.Getenv("METIS_CAPACITY_BLOBS") {
	case "133":
		warmup, targetBlobs = 20, 133
	case "", "256":
	default:
		t.Fatal("expected a 133- or 256-Blob settlement fixture")
	}
	if goal > 0 {
		targetBlobs = goal
		if goal <= 133 {
			warmup = 20
		}
	}
	var emptyRecordBytes int
	for range warmup {
		nextTail := (encoded + emptyRecordBytes) % da.BlobCapacity
		if nextTail > 3*da.BlobCapacity/4 {
			// Cross one full carrier while leaving the same half-blob tail for collection.
			data := make([]byte, da.BlobCapacity+da.BlobCapacity/2)
			rules := f.n.config.Rules(new(big.Int).SetUint64(f.n.head.E+1), true, f.n.head.Time+1)
			gas, err := core.FloorDataGas(rules, to, &to, common.U2560, data, nil)
			if err != nil {
				t.Fatal(err)
			}
			f.normal(f.resourceTx(f.nonce[3], gas, &to, data))
			f.nonce[3]++
		} else {
			f.normal()
		}
		length := account()
		if nextTail <= 3*da.BlobCapacity/4 {
			emptyRecordBytes = length
		}
	}
	const blobsPerRecord = 7
	fullRecords := (targetBlobs*da.BlobCapacity - da.BlobCapacity/2 - encoded) / (blobsPerRecord * da.BlobCapacity)
	envelopeBytes := emptyRecordBytes
	for i := 0; i <= fullRecords; i++ {
		size := blobsPerRecord*da.BlobCapacity - envelopeBytes
		if i == fullRecords {
			// Aim halfway into the last Blob, allowing for the four transaction envelopes.
			target := targetBlobs*da.BlobCapacity - da.BlobCapacity/2
			size = target - encoded - envelopeBytes
		}
		if size <= 0 || size > protocol.MinCandidateBytes {
			t.Fatalf("invalid final payload length %d", size)
		}
		var txs [][]byte
		const txCount = 4
		for j := range txCount {
			amount := size / txCount
			if j == txCount-1 {
				amount = size - j*amount
			}
			data := make([]byte, amount)
			rules := f.n.config.Rules(new(big.Int).SetUint64(f.n.head.E+1), true, f.n.head.Time+1)
			gas, err := core.FloorDataGas(rules, to, &to, common.U2560, data, nil)
			if err != nil {
				t.Fatal(err)
			}
			signed, err := types.SignNewTx(fixtureFor(f.other).key, types.LatestSigner(f.n.config), &types.DynamicFeeTx{ChainID: f.n.config.ChainID, Nonce: f.nonce[3] + uint64(i*txCount+j), Gas: gas, GasFeeCap: new(big.Int).Mul(f.n.CurrentHeader().BaseFee, big.NewInt(2)), GasTipCap: big.NewInt(1), To: &to, Data: data})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := signed.MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			txs = append(txs, raw)
		}
		f.normal(txs...)
		envelopeBytes = account() - size
	}
	if expanded > da.MaxBatchBytes || encoded > da.MaxBatchBytes || (encoded+da.BlobCapacity-1)/da.BlobCapacity != targetBlobs {
		t.Fatalf("encoded length %d", encoded)
	}
	archive, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archive.Close() }()
	last := uint64(len(f.steps))
	prepared, err := archive.Collect(
		t.Context(), f.n.Records().GenesisHead(), da.SettlementTarget{},
		f.n.image.Schedule,
		da.CollectionPolicy{Opening: f.n.History().PublishedOpening, Anchor: f.n.History().PublicationAnchor, Through: last, MaxWait: time.Minute},
		func(_ context.Context, height uint64) ([]byte, error) { return f.steps[height-1].Record, nil },
	)
	if err != nil || prepared.Manifest.EndHeight != last || len(prepared.BlobVersionedHashes) != targetBlobs {
		t.Fatalf("capacity fixture collection: H%d, %d Blobs: %v", prepared.Manifest.EndHeight, len(prepared.BlobVersionedHashes), err)
	}
	if prepared.Manifest.EncodedLength != uint64(encoded) {
		t.Fatal("NONE layout", encoded, prepared.Manifest.EncodedLength)
	}
	t.Logf("H1-%d L=%d R=%d blobs=%d", last, encoded, expanded, targetBlobs)

	if goal > 0 {
		path := filepath.Join(dir, strconv.Itoa(goal))
		blobs := make([]kzg4844.Blob, goal)
		for i := range blobs {
			blobs[i], err = archive.Blob(prepared.ID, uint32(i))
			if err != nil {
				t.Fatal(err)
			}
		}
		records, err := da.RecoverIndexedBatch(prepared.Manifest, blobs, prepared.BlobVersionedHashes, f.n.image.Schedule, f.n.image.GenesisAnchorRoot())
		if err != nil || len(records) != len(f.steps) {
			t.Fatalf("recovery %v %d", err, len(records))
		}
		for i := range records {
			if !sameReplayBytes(records[i], f.steps[i].Record) {
				t.Fatal("capacity replay", i)
			}
		}
		file, err := os.Create(path + ".blobs")
		if err != nil {
			t.Fatal(err)
		}
		for i := range blobs {
			if _, err = file.Write(blobs[i][:]); err != nil {
				t.Fatal(err)
			}
		}
		if err = file.Close(); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(prepared)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path+".json", data, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	exportResourceHistory(t, f, dir)
	for i, step := range f.steps {
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(i+1)+".header.rlp"), step.Header, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("NORMALs=%d encoded=%d blobs=%d", len(f.steps), prepared.Manifest.EncodedLength, targetBlobs)
}

// The publication worker has frozen the range and the proof consumer is offline.
// Install the following NORMAL through the running chain's ordinary signed path.
func TestNormalDuringSettlementBacklog(t *testing.T) {
	work := os.Getenv("METIS_CAPACITY_RUN")
	if work == "" {
		t.Skip("requires prepared capacity range")
	}
	p, err := jsonfile.Read[da.Prepared](filepath.Join(work, "next.batch.json"))
	if err != nil {
		t.Fatal(err)
	}
	img := testgenesis.Approved(t)
	n, err := OpenNode(filepath.Join(work, "producer"), img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	parent := n.Head()
	if parent.BlockID != p.Manifest.LastBlockID || parent.H != p.Manifest.EndHeight {
		t.Fatal("frozen range does not cover producer")
	}
	clock := testClock(parent.Time)
	val := validatorSigner(t, t.TempDir(), 1)
	seq := sequencerSigner(t, t.TempDir(), 2)
	t.Cleanup(func() {
		if err := errors.Join(val.Close(), seq.Close()); err != nil {
			t.Error(err)
		}
	})
	raw, err := n.Produce(t.Context(), &clock, val, seq, protocol.Quote{BidGwei: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err = n.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	b, err := n.ExportBundle(n.Head().H)
	if err != nil {
		t.Fatal(err)
	}
	header, err := rlp.EncodeToBytes(n.CurrentHeader())
	if err != nil {
		t.Fatal(err)
	}
	for ext, data := range map[string][]byte{".ssz": b.Record, ".witness.rlp": b.Witness, ".header.rlp": header} {
		if err := os.WriteFile(filepath.Join(work, "history", strconv.FormatUint(n.Head().H, 10)+ext), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(n.Head())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "backlog-head.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestMaximumCountPenalty(t *testing.T) {
	t.Parallel()
	f := newRequestHistory(t, testgenesis.Approved(t))
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, ""),
		f.tx(4, f.n.frozen.Hub, 0, "proposeExecutionLimits", hubExecutionLimits{MaxCandidateBytes: protocol.MaxCandidateBytes}))
	parent := f.n.Head()
	o, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil || o.MaxCandidateBytes != protocol.MaxCandidateBytes {
		t.Fatal("byte limit was not activated", err)
	}
	stale := o
	stale.MaxCandidateBytes = protocol.MinCandidateBytes
	if _, err := f.n.round().ValidateOpenEnvelope(stale); err == nil {
		t.Fatal("accepted stale byte limit")
	}
	input := protocol.Quote{BidGwei: 2, Transactions: make([][]byte, 4097), KeyReveals: []protocol.KeyRevealCommitment{{Sequence: 99}}}
	size, err := protocol.SizeSSZ(&input.CandidateInput)
	if err != nil {
		t.Fatal(err)
	}
	remaining := protocol.MaxCandidateBytes - size
	for i := range input.Transactions {
		length := remaining / (len(input.Transactions) - i)
		input.Transactions[i] = make([]byte, length)
		remaining -= length
	}
	raw, err := protocol.MarshalSSZ(&input.CandidateInput)
	if err != nil || len(raw) != protocol.MaxCandidateBytes {
		t.Fatal(len(raw), err)
	}
	f.block(malformedResourceOffer(f, raw))
	step := f.steps[1]
	r, err := protocol.DecodeRecord(step.Record)
	if err != nil || r.Decision.Predicate != consensus.InvalidTransactionCount || len(r.KeyRevealWitnesses) != 0 || !bytes.Equal(r.OriginalInput, raw) || parent.ExecutionHash != f.n.Head().ExecutionHash {
		t.Fatal("wrong count penalty or evidence", err)
	}
	f.recordKeyRevealAuthRoots()
	checkPenaltyCarrier(t, f, step)
}

func checkPenaltyCarrier(t *testing.T, f *requestHistory, step requestStep) protocol.ReplayRecord {
	t.Helper()
	schedule := f.n.image.Schedule
	// A penalty leaves the entering Published unchanged, even when it
	// carries an UPDATE for an execution candidate that was discarded.
	published := f.n.source.parentRoot
	manifest, blobs, err := da.BuildBatch([][]byte{step.Record}, schedule, published, f.n.SourceInput)
	if err != nil {
		t.Fatal(err)
	}
	records, _, err := da.RecoverBatchWithKeys(manifest, blobs, nil, schedule, published)
	if err != nil || len(records) != 1 || !sameReplayBytes(records[0].ReplayRecord, step.Record) {
		t.Fatal("lost penalty evidence in DA", err)
	}
	if plan := records[0].BuildContext().PublicationPlan; plan != published {
		anchor, err := f.n.SourceInput(plan)
		if err != nil || !bytes.Equal(records[0].Anchor, anchor) {
			t.Fatal("lost uncommitted UPDATE in penalty carrier", err)
		}
	} else if len(records[0].Anchor) != 0 {
		t.Fatal("unexpected Anchor for inherited penalty")
	}
	size, err := protocol.SizeSSZ(&records[0].ReplayRecord)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("signed %d replay %d witness %d blobs %d", len(step.Record), size, len(step.Witness), len(blobs))
	signed, err := protocol.DecodeRecord(step.Record)
	if err != nil {
		t.Fatal(err)
	}
	full, err := records[0].WithCandidate(signed.OriginalInput)
	if err != nil {
		t.Fatal(err)
	}
	return full
}

// Keep the synthetic H0 visible after the first commit. Reopening the first
// record's parent must return the head that actually authorized the record.
func publishSyntheticParent(t *testing.T, n *Node) {
	t.Helper()
	if n.head.H != 0 {
		t.Fatal("synthetic parent must precede installed history")
	}
	n.historyBase = &installedBase{Head: n.head, Source: n.source}
	if err := n.publishInstalledView(); err != nil {
		t.Fatal(err)
	}
}

// Use an isolated funded parent above the ordinary development Genesis limits.
func (f *requestHistory) installResourceParent(h *types.Header) {
	f.t.Helper()
	for _, n := range []*Node{f.n, f.replica} {
		n.native.Execution.TargetGasLimit = h.GasLimit
		n.native.Execution.MaxCandidateBytes = protocol.MaxCandidateBytes
		if err := n.native.RestoreCommitments(); err != nil {
			f.t.Fatal(err)
		}
		n.head.ConsensusRoot = common.Hash(n.native.Tree.Root())
		rawdb.WriteHeader(n.el, h)
		n.head.ExecutionHash = h.Hash()
		n.head.ExecutionRoot = h.Root
		rawdb.WriteCanonicalHash(n.el, h.Hash(), n.head.E)
		publishSyntheticParent(f.t, n)
	}
}

func newOutboxHistory(t *testing.T, emptyRegistry bool) *requestHistory {
	t.Helper()
	dir := archivedSourceDirectory(t)
	manifest := filepath.Join(dir, "manifest.json")
	m, err := genesis.ReadManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := jsonfile.Read[l1source.Authority](filepath.Join(dir, "authority.json"))
	if err != nil {
		t.Fatal(err)
	}
	if emptyRegistry {
		for _, member := range m.Sequencers {
			m.LiquidGwei += member.BondGwei + member.BidBalanceGwei
		}
		m.Sequencers = m.Sequencers[:0]
	}
	route := genesis.BridgeDeployment{Account: common.HexToAddress("0x1234"), CodeHash: common.Hash{1}}
	m.GenericBridge = &genesis.GenericBridge{
		RegistryOwner: m.OperationsVaultOwner, DispatcherOwner: m.TreasuryOwner, OutboxOwner: m.HubOwner, Registry: route, L1METISToken: common.HexToAddress("0x7890"), L1ChainID: auth.Chain.ChainID.Uint64(),
		Settlement: route, Hub: route, Receiver: route, HistoryRegistry: route, Escrow: route, HistoryInstance: common.Hash{7}, HistoryVersion: 1, SettlementInstance: common.Hash{3},
		L1BridgeVersion: 1, L2BridgeVersion: 1, L1OutboxInstanceID: common.Hash{5}, L2OutboxInstanceID: common.Hash{6},
		EpochCapacity: 300, MaxTargetGas: 100000, MaxDataBytes: 4096, FixedFeeWei: big.NewInt(1),
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, data, 0600); err != nil {
		t.Fatal(err)
	}
	img, err := genesis.Generate(dir, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	f := newRequestNodes(t, img)
	h := f.n.CurrentHeader()
	h.GasLimit = 600_000_000
	// Pin an isolated parent after Generic activation with SendEnabledOnce and an empty tree.
	// The candidate must execute the real L2Outbox checkpoint call.
	for _, n := range []*Node{f.n, f.replica} {
		db, err := n.openExecutionState(n.head.ExecutionRoot)
		if err != nil {
			t.Fatal(err)
		}
		domain := n.frozen.OutboxDomain
		db.SetState(n.frozen.Outbox, bridge.GenericSlot(domain), common.Hash{31: 1})
		bootstrap := common.BigToHash(new(big.Int).SetUint64(img.Anchor().Number))
		bootstrap[23] = 2 // BootstrapStage.SendEnabledOnce follows the uint64 origin block
		db.SetState(n.frozen.Outbox, common.Hash{31: 11}, bootstrap)
		h.Root, err = db.Commit(n.config.Rules(h.Number, true, h.Time), h.Number.Uint64())
		if err != nil {
			t.Fatal(err)
		}
		if err := n.trie.Commit(h.Root, false); err != nil {
			t.Fatal(err)
		}
	}
	f.installResourceParent(h)
	history, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	a := img.Anchor()
	b, err := history.Successor(img.SourceAuthority(), a)
	if err != nil {
		t.Fatal(err)
	}
	facts := l1source.ArchivedFacts{a.Finality: a, b.Finality: b}
	fixtureFor(f.val).source, fixtureFor(f.seq).source = facts, facts
	if emptyRegistry {
		f.selfBuild()
	} else {
		f.normal()
	}
	for _, n := range []*Node{f.n, f.replica} {
		if err := n.StageHistory(&history); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestExecutionBlockSize(t *testing.T) {
	f := newOutboxHistory(t, false)
	parent := f.n.Head()
	o, sig, err := f.n.auction().SignOpen(t.Context(), &f.clock, f.val, protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	to := common.HexToAddress("0xb001")
	input := protocol.Quote{BidGwei: 2}
	for i := range 65 {
		input.Transactions = append(input.Transactions, f.resourceTx(uint64(i), 9_000_000, &to, make([]byte, 128_900)))
	}
	var candidate *execution.Candidate
	// Measure all non-data fields, then vary the final transaction by one byte.
	last := len(input.Transactions) - 1
	length := 128_900
	for _, want := range []int{0, params.MaxBlockSize - 1, params.MaxBlockSize, params.MaxBlockSize + 1} {
		if want != 0 {
			length += want - int(candidate.Block.Size())
			input.Transactions[last] = f.resourceTx(uint64(last), 9_000_000, &to, make([]byte, length))
		}
		tr, err := f.n.PreExecuteNormal(t.Context(), &o, 0, &input)
		var oversized *execution.BlockSizeError
		if tr == nil || (want > params.MaxBlockSize && (!errors.As(err, &oversized) || oversized.Excess != 1)) || (want <= params.MaxBlockSize && err != nil) {
			t.Fatalf("size %d: %v", want, err)
		}
		candidate = tr.Execution
		raw, err := rlp.EncodeToBytes(candidate.Block)
		if err != nil || len(raw) != int(candidate.Block.Size()) || want != 0 && len(raw) != want {
			t.Fatalf("size %d, want %d: %v", len(raw), want, err)
		}
	}
	raw, err := protocol.MarshalSSZ(&input.CandidateInput)
	if err != nil || len(raw) > protocol.MaxCandidateBytes {
		t.Fatal(len(raw), err)
	}
	rec := protocol.Record{Open: o, OriginalInput: raw, Winner: protocol.SignedBid{Descriptor: protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, raw), Bid: protocol.Bid{Amount: 2, SequencerIndex: 0}}}
	if _, predicate, err := f.n.round().CheckCandidate(t.Context(), &rec); err != nil || predicate != consensus.InvalidExecutionBlockSize {
		t.Fatal("size must precede hash", predicate, err)
	}
	// A local producer must rebuild and sign only the valid prefix. Use an
	// independent signer so the attributed offer still signs the entire input.
	open := o
	local := sequencerSigner(t, t.TempDir(), 2)
	fixtureFor(local).source = fixtureFor(f.seq).source
	t.Cleanup(func() {
		if err := local.Close(); err != nil {
			t.Error(err)
		}
	})
	prices := consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{FundedGwei: 2}}
	bid, err := f.n.BuildPoolBid(t.Context(), &f.clock, local, fixedSelection{transactions: input.Transactions}, open, sig, 0, prices)
	if err != nil {
		t.Fatal(err)
	}
	prefix := input
	prefix.Transactions = input.Transactions[:last]
	want, err := protocol.MarshalSSZ(&prefix.CandidateInput)
	if err != nil || bid.Descriptor != protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, want) {
		t.Fatal("did not sign the trimmed prefix", err)
	}
	if _, predicate, err := f.n.round().CheckCandidate(t.Context(), &protocol.Record{Open: open, OriginalInput: want, Winner: bid}); err != nil || predicate != 0 {
		t.Fatal("rebuilt commitment differs", predicate, err)
	}
	cursor := f.n.CurrentArchiveCursor()
	f.block(attributedOffer(f, raw, candidate.Block.Hash()))
	step := f.steps[1]
	signed, err := protocol.DecodeRecord(step.Record)
	if err != nil || signed.Decision.Predicate != consensus.InvalidExecutionBlockSize || f.n.Head().ExecutionHash != parent.ExecutionHash || f.n.Head().E != parent.E || f.n.Head().ConsensusRoot == parent.ConsensusRoot {
		t.Fatal("wrong size penalty", err)
	}
	exportExecutionPenalty(t, f, cursor, "oversized.json.gz", consensus.InvalidExecutionBlockSize, true)

	// Sign the same oversized input on a separate history so neither signer
	// needs to equivocate. The size fault must still win over the wrong hash.
	mismatch := newOutboxHistory(t, false)
	if mismatch.n.Head() != parent {
		t.Fatal("oversized samples must share the same parent")
	}
	mismatch.block(attributedOffer(mismatch, raw, common.Hash{1}))
	exportExecutionPenalty(t, mismatch, cursor, "oversized-wrong-hash.json.gz", consensus.InvalidExecutionBlockSize, false)
}

// The parent uses the enabled Outbox fixture. H2 pauses new sends and
// publishes an UPDATE. H3 executes a Hub request but loses its candidate,
// leaving E2 (and its requests) installed. Retire the signatures before
// exporting the exact same conditional inputs consumed by the Rust STF.
func TestPenaltyTransitionExport(t *testing.T) {
	t.Parallel()
	f := newOutboxHistory(t, false)
	parent := f.n.CurrentArchiveCursor()
	domain := f.n.frozen.OutboxDomain
	disabled := newRequestNodes(t, f.n.image)
	fixtureFor(disabled.val).source, fixtureFor(disabled.seq).source = fixtureFor(f.val).source, fixtureFor(f.seq).source
	price := disabled.n.daPrice()
	disabled.normal()
	if len(disabled.steps[0].Requests) != 0 {
		t.Fatal("disabled Outbox emitted a request")
	}
	pause, err := fixtureContractABI(t, "L2Outbox").Pack("pauseSending", true)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	f.normal(f.tx(3, crypto.PubkeyToAddress(owner.PublicKey), 100_000_000, ""), f.signedTx(4, f.n.frozen.Outbox, 0, pause))
	if receipts := rawdb.ReadReceipts(f.n.el, f.n.Head().ExecutionHash, 2, f.n.CurrentHeader().Time, f.n.config); len(receipts) != 2 || receipts[1].Status != 1 {
		t.Fatal("Outbox pause failed")
	}
	source, capacity, ok := f.n.image.OutboxProfile()
	if !ok || len(f.steps[0].Requests) != 1 || len(f.steps[1].Requests) != 1 || !bytes.Equal(f.steps[0].Requests[0], f.steps[1].Requests[0]) {
		t.Fatal("paused Outbox lost the unchanged checkpoint")
	}
	if got := f.steps[0].Requests[0]; len(got) != 97 || got[0] != protocol.OutboxRequestType || !bytes.Equal(got[1:33], domain[:]) || !bytes.Equal(got[33:], make([]byte, 64)) {
		t.Fatal("first enabled checkpoint must be present with zero root and count")
	}
	checkpoints, err := json.Marshal(struct {
		Source                      bridge.SourceDomain
		Capacity                    uint64
		Disabled, Unchanged, Paused hexutil.Bytes
	}{source, capacity, hexutil.Bytes{}, f.steps[0].Requests[0], f.steps[1].Requests[0]})
	if err != nil {
		t.Fatal(err)
	}
	checkVector(t, "METIS_EXECUTION_VECTOR_EXPORT", "bridge", "outbox-execution.json", checkpoints)
	before := f.n.Head()
	tx := f.tx(3, f.n.frozen.Hub, 30, "topUpBid", uint64(0))
	raw, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: [][]byte{tx}})
	if err != nil {
		t.Fatal(err)
	}
	f.block(attributedOffer(f, raw, common.Hash{1}))
	last := f.steps[2]
	if f.n.Head().E != before.E || !bytes.Equal(last.Header, f.steps[1].Header) || len(last.Requests) != 1 || len(f.steps[1].Requests) != 1 || !bytes.Equal(last.Requests[0], f.steps[1].Requests[0]) || len(last.CandidateRequests) != 2 || last.CandidateRequests[0][0] != protocol.HubRequestType || !bytes.Equal(last.CandidateRequests[1], last.Requests[0]) {
		t.Fatalf("wrong installed or candidate request families: %d %d", len(last.Requests), len(last.CandidateRequests))
	}
	view := f.n.History()
	var rows []json.RawMessage
	for h := uint64(1); h <= 3; h++ {
		r, err := view.Records().InstalledReplay(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.n.cl.Delete(storage.SignatureSidecarKey(h)); err != nil {
			t.Fatal(err)
		}
		if _, err := view.ExportArchive(t.Context(), h); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
			t.Fatal("signed archive remained available", err)
		}
		var row bytes.Buffer
		if err := view.WriteTransition(t.Context(), &row, &r); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row.Bytes())
	}
	data, err := json.Marshal(struct {
		Parent, Head                       protocol.Head
		Domain, Applied, OriginStorageRoot common.Hash
		Rows                               []json.RawMessage
		Signed                             []requestStep
		Disabled                           requestStep
		Price                              uint64
	}{parent.Head, f.n.Head(), domain, parent.Applied, parent.OriginStorageRoot, rows, f.steps[1:], disabled.steps[0], price})
	if err != nil {
		t.Fatal(err)
	}
	checkVector(t, "METIS_EXECUTION_VECTOR_EXPORT", "execution-parameters", "penalty-transitions.json.gz", data)
}

func TestExecutionHashArchive(t *testing.T) {
	t.Parallel()
	f := newOutboxHistory(t, false)
	cursor := f.n.CurrentArchiveCursor()
	raw, err := protocol.MarshalSSZ(&protocol.CandidateInput{})
	if err != nil {
		t.Fatal(err)
	}
	f.block(attributedOffer(f, raw, common.Hash{1}))
	exportExecutionPenalty(t, f, cursor, "wrong-hash.json", consensus.InvalidExecutionHash, false)
}

func exportExecutionPenalty(t *testing.T, f *requestHistory, cursor ArchiveCursor, name string, predicate uint8, hashMatches bool) {
	t.Helper()
	head := f.n.Head()
	bundle, err := f.n.ExportBundle(head.H)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := protocol.DecodeRecord(bundle.Record)
	if err != nil {
		t.Fatal(err)
	}
	if signed.Decision.Predicate != predicate {
		t.Fatalf("signed predicate %d, want %d", signed.Decision.Predicate, predicate)
	}
	if len(bundle.Source) == 0 || signed.Open.PublicationPlan == f.n.source.parentRoot || head.ExecutionHash != cursor.Head.ExecutionHash || head.ExecutionRoot != cursor.Head.ExecutionRoot || head.E != cursor.Head.E {
		t.Fatal("penalty changed execution or did not exercise an uncommitted source update")
	}
	input := checkPenaltyCarrier(t, f, requestStep{Record: bundle.Record, Witness: bundle.Witness})
	// Open a fresh verifier with no candidate, receipt or execution history.
	verifier := installed(t, t.TempDir(), f.n.image)
	defer func() { _ = verifier.Close() }()
	history := verifier.History()
	next, opening, err := history.AdvanceArchiveCursor(t.Context(), cursor, signed, bundle, nil, verifier.HaltL1Source)
	if err != nil || next.Head != head || opening == nil || len(opening.Requests) != 1 || opening.Requests[0][0] != protocol.OutboxRequestType {
		t.Fatalf("signed archive did not reconstruct Outbox: %v", err)
	}
	archive, err := f.n.History().ExportArchive(t.Context(), head.H)
	if err != nil || archive.Candidate == nil || !bytes.Equal(archive.Candidate.Header, opening.Header) || len(archive.Candidate.Requests) != 1 || !bytes.Equal(archive.Candidate.Requests[0], opening.Requests[0]) {
		t.Fatalf("stored candidate differs from signed replay: %v", err)
	}
	bundle.Record = nil
	unsigned, other, err := verifier.AdvanceProvenArchiveCursor(t.Context(), cursor, &input, bundle, nil)
	if err != nil || unsigned.Head != head || other == nil || !bytes.Equal(other.Header, opening.Header) || len(other.Requests) != 1 || !bytes.Equal(other.Requests[0], opening.Requests[0]) {
		t.Fatalf("DA replay differs from signed candidate: %v", err)
	}
	if (crypto.Keccak256Hash(opening.Header) == signed.Winner.Bid.ExecutionHash) != hashMatches {
		t.Fatal("unexpected relationship between signed and reconstructed hashes")
	}
	var misclassified hexutil.Bytes
	if !hashMatches {
		// Only the judgment changes. Both predicates apply the same discipline.
		wrong := *signed
		wrong.Decision.Predicate = consensus.InvalidExecutionBlockSize
		if predicate == consensus.InvalidExecutionBlockSize {
			wrong.Decision.Predicate = consensus.InvalidExecutionHash
		}
		wrong.Header.BodyRoot, err = wrong.BodyRoot()
		if err != nil {
			t.Fatal(err)
		}
		wrong.Signature = auctionTestSignature(t, f.val, protocol.ResultSigning, &wrong.Header)
		misclassified, err = protocol.MarshalSSZ(&wrong)
		if err != nil {
			t.Fatal(err)
		}
		badInput := checkPenaltyCarrier(t, f, requestStep{Record: misclassified, Witness: bundle.Witness})
		_, _, signedErr := history.AdvanceArchiveCursor(t.Context(), cursor, &wrong, bundle, nil, verifier.HaltL1Source)
		_, _, unsignedErr := verifier.AdvanceProvenArchiveCursor(t.Context(), cursor, &badInput, bundle, nil)
		for i, err := range []error{signedErr, unsignedErr} {
			if err == nil || err.Error() != []string{"result body differs from replay", "result predicate differs from replay"}[i] {
				t.Fatalf("predicate %d substituted for %d: %v", wrong.Decision.Predicate, predicate, err)
			}
		}
	}
	if rawdb.ReadCanonicalHash(f.n.el, head.E+1) != (common.Hash{}) || rawdb.HasHeader(f.n.el, crypto.Keccak256Hash(opening.Header), head.E+1) {
		t.Fatal("penalized block installed")
	}
	replay, err := protocol.MarshalSSZ(&input)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(struct {
		Parent, Head                             protocol.Head
		Price                                    uint64
		Domain                                   common.Hash
		Record, Replay, Witness, CandidateHeader hexutil.Bytes
		Requests                                 []hexutil.Bytes
		Misclassified                            hexutil.Bytes `json:",omitempty"`
	}{cursor.Head, head, f.n.daPrice(), f.n.frozen.OutboxDomain, f.steps[1].Record, replay, bundle.Witness, opening.Header, []hexutil.Bytes{opening.Requests[0]}, misclassified})
	if err != nil {
		t.Fatal(err)
	}
	checkVector(t, "METIS_EXECUTION_VECTOR_EXPORT", "execution-parameters", name, data)
}

func TestSignedOpenParentBudget(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	type sample struct {
		Record, Witness, Header hexutil.Bytes
		Requests                []hexutil.Bytes
	}
	var vectors []sample
	for _, tc := range []struct {
		fixture   string
		height    int
		kind      protocol.CommitResult
		predicate uint8
	}{
		{"TestExecutionGovernance", 1, protocol.Normal, 0},
		{"TestExecutionGovernance", 2, protocol.NoReveal, 0},
		{"TestPermanentSequencersInvalidPayload", 5, protocol.InvalidPayload, consensus.InvalidCandidateSSZ},
		{"TestRecommittedBeneficiary", 2, protocol.InvalidPayload, consensus.InvalidExecutionHash},
		{"TestInvalidKeyReveal", 3, protocol.InvalidPayload, consensus.InvalidKeyReveal},
		{"TestExecutionGovernance", 5, protocol.InvalidPayload, consensus.InvalidTransactionCount},
		{"oversized", 2, protocol.InvalidPayload, consensus.InvalidExecutionBlockSize},
	} {
		t.Log(tc.fixture, tc.height)
		name := tc.fixture + ".json"
		dir := os.Getenv("METIS_REQUEST_HISTORY_EXPORT")
		if dir == "" {
			dir = "../spec/testvectors/requests"
		}
		if tc.predicate == consensus.InvalidExecutionBlockSize {
			name += ".gz"
			dir = os.Getenv("METIS_EXECUTION_VECTOR_EXPORT")
			if dir == "" {
				dir = "../spec/testvectors/execution-parameters"
			}
		}
		var v struct {
			Steps []sample
			sample
		}
		if err := json.Unmarshal(readVector(t, filepath.Join(dir, name)), &v); err != nil {
			t.Fatal(err)
		}
		step := v.sample
		if len(v.Steps) > 0 {
			step = v.Steps[tc.height-1]
		}
		r, err := protocol.DecodeRecord(step.Record)
		if err != nil || protocol.CommitResult(r.Header.Kind) != tc.kind || r.Decision.Predicate != tc.predicate {
			t.Fatal("wrong source vector", err)
		}
		// Keep the candidate within both static and advertised byte limits.
		if r.Open.MaxCandidateBytes == protocol.MaxCandidateBytes {
			r.Open.MaxCandidateBytes--
		} else {
			r.Open.MaxCandidateBytes++
		}
		bid := &r.Winner.Bid
		bid.AuctionID, err = r.Open.AuctionID()
		if err != nil {
			t.Fatal(err)
		}
		bid.Payload = protocol.PayloadCommitment(protocol.Hash(bid.AuctionID), r.Winner.Descriptor, nil)
		signer := f.seq
		if bid.SequencerIndex == 1 {
			signer = f.other
		}
		r.Winner.Signature = auctionTestSignature(t, signer, protocol.BidSigning, bid)
		round := f.n.round()
		round.Head = r.Open.Parent
		r.Selection, err = round.Selection(r, r.Selection.SignedTime)
		if err != nil {
			t.Fatal(err)
		}

		r.Header.BodyRoot, err = r.BodyRoot()
		if err != nil {
			t.Fatal(err)
		}
		r.Signature = auctionTestSignature(t, f.val, protocol.ResultSigning, &r.Header)
		step.Record, err = protocol.MarshalSSZ(r)
		if err != nil {
			t.Fatal(err)
		}
		headers := func(disk ethdb.Database) core.ChainContext {
			return &History{head: round.Head, installedBackend: &installedBackend{image: f.n.image, config: f.n.config, el: disk}}
		}
		inputs, err := r.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		_, signedErr := round.VerifyWitness(t.Context(), r, step.Witness, headers)
		_, unsignedErr := round.ReplayProofWitness(t.Context(), &inputs, step.Witness, headers)
		for _, err := range []error{signedErr, unsignedErr} {
			if err == nil || err.Error() != "Open differs from parent byte limit" {
				t.Fatalf("wrong rejection: %v", err)
			}
		}
		if tc.kind != protocol.Normal {
			step.Header, step.Requests = nil, nil
		}
		vectors = append(vectors, step)
	}
	data, err := json.Marshal(vectors)
	if err != nil {
		t.Fatal(err)
	}
	checkVector(t, "METIS_EXECUTION_VECTOR_EXPORT", "execution-parameters", "stale-open.json.gz", data)
}

// TestGroupedHistory exercises a signed admission failure and the subsequent
// NORMALs. H3 and H4 are both needed for the nine-Blob NONE publication.
func TestGroupedHistory(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	f.normal()
	f.nonce[3]++
	invalidTransactions(f, f.signedTx(3, common.Address{1}, 0, nil))
	for i := range uint64(2) {
		txs := groupedTransactions(t, f.n, f.other, i*4, 550000)
		f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1, Transactions: txs}})
	}
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1}})
	records := [][]byte{f.steps[2].Record, f.steps[3].Record}
	m, blobs, err := da.BuildBatch(records, f.n.image.Schedule, f.n.image.GenesisAnchorRoot(), nil)
	if err != nil || len(blobs) != 9 || m.EncodedLength <= 8*da.BlobCapacity || m.EncodedLength > 9*da.BlobCapacity {
		t.Fatal(m.EncodedLength, len(blobs), err)
	}
	hashes, err := da.BlobHashes(blobs)
	if err != nil {
		t.Fatal(err)
	}
	id, err := m.ID()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := da.RecoverIndexedBatch(m, blobs, hashes, f.n.image.Schedule, f.n.image.GenesisAnchorRoot())
	if err != nil || len(rows) != 2 {
		t.Fatal(err)
	}
	for i, r := range rows {
		if r.Header.Kind != byte(protocol.Normal) || !sameReplayBytes(r, records[i]) {
			t.Fatal("NORMAL projection", i)
		}
	}
	t.Logf("H3–H4 L=%d N=%d id=%s", m.EncodedLength, len(blobs), id)
	if dir := os.Getenv("METIS_GROUPED_HISTORY"); dir != "" {
		exportResourceHistory(t, f, dir)
		return
	}
	data, err := json.MarshalIndent(struct {
		Batch               common.Hash
		Manifest            da.BatchManifest
		BlobVersionedHashes []common.Hash
	}{id, m, hashes}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	if path := os.Getenv("METIS_NORMAL_RECORD_BLOBS"); path != "" {
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	} else if expected, err := os.ReadFile("../spec/testvectors/da/normal-record-blobs.json"); err != nil || !bytes.Equal(expected, data) {
		t.Fatal("NORMAL publication fixture", err)
	}
}

// A funded 600M-gas parent permits 64 successful transactions before the
// final nonce violation. Both variants have exactly the maximum SSZ extent.
func TestAdmissionAtCandidateLimit(t *testing.T) {
	for _, bad := range []int{0, 64} {
		t.Run(strconv.Itoa(bad), func(t *testing.T) {
			f := newOutboxHistory(t, false)
			parent := f.n.Head()
			to := common.HexToAddress("0xb001")
			q := protocol.Quote{BidGwei: 2}
			for i := range 65 {
				nonce := uint64(i)
				if i == bad {
					nonce++
				}
				q.Transactions = append(q.Transactions, f.resourceTx(nonce, 9_000_000, &to, make([]byte, 128900)))
			}
			size, err := protocol.SizeSSZ(&q.CandidateInput)
			if err != nil {
				t.Fatal(err)
			}
			last := uint64(64)
			if bad == 64 {
				last++
			}
			q.Transactions[64] = f.resourceTx(last, 9_000_000, &to, make([]byte, 128900+protocol.MaxCandidateBytes-size))
			raw, err := protocol.MarshalSSZ(&q.CandidateInput)
			if err != nil || len(raw) != protocol.MaxCandidateBytes {
				t.Fatal("size", len(raw), err)
			}
			o, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = f.n.PreExecuteNormal(t.Context(), &o, 0, &q)
			elapsed := time.Since(start)
			var admission *execution.TransactionError
			if !errors.As(err, &admission) || admission.Index != bad || !errors.Is(err, core.ErrNonceTooHigh) {
				t.Fatal("wrong admission", err)
			}
			start = time.Now()
			f.block(attributedOffer(f, raw, common.Hash{1}))
			imported := time.Since(start)
			step := f.steps[len(f.steps)-1]
			r, err := protocol.DecodeRecord(step.Record)
			if err != nil || r.Decision.Predicate != 6 || parent.ExecutionRoot != f.n.head.ExecutionRoot || parent.E != f.n.head.E {
				t.Fatal("failed prefix changed EL", err)
			}
			full := checkPenaltyCarrier(t, f, step)
			projected, err := full.PublicReplay()
			if err != nil {
				t.Fatal(err)
			}
			start = time.Now()
			if _, err = projected.WithCandidate(raw); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(struct {
				Parent, Head    protocol.Head
				Domain          common.Hash
				Price           uint64
				Record, Witness hexutil.Bytes
			}{parent, f.n.Head(), f.n.frozen.OutboxDomain, f.n.daPrice(), step.Record, step.Witness})
			if err != nil {
				t.Fatal(err)
			}
			checkVector(t, "METIS_EXECUTION_VECTOR_EXPORT", "execution-parameters", "admission-"+strconv.Itoa(bad)+".json.gz", data)
			t.Logf("failure=%d bytes=%d p=%d n=%d witness=%d admission=%s produceVerifyImport=%s reopen=%s", bad, len(raw), projected.SizeSSZ(), full.SizeSSZ(), len(step.Witness), elapsed, imported, time.Since(start))
		})
	}
}
