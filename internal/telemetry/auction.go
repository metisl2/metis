package telemetry

import (
	"github.com/metisl2/metis/protocol"
)

// AuctionAvailability is an immutable snapshot. Attempt zero means that no
// signed Open is known for this parent.
type AuctionAvailability struct {
	Registered, Recoverable, Eligible     int
	Attempt, OpenTime, EarliestJailExpiry uint64
	parent                                protocol.Head
	jailUntil                             []uint64
}

func (n *Node) Availability(head protocol.Head) *AuctionAvailability {
	if n == nil {
		return nil
	}
	current := n.availability.Load()
	if current == nil || current.parent != head {
		return nil
	}
	return current
}

// ObserveRoster takes ownership of one jail deadline per recoverable sequencer.
func (n *Node) ObserveRoster(head protocol.Head, registered int, jailUntil []uint64) {
	current := &AuctionAvailability{parent: head, Registered: registered, Recoverable: len(jailUntil), jailUntil: jailUntil}
	for _, until := range jailUntil {
		if until > head.Time && (current.EarliestJailExpiry == 0 || until < current.EarliestJailExpiry) {
			current.EarliestJailExpiry = until
		}
	}
	old := n.availability.Swap(current)
	if old != nil && old.Registered == current.Registered && old.Recoverable == current.Recoverable {
		return
	}
	log := n.Logger.With("height", head.H, "parent", head.BlockID, "registered", current.Registered, "recoverable", current.Recoverable)
	if current.Registered == protocol.MaxSequencers {
		log.Warn("sequencer registry full")
	}
	switch current.Recoverable {
	case 0:
		log.Info("no recoverable sequencers, Validator production applies after prior duties resolve")
	case 1:
		log.Warn("last recoverable sequencer, monitor eligibility and production source")
	default:
		log.Info("sequencer availability updated")
	}
}

// ObserveOpen accepts only a verified Open. Retry attempts replace earlier
// observations, including when a delayed message crosses a head installation.
func (n *Node) ObserveOpen(o protocol.Open) {
	for {
		old := n.Availability(o.Parent)
		if old == nil || o.Height != o.Parent.H+1 || o.Attempt <= old.Attempt {
			return
		}
		next := *old
		next.Attempt, next.OpenTime = o.Attempt, o.OpenTime
		next.Eligible, next.EarliestJailExpiry = 0, 0
		for _, until := range next.jailUntil {
			if until <= o.OpenTime {
				next.Eligible++
			} else if next.EarliestJailExpiry == 0 || until < next.EarliestJailExpiry {
				next.EarliestJailExpiry = until
			}
		}
		if n.availability.CompareAndSwap(old, &next) {
			log := n.Logger.With("height", o.Height, "parent", o.Parent.BlockID, "attempt", o.Attempt, "open_time", o.OpenTime, "eligible", next.Eligible)
			if next.Eligible == 0 && next.Recoverable != 0 {
				log.Warn("all recoverable sequencers temporarily jailed", "earliest_jail_expiry", next.EarliestJailExpiry)
			} else {
				log.Info("sequencer eligibility updated")
			}
			return
		}
	}
}
