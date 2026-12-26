package noderun

import (
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
)

type nodeCollector struct {
	s         *service
	telemetry *telemetry.Node
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

var (
	descRegistered                         = prometheus.NewDesc("metis_registered_sequencers", "Sequencers registered at the installed common head.", nil, nil)
	descRecoverable                        = prometheus.NewDesc("metis_recoverable_sequencers", "Registered sequencers qualified except for temporary jail.", nil, nil)
	descEligible                           = prometheus.NewDesc("metis_eligible_sequencers", "Sequencers eligible at the latest verified Open on this parent.", nil, nil)
	descEarliestJailExpiry                 = prometheus.NewDesc("metis_earliest_jail_expiry", "Earliest outstanding jail expiry of recoverable sequencers at the installed head or observed Open, in Unix seconds.", nil, nil)
	descConsensusHeight                    = prometheus.NewDesc("metis_consensus_height", "Installed consensus height H.", nil, nil)
	descSlotNumber                         = prometheus.NewDesc("metis_slot_number", "Installed protocol slot S.", nil, nil)
	descExecutionHeight                    = prometheus.NewDesc("metis_execution_height", "Installed execution height E.", nil, nil)
	descCommonHeadTimestampSeconds         = prometheus.NewDesc("metis_common_head_timestamp_seconds", "Installed common head protocol time.", nil, nil)
	descL1PublishedSlot                    = prometheus.NewDesc("metis_l1_published_slot", "CL-published L1 beacon slot.", nil, nil)
	descL1PublishedExecutionHeight         = prometheus.NewDesc("metis_l1_published_execution_height", "CL-published L1 execution height.", nil, nil)
	descL1PublishedTimestampSeconds        = prometheus.NewDesc("metis_l1_published_timestamp_seconds", "CL-published L1 execution time.", nil, nil)
	descL1LagAtCommonHeadSeconds           = prometheus.NewDesc("metis_l1_lag_at_common_head_seconds", "Difference between installed common head and L1 execution times.", nil, nil)
	descL1AppliedMatchesPublished          = prometheus.NewDesc("metis_l1_applied_matches_published", "Applied EL origin matches the CL publication.", nil, nil)
	descSafetyHalted                       = prometheus.NewDesc("metis_safety_halted", "Node entered a protocol safety halt.", nil, nil)
	descSyncState                          = prometheus.NewDesc("metis_sync_state", "Active local synchronization state.", []string{"state"}, nil)
	descSyncRemoteConsensusHeight          = prometheus.NewDesc("metis_sync_remote_consensus_height", "Last consensus height declared by a sync source.", nil, nil)
	descSyncRemoteExecutionHeight          = prometheus.NewDesc("metis_sync_remote_execution_height", "Last execution height declared by the same sync source.", nil, nil)
	descSyncRemoteObservedTimestampSeconds = prometheus.NewDesc("metis_sync_remote_observed_timestamp_seconds", "Local receipt time of the latest remote head declaration.", nil, nil)
	descBackgroundStreams                  = prometheus.NewDesc("metis_background_streams", "Occupied background stream slots.", nil, nil)
	descBackgroundStreamLimit              = prometheus.NewDesc("metis_background_stream_limit", "Maximum simultaneous background streams.", nil, nil)
	descBackgroundBytes                    = prometheus.NewDesc("metis_background_bytes", "Reserved background frame bytes.", nil, nil)
	descBackgroundByteLimit                = prometheus.NewDesc("metis_background_byte_limit", "Maximum reserved background frame bytes.", nil, nil)
	descBackgroundConnections              = prometheus.NewDesc("metis_background_connections", "Connections using the background budget.", nil, nil)
	descBackgroundConnectionLimit          = prometheus.NewDesc("metis_background_connection_limit", "Maximum background connections.", nil, nil)
	descBackgroundObjectBytes              = prometheus.NewDesc("metis_background_object_bytes", "Reserved background object bytes.", nil, nil)
	descBackgroundObjectByteLimit          = prometheus.NewDesc("metis_background_object_byte_limit", "Maximum reserved background object bytes.", nil, nil)
	descBackgroundRejectionsTotal          = prometheus.NewDesc("metis_background_rejections_total", "Background budget admission rejections.", nil, nil)
	descHistoryPruned                      = prometheus.NewDesc("metis_history_pruned_through_height", "End height of the last processed Accepted range, including retained native history.", nil, nil)
	descHistoryReleased                    = prometheus.NewDesc("metis_history_released_bytes_total", "Logical native L1 History witness bytes removed.", nil, nil)
	descHistoryObjects                     = prometheus.NewDesc("metis_history_released_objects_total", "Distinct native L1 History witnesses removed.", nil, nil)
	descHistoryDiskDelta                   = prometheus.NewDesc("metis_history_compaction_disk_delta_bytes", "Net change in CL database file bytes over the last L1 History compaction.", nil, nil)
	descHistoryAvailableFromHeight         = prometheus.NewDesc("metis_history_available_from_height", "Available history lower bound in H for CL state and E otherwise.", []string{"dataset"}, nil)
	descLogIndexAvailableToHeight          = prometheus.NewDesc("metis_log_index_available_to_height", "Highest indexed execution block.", nil, nil)
	descSignaturePruned                    = prometheus.NewDesc("metis_signature_pruned_through_height", "End height of the last finalized settlement range whose signatures were fully pruned.", nil, nil)
	descSignatureReleased                  = prometheus.NewDesc("metis_signature_released_bytes_total", "Logical sidecar and PoP value bytes reclaimed.", nil, nil)
	descSignerRetired                      = prometheus.NewDesc("metis_signer_retired_through_height", "Highest consensus height fenced by the signer retirement journal.", nil, nil)
	descSignerDiskDelta                    = prometheus.NewDesc("metis_signer_compaction_disk_delta_bytes", "Net change in signer database file bytes over the last retirement compaction.", nil, nil)
	descSignatureDiskDelta                 = prometheus.NewDesc("metis_signature_compaction_disk_delta_bytes", "Net change in CL database file bytes over the last signature compaction.", nil, nil)
	descSignatureLag                       = prometheus.NewDesc("metis_signature_prune_lag_heights", "Heights beyond the signature window pending reclamation.", nil, nil)
	descWitnessPrunedThroughHeight         = prometheus.NewDesc("metis_witness_pruned_through_height", "Highest consecutively pruned witness height.", nil, nil)
	descP2pConnections                     = prometheus.NewDesc("metis_p2p_connections", "Open transport connections.", []string{"direction", "transport"}, nil)
	descP2pConnectedPeers                  = prometheus.NewDesc("metis_p2p_connected_peers", "Distinct connected peers.", nil, nil)
	descP2pDhtRoutingPeers                 = prometheus.NewDesc("metis_p2p_dht_routing_peers", "Peers in the local public routing table.", nil, nil)
	descTxpoolTransactions                 = prometheus.NewDesc("metis_txpool_transactions", "Transactions in the local pool.", []string{"state"}, nil)
)

var (
	descDAHeight      = prometheus.NewDesc("metis_da_finalized_height", "Continuous finalized DA coverage in installed consensus heights.", nil, nil)
	descDAExecution   = prometheus.NewDesc("metis_da_finalized_execution_height", "Installed execution height at the DA endpoint.", nil, nil)
	descDAScan        = prometheus.NewDesc("metis_da_finalized_scan_height", "Last durable forward log window in L1 blocks.", nil, nil)
	descDATarget      = prometheus.NewDesc("metis_da_finalized_target_height", "Authenticated finalized L1 execution target.", nil, nil)
	descDALastSuccess = prometheus.NewDesc("metis_da_finalized_last_success_timestamp_seconds", "Last successful DA check in Unix seconds.", nil, nil)
	descDAPending     = prometheus.NewDesc("metis_da_finalized_pending_batches", "Distinct pending publication candidates.", nil, nil)
	descDAErrors      = prometheus.NewDesc("metis_da_finalized_errors_total", "Failed DA synchronization operations.", []string{"reason"}, nil)
)

func collectDA(ch chan<- prometheus.Metric, head *protocol.Head, status l1sync.DAStatus) {
	gauge := func(desc *prometheus.Desc, value float64) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value)
	}
	if head != nil {
		gauge(descDAHeight, float64(head.H))
		gauge(descDAExecution, float64(head.E))
	}
	if status.Scan != 0 {
		gauge(descDAScan, float64(status.Scan))
	}
	if status.Target != 0 {
		gauge(descDATarget, float64(status.Target))
	}
	if status.LastSuccess != 0 {
		gauge(descDALastSuccess, float64(status.LastSuccess))
	}
	if status.Ready {
		gauge(descDAPending, float64(status.Pending))
	}
	for _, reason := range l1sync.DAErrorReasons() {
		ch <- prometheus.MustNewConstMetric(descDAErrors, prometheus.CounterValue, float64(status.Errors[reason]), string(reason))
	}
}

