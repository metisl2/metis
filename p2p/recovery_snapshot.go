package p2p

import (
	"context"
	"encoding/binary"
	"errors"
	"io"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"
)

const snapshotPageBytes = chunkBytes
const MaxRecoverySnapshotBytes = 16 << 30
const snapshotIdentityBytes = 2 * common.HashLength

var recoverySnapshotPage = method{"recovery/snapshot-page", methodV1, snapshotIdentityBytes + 8, snapshotPageBytes, false, true}

func (h *Host) ServeRecoverySnapshots(read func(common.Hash, common.Hash, int64, []byte) (int, error)) {
	h.Handle(recoverySnapshotPage, func(_ peer.ID, request []byte) ([]byte, error) {
		if len(request) != snapshotIdentityBytes+8 {
			return nil, errors.New("invalid recovery snapshot request")
		}
		var accepted, registered common.Hash
		copy(accepted[:], request[:common.HashLength])
		copy(registered[:], request[common.HashLength:snapshotIdentityBytes])
		offset := binary.LittleEndian.Uint64(request[snapshotIdentityBytes:])
		if accepted == (common.Hash{}) || registered == (common.Hash{}) || offset > MaxRecoverySnapshotBytes || offset%snapshotPageBytes != 0 {
			return nil, errors.New("invalid recovery snapshot page")
		}
		data := make([]byte, snapshotPageBytes)
		n, err := read(accepted, registered, int64(offset), data) // #nosec G115 -- offset is bounded by MaxRecoverySnapshotBytes.
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		return data[:n], nil
	})
}

func (h *Host) FetchRecoverySnapshot(ctx context.Context, source peer.ID, accepted, registered common.Hash, dst io.Writer) error {
	identity := append(accepted.Bytes(), registered[:]...)
	for offset := uint64(0); offset <= MaxRecoverySnapshotBytes; offset += snapshotPageBytes {
		request := binary.LittleEndian.AppendUint64(identity, offset)
		data, err := h.Call(ctx, source, recoverySnapshotPage, request)
		if err != nil {
			return err
		}
		if uint64(len(data)) > MaxRecoverySnapshotBytes-offset {
			break
		}
		if _, err := dst.Write(data); err != nil {
			return err
		}
		if len(data) < snapshotPageBytes {
			return nil
		}
	}
	return errors.New("recovery snapshot exceeds size limit")
}
