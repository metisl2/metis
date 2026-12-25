package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

// OutboxRequestType follows the Hub family's 0x70 in EIP-7685 ordering.
const OutboxRequestType byte = 0x71

type OutboxCheckpoint struct {
	Present  bool        `json:"present"`
	Identity common.Hash `json:"identity"`
	Root     common.Hash `json:"root"`
	Count    uint64      `json:"count"`
}

// ParseOutboxRequest decodes the canonical ABI of (bytes32,bytes32,uint64).
func ParseOutboxRequest(data []byte, domain common.Hash) (OutboxCheckpoint, error) {
	if len(data) != 96 || domain == (common.Hash{}) || common.Hash(data[:32]) != domain || !bytes.Equal(data[64:88], make([]byte, 24)) {
		return OutboxCheckpoint{}, errors.New("invalid Outbox checkpoint request")
	}
	root, count := common.Hash(data[32:64]), binary.BigEndian.Uint64(data[88:])
	if count == 0 && root != (common.Hash{}) {
		return OutboxCheckpoint{}, errors.New("nonzero empty Outbox root")
	}
	return OutboxCheckpoint{true, domain, root, count}, nil
}

func OutboxFromRequests(requests [][]byte, domain common.Hash) (OutboxCheckpoint, error) {
	var result OutboxCheckpoint
	var previous byte
	for i, req := range requests {
		if len(req) < 2 || (i > 0 && previous >= req[0]) {
			return result, errors.New("noncanonical execution request family")
		}
		previous = req[0]
		switch previous {
		case HubRequestType, KeyRevealRequestType:
			continue
		case OutboxRequestType:
			var err error
			result, err = ParseOutboxRequest(req[1:], domain)
			if err != nil {
				return result, err
			}
		default:
			return result, errors.New("unknown execution request family")
		}
	}
	return result, nil
}