func (c nodeCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- descDAHeight
	ch <- descDAExecution
	ch <- descDAScan
	ch <- descDATarget
	ch <- descDALastSuccess
	ch <- descDAPending
	ch <- descDAErrors
	ch <- descRegistered
	ch <- descRecoverable
	ch <- descEligible
	ch <- descEarliestJailExpiry
	ch <- descConsensusHeight
	ch <- descSlotNumber
	ch <- descExecutionHeight
	ch <- descCommonHeadTimestampSeconds
	ch <- descL1PublishedSlot
	ch <- descL1PublishedExecutionHeight
	ch <- descL1PublishedTimestampSeconds
	ch <- descL1LagAtCommonHeadSeconds
	ch <- descL1AppliedMatchesPublished
	ch <- descSafetyHalted
	ch <- descSyncState
	ch <- descSyncRemoteConsensusHeight
	ch <- descSyncRemoteExecutionHeight
	ch <- descSyncRemoteObservedTimestampSeconds
	ch <- descBackgroundStreams
	ch <- descBackgroundStreamLimit
	ch <- descBackgroundBytes
	ch <- descBackgroundByteLimit
	ch <- descBackgroundConnections
	ch <- descBackgroundConnectionLimit
	ch <- descBackgroundObjectBytes
	ch <- descBackgroundObjectByteLimit
	ch <- descBackgroundRejectionsTotal
	ch <- descHistoryAvailableFromHeight
	ch <- descLogIndexAvailableToHeight
	ch <- descHistoryPruned
	ch <- descHistoryReleased
	ch <- descHistoryObjects
	ch <- descHistoryDiskDelta
	ch <- descSignaturePruned
	ch <- descSignatureReleased
	ch <- descSignerRetired
	ch <- descSignerDiskDelta
	ch <- descSignatureDiskDelta
	ch <- descSignatureLag
	ch <- descWitnessPrunedThroughHeight
	ch <- descP2pConnections
	ch <- descP2pConnectedPeers
	ch <- descP2pDhtRoutingPeers
	ch <- descTxpoolTransactions
}

