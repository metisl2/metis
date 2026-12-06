package da

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/protocol"
)

const (
	RawReplay               uint8 = 1
	ProvenReplay            uint8 = 2
	rawSignatureLengthBytes       = 4
	authFrameBytes                = 4 + 1 + 32 // segment stream extent, mode and list commitment
)

func (m BatchManifest) initialAuthCommitment() common.Hash {
	domain := crypto.Keccak256Hash([]byte("METIS_AUTH_LIST"))
	return crypto.Keccak256Hash(domain[:], m.NetworkInstanceID[:], m.SourceProtocolProfileID[:], binary.BigEndian.AppendUint64(nil, m.StartHeight), binary.BigEndian.AppendUint64(nil, m.EndHeight), m.ParentBlockID[:])
}

func appendAuthHeight(prior common.Hash, r *protocol.ReplayRecord, domain protocol.BlockIDDomain) (common.Hash, error) {
	list, err := r.AuthStatements(domain)
	if err != nil {
		return common.Hash{}, err
	}
	input := binary.BigEndian.AppendUint64(nil, r.Header.Height)
	input = append(input, byte(len(list))) // #nosec G115 -- AuthStatements bounds the list to 16 bids and four validator statements.
	for i := range list {
		root, err := protocol.HashTreeRoot(&list[i])
		if err != nil {
			return common.Hash{}, err
		}
		input = append(input, root[:]...)
	}
	return crypto.Keccak256Hash(prior[:], input), nil
}

func rawFrame(m BatchManifest, segments []byte, records [][]byte) ([]byte, error) {
	stream := binary.LittleEndian.AppendUint32(nil, uint32(len(segments))) // #nosec G115 -- builders bound the segment stream to MaxBatchBytes.
	stream = append(stream, segments...)
	stream = append(stream, RawReplay)
	stream = append(stream, m.AuthListCommitment[:]...)
	for _, raw := range records {
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			return nil, err
		}
		sigs := r.RawSignatures()
		expected := 4 + len(r.OtherBids)
		if r.Body.Recovery.DecisionRecoveryRound > 0 {
			expected++
		}
		if len(sigs) != expected {
			return nil, errors.New("missing original signature")
		}
		size, err := rawSignaturesSize(sigs)
		if err != nil {
			return nil, err
		}
		if len(stream)+size > MaxBatchBytes {
			return nil, errors.New("raw authentication exceeds batch budget")
		}
		stream = append(stream, byte(len(sigs))) // #nosec G115 -- at most MaxSequencers + 4 original signatures.
		for _, sig := range sigs {
			stream = binary.LittleEndian.AppendUint32(stream, uint32(len(sig))) // #nosec G115 -- rawSignaturesSize bounds each signature.
			stream = append(stream, sig...)
		}
	}
	return stream, nil
}

func recoverRawFrame(m BatchManifest, stream []byte) ([][]byte, error) {
	if len(stream) < authFrameBytes {
		return nil, errors.New("truncated batch stream")
	}
	n := int(binary.LittleEndian.Uint32(stream))
	if n <= 0 || n > len(stream)-authFrameBytes {
		return nil, errors.New("invalid segment stream extent")
	}
	auth := stream[4+n:]
	if auth[0] != RawReplay || m.ReplayMode != RawReplay || !bytes.Equal(auth[1:33], m.AuthListCommitment[:]) {
		return nil, errors.New("raw authentication header mismatch")
	}
	// Everything outside the compressed segment stream is already expanded.
	records, err := decodeSegments(stream[4:4+n], MaxBatchBytes-(len(stream)-n))
	if err != nil {
		return nil, err
	}
	auth = auth[33:]
	for i, raw := range records {
		var r protocol.ReplayRecord
		if err := protocol.UnmarshalSSZ(&r, raw); err != nil {
			return nil, err
		}
		check, err := protocol.MarshalSSZ(&r)
		if err != nil || !bytes.Equal(check, raw) {
			return nil, errors.New("noncanonical replay inputs")
		}
		sigs, remaining, err := consumeRawSignatures(auth)
		if err != nil {
			return nil, err
		}
		auth = remaining
		record, err := r.WithSignatures(sigs)
		if err != nil {
			return nil, err
		}
		records[i], err = protocol.MarshalSSZ(record)
		if err != nil {
			return nil, err
		}
	}
	if len(auth) != 0 {
		return nil, errors.New("trailing batch authentication data")
	}
	return records, nil
}

func rawSignaturesSize(sigs []protocol.NativeSignature) (int, error) {
	size := 1
	for _, sig := range sigs {
		if len(sig) == 0 || len(sig) > protocol.MaxNativeSignatureBytes {
			return 0, errors.New("invalid raw signature length")
		}
		size += rawSignatureLengthBytes + len(sig)
	}
	return size, nil
}

func consumeRawSignatures(auth []byte) ([]protocol.NativeSignature, []byte, error) {
	if len(auth) == 0 {
		return nil, nil, errors.New("missing signature sidecar")
	}
	count := int(auth[0])
	auth = auth[1:]
	if count == 0 || count > protocol.MaxSequencers+4 {
		return nil, nil, errors.New("invalid signature sidecar count")
	}
	sigs := make([]protocol.NativeSignature, count)
	for i := range sigs {
		if len(auth) < rawSignatureLengthBytes {
			return nil, nil, errors.New("short raw signature length")
		}
		length := binary.LittleEndian.Uint32(auth)
		auth = auth[rawSignatureLengthBytes:]
		if length == 0 || length > protocol.MaxNativeSignatureBytes || uint64(length) > uint64(len(auth)) {
			return nil, nil, errors.New("invalid raw signature length")
		}
		sigs[i], auth = auth[:length], auth[length:]
	}
	return sigs, auth, nil
}
