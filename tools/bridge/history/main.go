// Command history archives the execution headers and receipt openings used by
// the bridge's offline accounting checks. Both head hashes come from the same
// authenticated Accepted cut. Only consensus log fields are returned.
package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
)

type scan struct {
	RPC, Archive string
	Head         common.Hash
	Height, From uint64
	Contracts    []common.Address
	Anchors      []anchor
}

type anchor struct {
	Height uint64
	Hash   common.Hash
}

type opening struct {
	Header   *types.Header
	Receipts types.Receipts `json:",omitempty"`
}

type event struct {
	Height         uint64
	BlockHash      common.Hash
	Receipt, Index int
	Address        common.Address `json:"address"`
	Topics         []common.Hash  `json:"topics"`
	Data           hexutil.Bytes  `json:"data"`
}

func (s scan) relevant(h *types.Header) bool {
	return slices.ContainsFunc(s.Contracts, func(a common.Address) bool { return h.Bloom.Test(a[:]) })
}

func (s scan) appendLogs(logs []event, n uint64, hash common.Hash, block opening) ([]event, error) {
	h := block.Header
	if s.relevant(h) {
		for _, receipt := range block.Receipts {
			if receipt == nil || slices.Contains(receipt.Logs, nil) {
				return nil, errors.New("missing receipt or log")
			}
		}
		if types.DeriveSha(block.Receipts, trie.NewStackTrie(nil)) != h.ReceiptHash {
			return nil, fmt.Errorf("receipt trie root mismatch at %d", n)
		}
		// Walk backwards, including within a block, then return execution order.
		for i, r := range slices.Backward(block.Receipts) {
			for j, l := range slices.Backward(r.Logs) {
				if slices.Contains(s.Contracts, l.Address) {
					logs = append(logs, event{n, hash, i, j, l.Address, l.Topics, l.Data})
				}
			}
		}
	}

	return logs, nil
}

func (s scan) verify(next func(*opening, common.Hash) error) ([]event, error) {
	if s.From > s.Height || len(s.Contracts) == 0 {
		return nil, errors.New("invalid bridge scan bounds or contracts")
	}
	for _, a := range s.Anchors {
		if a.Height < s.From || a.Height > s.Height {
			return nil, errors.New("projection outside accounting history")
		}
	}
	logs := make([]event, 0)
	hash := s.Head
	for n := s.Height; ; n-- {
		for _, a := range s.Anchors {
			if a.Height == n && a.Hash != hash {
				return nil, fmt.Errorf("projection differs from canonical ancestor at %d", n)
			}
		}
		var block opening
		if err := next(&block, hash); err != nil {
			return nil, fmt.Errorf("incomplete bridge history at %d: %w", n, err)
		}
		h := block.Header
		if h == nil || h.Number == nil || !h.Number.IsUint64() || h.Number.Uint64() != n || h.Hash() != hash {
			return nil, fmt.Errorf("execution header mismatch at %d", n)
		}
		var err error
		logs, err = s.appendLogs(logs, n, hash, block)
		if err != nil {
			return nil, err
		}
		if n == s.From {
			break
		}
		hash = h.ParentHash
	}
	slices.Reverse(logs)
	return logs, nil
}

func (s scan) run(ctx context.Context) (events []event, retErr error) {
	if s.RPC == "" {
		file, err := os.Open(s.Archive) // #nosec G304 -- operator-selected evidence.
		if err != nil {
			return nil, err
		}
		defer func() { retErr = errors.Join(retErr, file.Close()) }()
		r, err := gzip.NewReader(file)
		if err != nil {
			return nil, err
		}
		defer func() { retErr = errors.Join(retErr, r.Close()) }()
		decoder := json.NewDecoder(r)
		logs, err := s.verify(func(o *opening, _ common.Hash) error { return decoder.Decode(o) })
		if err != nil {
			return nil, err
		}
		if decoder.Decode(&opening{}) != io.EOF {
			return nil, errors.New("trailing or damaged bridge history")
		}
		return logs, nil
	}
	client, err := ethclient.DialContext(ctx, s.RPC)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	file, err := os.Create(s.Archive) // #nosec G304 -- operator-selected evidence.
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	writer := gzip.NewWriter(file)
	encoder := json.NewEncoder(writer)
	logs, err := s.verify(func(o *opening, hash common.Hash) error {
		request, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		h, err := client.HeaderByHash(request, hash)
		if err != nil {
			return err
		}
		o.Header = h
		if s.relevant(h) {
			o.Receipts, err = client.BlockReceipts(request, rpc.BlockNumberOrHashWithHash(hash, true))
			if err != nil {
				return err
			}
		}
		return encoder.Encode(o)
	})
	if err != nil {
		return nil, err
	}
	return logs, writer.Close()
}

func main() {
	var request scan
	err := json.NewDecoder(os.Stdin).Decode(&request)
	if err == nil {
		var logs []event
		logs, err = request.run(context.Background())
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(logs)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
