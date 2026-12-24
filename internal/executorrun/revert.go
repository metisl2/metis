package executorrun

import (
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txmanager"
)

// A failed outer transaction cannot establish which operation caused it.
// Keep paid attempts in the account journal so rebuilding the source index
// or queue cannot silently authorize another paid Generic attempt.
type paidRevert struct {
	Transaction, Block, Authorization common.Hash
	Batch                             bool
}

func revertKey(id common.Hash) string { return "delivery-revert/" + id.Hex() }

func recordRevert(manager *txmanager.Manager, r txmanager.Record) error {
	inc := r.Included
	if inc == nil || inc.External || inc.Status != types.ReceiptStatusFailed || len(r.Intent.Messages) == 0 {
		return nil
	}
	for _, v := range r.Versions {
		if v.Hash != inc.Hash {
			continue
		}
		if v.Purpose == txmanager.CancelPurpose {
			return nil
		}
		raw, err := json.Marshal(paidRevert{inc.Hash, inc.Block, v.Authorization, len(r.Intent.Messages) > 1})
		if err != nil {
			return err
		}
		var updates []txmanager.TrackedTask
		for _, id := range r.Intent.Messages {
			updates = append(updates, txmanager.TrackedTask{Key: revertKey(id), Data: raw})
		}
		return manager.SaveTrackedTasks(updates...)
	}
	return errors.New("failed inclusion has no matching signed request")
}

// Fresh batches exclude every member of a paid revert. An isolated Generic
// revert requires diagnosis and a new authorization for that exact task.
// Existing signed liabilities remain the sole responsibility of recovery.
func retryAllowed(manager *txmanager.Manager, p scheduler.Permission, msg bridge.Message, batch bool) (bool, error) {
	raw, err := manager.Task(revertKey(msg.ID))
	if errors.Is(err, pebble.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var prior paidRevert
	if err := json.Unmarshal(raw, &prior); err != nil {
		return false, err
	}
	if batch {
		return false, nil
	}
	if prior.Batch || msg.MessageType != bridge.GenericCallKind {
		return true, nil
	}
	return !p.Indexed && p.Authorization != prior.Authorization, nil
}