func (c nodeCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.s
	view := s.node.History()
	if s.settlement != nil {
		collectDA(ch, view.PublishedDAHead(), s.settlement.DAStatus())
	}
	head, source, halted := view.Head(), view.SourceStatus(), view.Halted()
	s.statusMu.RLock()
	historyDelta := s.lastHistoryDiskDelta
	delta, signerDelta := s.lastSignatureDiskDelta, s.lastSignerDiskDelta
	state, ranges := s.progress.State, s.ranges
	s.statusMu.RUnlock()
	if halted {
		state = safetyHalt
	}
	usage := s.host.BackgroundUsage()
	if a := c.telemetry.Availability(head); a != nil {
		ch <- prometheus.MustNewConstMetric(descRegistered, prometheus.GaugeValue, float64(a.Registered))
		ch <- prometheus.MustNewConstMetric(descRecoverable, prometheus.GaugeValue, float64(a.Recoverable))
		if a.Attempt > 0 || a.Recoverable == 0 {
			ch <- prometheus.MustNewConstMetric(descEligible, prometheus.GaugeValue, float64(a.Eligible))
		}
		if a.EarliestJailExpiry != 0 {
			ch <- prometheus.MustNewConstMetric(descEarliestJailExpiry, prometheus.GaugeValue, float64(a.EarliestJailExpiry))
		}
	}
	ch <- prometheus.MustNewConstMetric(descConsensusHeight, prometheus.GaugeValue, float64(head.H))
	ch <- prometheus.MustNewConstMetric(descSlotNumber, prometheus.GaugeValue, float64(head.H))
	ch <- prometheus.MustNewConstMetric(descExecutionHeight, prometheus.GaugeValue, float64(head.E))
	ch <- prometheus.MustNewConstMetric(descCommonHeadTimestampSeconds, prometheus.GaugeValue, float64(head.Time))
	ch <- prometheus.MustNewConstMetric(descL1PublishedSlot, prometheus.GaugeValue, float64(source.BeaconSlot))
	ch <- prometheus.MustNewConstMetric(descL1PublishedExecutionHeight, prometheus.GaugeValue, float64(source.ExecutionNumber))
	ch <- prometheus.MustNewConstMetric(descL1PublishedTimestampSeconds, prometheus.GaugeValue, float64(source.L1ExecutionTime))
	ch <- prometheus.MustNewConstMetric(descL1LagAtCommonHeadSeconds, prometheus.GaugeValue, float64(head.Time-min(head.Time, source.L1ExecutionTime)))
	ch <- prometheus.MustNewConstMetric(descL1AppliedMatchesPublished, prometheus.GaugeValue, boolValue(source.Published == source.Applied))
	ch <- prometheus.MustNewConstMetric(descSafetyHalted, prometheus.GaugeValue, boolValue(halted))
	if state != "" {
		ch <- prometheus.MustNewConstMetric(descSyncState, prometheus.GaugeValue, 1, state)
	}
	if remote := c.telemetry.Remote(); remote != nil {
		ch <- prometheus.MustNewConstMetric(descSyncRemoteConsensusHeight, prometheus.GaugeValue, float64(remote.H))
		ch <- prometheus.MustNewConstMetric(descSyncRemoteExecutionHeight, prometheus.GaugeValue, float64(remote.E))
		ch <- prometheus.MustNewConstMetric(descSyncRemoteObservedTimestampSeconds, prometheus.GaugeValue, float64(remote.Observed.Unix()))
	}
	ch <- prometheus.MustNewConstMetric(descBackgroundStreams, prometheus.GaugeValue, float64(usage.Streams))
	ch <- prometheus.MustNewConstMetric(descBackgroundStreamLimit, prometheus.GaugeValue, float64(usage.StreamLimit))
	ch <- prometheus.MustNewConstMetric(descBackgroundBytes, prometheus.GaugeValue, float64(usage.Bytes))
	ch <- prometheus.MustNewConstMetric(descBackgroundByteLimit, prometheus.GaugeValue, float64(usage.ByteLimit))
	ch <- prometheus.MustNewConstMetric(descBackgroundConnections, prometheus.GaugeValue, float64(usage.Connections))
	ch <- prometheus.MustNewConstMetric(descBackgroundConnectionLimit, prometheus.GaugeValue, float64(usage.ConnectionLimit))
	ch <- prometheus.MustNewConstMetric(descBackgroundObjectBytes, prometheus.GaugeValue, float64(usage.ObjectBytes))
	ch <- prometheus.MustNewConstMetric(descBackgroundObjectByteLimit, prometheus.GaugeValue, float64(usage.ObjectByteLimit))
	ch <- prometheus.MustNewConstMetric(descBackgroundRejectionsTotal, prometheus.CounterValue, float64(usage.Rejected))
	ch <- prometheus.MustNewConstMetric(descHistoryAvailableFromHeight, prometheus.GaugeValue, float64(ranges.CLStateFrom), "cl_state")
	ch <- prometheus.MustNewConstMetric(descHistoryAvailableFromHeight, prometheus.GaugeValue, float64(ranges.ELStateFrom), "el_state")
	ch <- prometheus.MustNewConstMetric(descHistoryAvailableFromHeight, prometheus.GaugeValue, float64(ranges.ProofFrom), "proof")
	ch <- prometheus.MustNewConstMetric(descHistoryAvailableFromHeight, prometheus.GaugeValue, float64(ranges.TraceFrom), "evm_trace")
	ch <- prometheus.MustNewConstMetric(descHistoryAvailableFromHeight, prometheus.GaugeValue, float64(ranges.TransactionIndexFrom), "tx_index")
	if ranges.LogIndexFrom != nil && ranges.LogIndexTo != nil {
		ch <- prometheus.MustNewConstMetric(descHistoryAvailableFromHeight, prometheus.GaugeValue, float64(*ranges.LogIndexFrom), "log_index")
		ch <- prometheus.MustNewConstMetric(descLogIndexAvailableToHeight, prometheus.GaugeValue, float64(*ranges.LogIndexTo))
	}
	if s.signer != nil {
		ch <- prometheus.MustNewConstMetric(descSignerRetired, prometheus.GaugeValue, float64(s.signer.RetiredThrough()))
		ch <- prometheus.MustNewConstMetric(descSignerDiskDelta, prometheus.GaugeValue, float64(signerDelta))
	}
	if p, err := view.HistoryProgress(); err == nil {
		ch <- prometheus.MustNewConstMetric(descHistoryPruned, prometheus.GaugeValue, float64(p.Through))
		ch <- prometheus.MustNewConstMetric(descHistoryReleased, prometheus.CounterValue, float64(p.Bytes))
		ch <- prometheus.MustNewConstMetric(descHistoryObjects, prometheus.CounterValue, float64(p.Released))
		ch <- prometheus.MustNewConstMetric(descHistoryDiskDelta, prometheus.GaugeValue, float64(historyDelta))
	}
	if progress, err := view.SignatureProgress(); err == nil {
		ch <- prometheus.MustNewConstMetric(descSignaturePruned, prometheus.GaugeValue, float64(progress.Through))
		ch <- prometheus.MustNewConstMetric(descSignatureReleased, prometheus.CounterValue, float64(progress.ReleasedBytes))
		limit := head.H - min(head.H, s.retention.SignatureHistory)
		ch <- prometheus.MustNewConstMetric(descSignatureLag, prometheus.GaugeValue, float64(limit-min(limit, progress.Through)))

		ch <- prometheus.MustNewConstMetric(descSignatureDiskDelta, prometheus.GaugeValue, float64(delta))
	}
	ch <- prometheus.MustNewConstMetric(descWitnessPrunedThroughHeight, prometheus.GaugeValue, float64(ranges.WitnessPrunedThrough))
	counts := make(map[[2]string]int)
	for _, c := range s.host.Network().Conns() {
		direction := "outbound"
		if c.Stat().Direction == network.DirInbound {
			direction = "inbound"
		}
		transport := c.ConnState().Transport
		switch transport {
		case "quic-v1", "quic":
			transport = "quic"
		case "tcp":
		case "p2p-circuit", "circuit", "relay":
			transport = "relay"
		default:
			transport = "other"
		}
		counts[[2]string{direction, transport}]++
	}
	for key, count := range counts {
		ch <- prometheus.MustNewConstMetric(descP2pConnections, prometheus.GaugeValue, float64(count), key[0], key[1])
	}
	ch <- prometheus.MustNewConstMetric(descP2pConnectedPeers, prometheus.GaugeValue, float64(len(s.host.Network().Peers())))
	if s.mesh != nil {
		ch <- prometheus.MustNewConstMetric(descP2pDhtRoutingPeers, prometheus.GaugeValue, float64(s.mesh.Routing.RoutingTable().Size()))
	}
	if s.pool != nil {
		pending, queued := s.pool.Stats()
		ch <- prometheus.MustNewConstMetric(descTxpoolTransactions, prometheus.GaugeValue, float64(pending), "pending")
		ch <- prometheus.MustNewConstMetric(descTxpoolTransactions, prometheus.GaugeValue, float64(queued), "queued")
	}
}
