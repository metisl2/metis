package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

// OutboxRequestType follows the Hub family's 0x70 in EIP-7685 ordering.
const OutboxRequestType byte = 0x71

// OutboxSchedule is authenticated by the fresh Genesis and the settlement deployment.
type OutboxSchedule struct {
	OutboxDomain          common.Hash
	SuccessorOutboxDomain common.Hash
	OutboxActivationE     uint64
}

func (s OutboxSchedule) OutboxDomainAt(executionHeight uint64) common.Hash {
	if s.OutboxActivationE != 0 && executionHeight >= s.OutboxActivationE {
		return s.SuccessorOutboxDomain
	}
	return s.OutboxDomain
}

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
	return OutboxCheckpoint{true, domain, common.Hash(data[32:64]), binary.BigEndian.Uint64(data[88:])}, nil
}

func OutboxFromRequests(requests [][]byte, domain common.Hash) (OutboxCheckpoint, error) {
	var result OutboxCheckpoint
	for i, req := range requests {
		if len(req) < 2 || (i > 0 && requests[i-1][0] >= req[0]) {
			return result, errors.New("noncanonical execution request family")
		}
		switch req[0] {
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
