# Node logs, metrics and traces

Use the same flags with `metis-node run` and `build/metis-devnet run`. For example, use an existing Full node directory and a local OTLP/HTTP collector:

```sh
build/metis-node run --datadir "$NODE_DIR" --log-format=json --log-level=info \
  --trace-endpoint=http://127.0.0.1:4318/v1/traces --trace-sample-ratio=1
```

The defaults are text logs on stderr, level `info`, and tracing disabled. Levels are `debug`, `info`, `warn` and `error`. Setting an endpoint enables trace export with a default root sampling probability of 0.01. Set it to 1 for a short diagnostic run or 0 to keep metrics without sampled spans. A bare HTTP(S) origin uses the path `/v1/traces`. Start the collector separately. Export uses a bounded asynchronous queue and a three-second shutdown budget. An unavailable collector can lose spans while the node continues processing.

Scrape the loopback admin listener with `GET /metrics` or `GET /node/{peerID}/metrics`. The latter binds requests to the expected local node identity. Add deployment, network and instance labels in the scrape configuration. The endpoint shares its listener with privileged administrative operations. Use a local scraper or an authenticated proxy restricted to the metrics route for remote collection.

## Read local status

Set `NODE_DIR` to the running member's data directory. The CLI reads its saved loopback port and binds the request to that directory's PeerID.

```sh
build/metis-node status --datadir "$NODE_DIR" |
  jq '{Role, Head, LastAdvance, SyncMode, State, Reason, Source, ProgressObserved,
       Remote, RangesAtH, Ranges, History, HistoryWitness, HistoryDiskDelta,
       Settlement, SettlementCheck, Production}'
```

`/ready` returns the process ID. Use `Head.H`, `Head.E` and `Head.BlockID` to identify the last installed state. During production both `/head` and `/status` continue to serve the last complete Head. `LastAdvance` first appears when H increases in this process, including completion of a pending write during startup. Restarting at an already published Head leaves it absent until the next advance. A `safety_halt` overrides normal progress.

| SyncMode | What to check |
| --- | --- |
| `public` | An Observer or public Gateway discovers peers. Check `Source` and `Reason` for missing history or a source that cannot advance. |
| `dedicated` | A private Gateway pulls from configured seeds and can also accept publications. Check those seeds if disconnected. |
| `publication` | A private Gateway with no pull seeds reports `receiving_publications`. If H stops advancing, check its Validator's production and publication paths. |
| `gateways` | A Validator or Sequencer follows its configured Gateways. Check `Production` separately for a missing lease, unconfirmed history or inactive role. |

`ProgressObserved` dates the sync report. During replay, `Source` identifies the peer selected for the active history step. If a peer advertises a higher Head but cannot supply history, check `Source` and `Reason` for that peer even when another peer matches the local Head. A late replay of installed heights does not change the source of an advance. `Remote` is the most recently observed peer claim and may come from a different peer than `Source`. `RangesAtH` equals the installed H used for this request. Compare `Ranges.LogIndexTo` with E to check indexing progress. History metrics use the most recent maintenance sample. `Settlement` shows the installed Safe and Finalized projections at the last local verifier publication, with `AtH` and `Observed`. It is absent until a verifier publishes.

To check all locally covered finality records now, call `metis_getSettlementHeads` on a node exposing that RPC. The call also returns current execution tags. Check `SettlementCheck.Observed`, `AtH`, `FirstH`, `LastH` and `Error` for the latest full check or failed publication. The heights bound the requested local records, including when the check stopped early. Until a new publication succeeds, `Settlement` can still show the preceding successful sample. Investigate storage errors before relying on that sample.

A write outside a verified signed append can trigger a full pass at the next publication. Without an observed write, the node reopens one old endpoint per publication. For a fixed set of N installed endpoints allow up to N successful polling rounds for a persistent read failure to surface. There is no wall-clock bound when polling stops. Use the full RPC check if that delay is too long.

On a signing member, read `Production.Stage` and `Reason` with `ParentH` and `ParentBlockID`. `UsableGateways` was evaluated at `GatewaysAtH`. If present, `Duty` describes the sampled local reservation at `ParentH + 1`. A reservation may still lack a signature. `unknown` indicates a journal read error. Check the sample against the installed Head before acting.

- A Validator can report `open` or `selection` while blocked on routes. Once the saved auction is validated the stage becomes `recovering_open` or `recovering_selection`. `FreshOpen` records only the last live progress and lease check, including its parent, time and outcome. Recovery leaves it unchanged. A previous pass grants no future permission.
- A signed `result` can enter `recovering_result` without a live lease. `LastRecoveredResultH` records its installation even if the next height is blocked.
- A Sequencer waits for an Open and never starts one. A local `bid` can remain pending across restarts. `bid_pending` leaves the winner undecided locally. `delivering` and `delivering_recovery` indicate that the Sequencer supplied candidate input for the initial or recovery round.

## Check a local scrape

Obtain `NODE_ADMIN` from the [running node](full-and-archive.md#check-the-running-node). Run the following in the same shell.

```sh
curl -fsS "$NODE_ADMIN/metrics" | grep -E '^metis_(node_info|consensus_height|execution_height|safety_halted)[{ ]'
```

Check the role and compare the two heights with the node's status. A safety halt reports 1. If the endpoint responds but consensus height stops advancing, follow [Diagnosing a stalled node](#diagnosing-a-stalled-node).

## Reading the metrics

Process counters restart with the node. History release counters come from the durable maintenance cursor. Histograms record one completed operation per observation and expose `_count`, `_sum` and cumulative `_bucket` series. Time measurements use seconds. A failed attempt and its successful retry each contribute an observation. Scraping snapshots node state and in-memory telemetry. The history maintenance worker refreshes index coverage after installation and on periodic maintenance. A scrape reads the published CommonHead and L1 origin together and can complete while the validator holds the coordinator through a recovery round.

### Common head and L1

| Metric | Type | Meaning |
| --- | --- | --- |
| `metis_node_info{role}` | Gauge | One active series with value 1. Roles are `observer`, `validator`, `sequencer`, `gateway`. The configured `Retention.Mode` and current history `Ranges` appear in local status. |
| `metis_consensus_height`, `metis_slot_number`, `metis_execution_height` | Gauges | H, S and E from the installed CommonHead. A CL-only result advances H and S and preserves E. |
| `metis_common_head_timestamp_seconds` | Gauge | Protocol timestamp of the installed head. |
| `metis_head_last_advance_timestamp_seconds` | Gauge | Local Unix time of the last new installation in this process. Absent until this process first advances the head. Completing an interrupted WAL installation during startup counts as an advance. |
| `metis_blocks_installed_total{kind}` | Counter | One per successfully published new height. Kinds are `normal`, `no_reveal`, `invalid_payload`. Duplicate imports and failed verification contribute zero. |
| `metis_safety_halted` | Gauge | Local authenticated conflict halt, 0 or 1. |
| `metis_l1_published_slot`, `metis_l1_published_execution_height`, `metis_l1_published_timestamp_seconds` | Gauges | Beacon slot, execution block number and execution timestamp of the CL-published L1 anchor. |
| `metis_l1_lag_at_common_head_seconds` | Gauge | CommonHead protocol time minus published L1 execution time, floored at zero. |
| `metis_l1_applied_matches_published` | Gauge | 1 when the locally applied EL projection matches the current CL publication. A new CL anchor can legitimately precede its EL projection. |
| `metis_l1_publications_total{mode}` | Counter | One per installed NORMAL result. A changed publication is `update`, a carried publication is `inherit`. |

### Synchronization, storage and historical queries

| Metric | Type | Meaning |
| --- | --- | --- |
| `metis_sync_state{state}` | Gauge | Active role sync state or safety halt. States are `receiving_publications`, `checking_source`, `waiting_source`, `waiting_header`, `blocked_history`, `syncing`, `safety_halt`. A responding source at the local head can yield `waiting_header`. |
| `metis_sync_remote_consensus_height`, `metis_sync_remote_execution_height`, `metis_sync_remote_observed_timestamp_seconds` | Gauges | H, E and receipt time of the last observed Status, progress update or history page. Reading cached progress does not refresh the timestamp. Values can decrease when the source changes. |
| `metis_sync_stage_duration_seconds{stage,result}` | Histogram | `header_fetch` fetches a header page, `bundle_fetch` fetches the signed replay inputs or an explicit archive bundle. `replay_local` executes a signed record against the local parent state. `witness_fetch` fetches segmented archive Witnesses, and `replay_verify` runs the archive Witness check. `install` covers local verification through commit. Nested durations overlap. |
| `metis_sync_failures_total{reason}` | Counter | The last failed attempt determines the reason. If fallback fails, diagnostics include the earlier range attempts. Exhausted Finalized candidates report the last candidate’s height, BatchCommitment and cause. Interrupted public steps report `history interrupted`. Reasons include `source_unavailable`, `missing_history`, `missing_witness`, `invalid_header`, `invalid_bundle`, `unsupported_version`, `no_header_service`, `conflict`, `timeout`, `canceled`, `superseded` and `other`. Gateway reconciliation excludes cancellations and superseded steps. Public page processing returns before counting a stopped context or superseded step. Discovery or admission failures before a counted attempt can leave this counter unchanged. |
| `metis_history_maintenance_duration_seconds{task,result}` | Histogram | One pass of index, archive, signature, `history_witness`, execution Witness or state maintenance. Results distinguish `advanced`, `no_work`, `waiting` for a prerequisite, and `error`. |
| `metis_history_pruned_through_height` | Gauge | Highest consecutive processed Accepted endpoint, including native ranges verified and preserved. See [History retention](full-and-archive.md#native-l1-history-retention) for blockers. |
| `metis_history_released_objects_total` | Counter | Distinct native L1 proof objects actually released. Shared references do not add to this counter. |
| `metis_history_released_bytes_total` | Counter | Cumulative logical proof bytes removed. |
| `metis_history_compaction_disk_delta_bytes` | Gauge | Last CL file size after compaction minus size before it, including concurrent writes. Negative means smaller. Resets to zero on restart. |
| `metis_history_available_from_height{dataset}` | Gauge | Query floors from local history coverage. `cl_state` uses H. `el_state`, `proof`, `evm_trace`, `tx_index`, `log_index` use E. |
| `metis_log_index_available_to_height` | Gauge | Highest indexed E. Both log index bounds are absent when coverage is unavailable. |
| `metis_witness_pruned_through_height` | Gauge | Highest consecutively pruned witness H. Individual holes above the contiguous prefix do not advance it. |

### Production, delivery and recovery

On restart, the node restores pending penalties, Hub cursors and pending key gauges from the verified CL and EL state. A CL-only height inherits the last execution queue. Previously published heights leave process counters and the last advance time untouched. When recovery finishes an interrupted range, publication counts every new height once, including any prefix already on disk.

| Metric | Type | Meaning |
| --- | --- | --- |
| `metis_registered_sequencers` | Gauge | Installed registered list length. At 64 no further activation can fit until an exit frees a slot. |
| `metis_recoverable_sequencers` | Gauge | Installed members with permission and sufficient active Bond, excluding exit and SlashRestricted. Includes temporary Jail. One warns of the last qualified member. Zero allows Validator production once prior duties and external prerequisites are resolved. |
| `metis_eligible_sequencers` | Gauge | Eligible count at the latest verified signed Open on this parent. Zero is known without an Open if no member is recoverable. Otherwise absent until an Open is verified. A positive value without a valid bid calls for checking connectivity and pricing before retry. |
| `metis_earliest_jail_expiry` | Gauge | Unix second of the earliest outstanding Jail among recoverable members at the installed head or latest verified Open. Absent when no such deadline exists. Check for a return to auction at expiry. |
| `metis_production_blocks_total{source}` | Counter | Installed heights by source, including auction penalties. Signed imports and newly published proof or finalized suffixes count once. Staging and overlapping replays do not count. |
| `metis_last_build_eligible_sequencers` | Gauge | Eligibility from the parent roster at the last installed build’s OpenTime, including zero on a Validator build. Absent at Genesis or when restart has only a snapshot with no replay of the last build. |
| `metis_validator_production_seconds` | Gauge | Elapsed signed time in the consecutive Validator run observed by this process. Resets on auction. |
| `metis_validator_tips_wei_total{kind}` | Counter | Validator Priority Fees and settled KeyReveal Tips. |
| `metis_penalty_charged_gwei_total{kind,balance}` | Counter | Winning price charged on CL-only results and additional INVALID_PAYLOAD Bond slash. |
| `metis_pending_penalty_gwei`, `metis_treasury_penalty_paid_gwei_total` | Gauge, counter | Pending CL liability and payment at the following NORMAL. |
| `metis_hub_queued_requests`, `metis_hub_exported_sequence` | Gauges | Queue occupancy and export progress in the installed execution state. Check for ordinary saturation at 120 and governance saturation at 128. |
| `metis_pending_keys`, `metis_earliest_key_expiry_height` | Gauges | Occupied slots out of 64 and first pending deadline. The deadline is absent for an empty set. |
| `metis_key_requests_rejected_total{reason}` | Counter | Rejections at admission and activation. Query `metis_getRequest` for individual Bond and Tip refunds. |
| `metis_key_reveal_refunds_total{stage}` | Counter | Fee resolutions creating claims (`refundable`) and successful Escrow claim events (`claimed`) since process start. Use `metis_getRequest` at the installed head to check outstanding entitlements and separate Bond claims, including those created before a restart. |
| `metis_auction_attempts_total` | Counter | A fresh Validator Open intent was durably reserved. Retransmission of an existing intent contributes zero. |
| `metis_auction_route_preparations_total{cache,gateways}` | Counter | Targets per Open preparation. `warm` means at least one previously verified candidate is still eligible. Divide the rate with `gateways="2"` by the total rate for dual-Gateway candidate availability. Compare actual fallback outcomes separately. |
| `metis_production_stage_duration_seconds{stage,result}` | Histogram | `context` covers L1 confirmation and live readiness before choosing a source. `validator` covers drafting, execution, pacing and signing when nobody is eligible. A failed draft logs `validator build failed`. A closed auction without selection logs `production failed` with `result=closed_without_selection`. |
| `metis_auction_stage_duration_seconds{stage,result}` | Histogram | Local `prepare` (Validator route discovery and circuit preparation before the final parent check), `open`, `bid`, `bid_persist`, `bid_verify`, `freeze`, `selection`, `reveal`, `verify` and `result_sign` operations. Each synchronous group of direct receipts records its persistence duration. Verification and freezing cover the entire set. Role determines which stages run. Signing stages can include retrieval of existing durable signatures. |
| `metis_auction_delivery_events_total{event}` | Counter | Validator observes `first_byte` of a nonempty Reveal payload, `body_complete`, a successful journal write (`durable`), and `ack_sent`. Sequencer observes `ack_received`. Retransmission contributes new wire observations. |
| `metis_auction_deadline_misses_total{window}` | Counter | Late Bid signing or intake (`bid`) and late authenticated candidate delivery (`reveal`). A transport timeout alone does not establish a window miss. |
| `metis_results_signed_total{kind}` | Counter | One per newly persisted Validator result signature. Kinds match the installation counter. Replaying an existing signed intent contributes zero. |
| `metis_recovery_round` | Gauge | Active Validator recovery round observed during signing or resumption. Removed on installation. |
| `metis_recovery_events_total{event}` | Counter | Validator observes `round_started`, `notice_signed`, and `preimage_reused`. Sequencer observes `notice_delivered` on accepted recovery delivery requests and `stale_worker_rejected` on superseded delivery authorization. |

The registry and recoverable counts rebuild on startup and refresh after installation. Resolve alerts against the current gauges. The Open log records parent BlockID, height, attempt and signed time. Neither the local clock nor queued funding changes can clear a qualification alert.

### Execution and bid diagnostics

| Metric | Type | Meaning |
| --- | --- | --- |
| `metis_sequencer_bid_spent_gwei_total{index}` | Counter | Gwei charged on installation of each NORMAL, by Sequencer index. Zero bids leave the sum unchanged. |
| `metis_auction_selections_total{score_tie,amount_tie,max_bid}` | Counter | Local signed selections, with boolean labels for equal highest scores, equal winning amounts among the highest scores, and a win at the parent protocol ceiling. |
| `metis_auction_bid_work{stage}` | Gauge | Latest direct intake peak concurrent handoffs (`handoffs_peak`) and latest completed verification and freeze counts (`admitted`, `workers`, `frozen`, `comparisons`). |

Compare `bid_gwei` with the parent `bid_balance_gwei`, local `bid_reserve_gwei` and effective `bid_limit_gwei`. For zero quotes, `zero_reason=bid_balance` indicates an empty balance and `zero_reason=bid_reserve` indicates that the reserve covers the balance. Active Bond determines eligibility and score. Frequent ceiling hits warrant reviewing the budget before increasing traffic. Check the `transaction pool capacity` logs for occupied slots, executable and queued transactions, concentration and sustained saturation. `slots` and `pending_slots` measure geth storage across the entire pool and its pending lists respectively. `pending` counts each account’s contiguous executable prefix at the current parent, including the next base fee and cumulative execution, value and DA reservations. `queued` includes blocked suffixes. Concentration uses executable counts, and the slot cost estimate uses `executable_slots` divided by `pending` when nonzero. A DA price change can move transactions between these groups without changing physical occupancy. Inspect `signed candidate` for retries, declared gas, actual execution and state gas, and gas left. Correlate discarded candidates with deadline misses. Adjust [local settings](devnet.md#execution-limits-and-sequencer-pricing) separately from governance.

### Networking and resources

| Metric | Type | Meaning |
| --- | --- | --- |
| `metis_p2p_connected_peers`, `metis_p2p_connections{direction,transport}` | Gauges | Distinct connected peers and open connections. Directions are `inbound` or `outbound`; transports are `quic`, `tcp`, `relay`, `other`. |
| `metis_p2p_head_encodings_total` | Counter | Installed snapshots encoded for HeadUpdate. Compare with outbound `head-update` operations and payload bytes. One generation can supply many streams. A superseded snapshot can have no sends. Status uses separate encoding. |
| `metis_p2p_status_triggers_total{trigger}` | Counter | Outbound starts by `initial`, `silence`, `fallback`, `anomaly` or `retry`. The `coalesced` series counts merged requests without a new stream. Exclude it when comparing with Status operation totals. |
| `metis_p2p_request_duration_seconds{operation,direction,result}` | Histogram | Local Metis stream operation, identified by a fixed wire method. Includes outbound stream establishment and inbound admission/handling. The first outbound call on each connection includes any remaining wait for Status. Circuit preparation can finish Status before that call. Compare `routing/register` with `metis_relay_reservations_total` separately. Current registration and capacity survive unrelated history failures until expiration, revocation or disconnect. Each actual `status` exchange has its own duration sample. Expect one initial exchange per connection. Track `head-update` for one-way progress. Ordinary retries of a missing history record start at 200–300 ms and reach 3.2–4 s. New production checks and urgent Open requests can use the same source earlier. During a quiet chain the Dialer refreshes after 12 s and the Listener falls back after 15 s. Anomalies may trigger earlier refresh. One failed refresh excludes stale progress. A second consecutive failure closes the idle path or waits for existing Auction duties until their original deadlines. An accepted Status in either direction resets failures before draining. A completed send does not prove remote installation. |
| `metis_p2p_payload_bytes_total{direction}` | Counter | Inbound or outbound encoded application-frame payload bytes, including repeat transfers. Frame headers and transport overhead are excluded. |
| `metis_p2p_gossip_validation_total{topic,decision}` | Counter | Local `accept`, `ignore`, `reject` results for `tx/1`, `block/1`, `auction/1`. |
| `metis_p2p_dht_routing_peers` | Gauge | Public DHT routing table size on nodes participating in discovery. |
| `metis_relay_usable_gateways` | Gauge | For Validators, count of Gateways whose live leased connection passed the fresh Open lease and history check for the current parent at the end of maintenance. Loss of role authorization resets the gauge to zero before historical handoff. A failed download on another path still increments `metis_sync_failures_total`. For Sequencers, count of leased Gateways that completed synchronization in the last pass. |
| `metis_relay_reservations_total{action,result}` | Counter | Actual `create` and `renew` requests. A cached usable reservation contributes zero. |
| `metis_relay_fallbacks_total{operation}` | Counter | A `bid` or `reveal` exchange succeeded through a later configured Gateway. |
| `metis_background_streams`, `metis_background_stream_limit` | Gauges | Active background streams and stream budget. |
| `metis_background_connections`, `metis_background_connection_limit` | Gauges | Connections currently using background capacity and the connection budget. |
| `metis_background_bytes`, `metis_background_byte_limit` | Gauges | Reserved frame bytes and the frame memory budget. |
| `metis_background_object_bytes`, `metis_background_object_byte_limit` | Gauges | Reserved object bytes and the independent object budget. |
| `metis_background_rejections_total` | Counter | Cumulative background budget admission rejections. |

### RPC, transaction pool and process

| Metric | Type | Meaning |
| --- | --- | --- |
| `metis_rpc_http_requests_in_flight` | Gauge | HTTP requests inside the JSON-RPC handler, including time a state query spends waiting for state rotation. |
| `metis_ledger_replay_heights_total` | Counter | Heights verified while rebuilding historical native ledgers. Includes internal replay work with node telemetry. Current and verified predecessor ledger reads add zero. |
| `metis_ledger_replay_duration_seconds{result}` | Histogram | Time reconstructing a ledger after admission. Compare with request duration to distinguish replay work from queueing. |
| `metis_state_writer_wait_duration_seconds{operation}` | Histogram | Time waiting for readers to release the current state generation before `range` installation, `rotation` or a retention commit (`history_witness`, `signature_prune`, `witness_prune`). Excludes archive checks before queuing, the commit and subsequent compaction. |
| `metis_rpc_http_request_duration_seconds{status_class}` | Histogram | One observation per HTTP request, including a whole batch. Classes are `2xx`, `4xx`, `5xx`, `other`. |
| `metis_rpc_calls_total{method_group,result}` | Counter | One per inbound Geth method dispatch on HTTP, WS and IPC, including subscription requests, client notifications and individual batch items. Outbound subscription events do not enter the call counter. HTTP duration and in-flight series cover ordinary HTTP RPC only. Groups are `chain`, `state`, `logs`, `proof`, `trace`, `tx_submit`, `metis`, `other`. Results are `ok`, `invalid_request`, `method_not_found`, `invalid_params`, `unavailable` for a typed history error (-32001), `timeout` for a dispatch timeout (-32002), and `error` for other server failures. Invalid HTTP or whole-batch rejection can precede dispatch. |
| `metis_txpool_transactions{state}` | Gauge | Local pool sizes for `pending` and `queued`. |
| `metis_txpool_admissions_total{result}` | Counter | Transaction submission outcomes at the common pool boundary, including decoding failure. Results are `accepted`, `already_known`, `rejected`. |
| `metis_header_announcement_dropped_total` | Counter | The signed header announcement queue was full. Check peer progress and history synchronization for catch-up. |
| `metis_tx_announcement_dropped_total` | Counter | Local admission succeeded and the local propagation notification queue was full. |
| `process_cpu_seconds_total`, `process_resident_memory_bytes`, `process_open_fds`, `process_max_fds` | Counter / gauges | CPU time, resident memory and file descriptor use/limits from the standard process collector, subject to platform support. |
| `go_goroutines`, `go_memstats_heap_alloc_bytes`, `go_gc_duration_seconds` | Gauges / summary | Go runtime goroutines, allocated heap and GC pause observations. |

Operation results use `ok`, `error`, `timeout`, `canceled`, and `rejected` where admission is observable. Latency histogram upper bounds in seconds are 0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30 and 60, plus 120, 300 and 600 for maintenance. Use the observation count alongside a percentile. Metrics do not carry per-peer, per-height or per-request labels.

### Finalized DA publication

These samples are absent when Settlement tracking is disabled. Collection reads published state without L1 calls.

| Metric | Meaning |
| --- | --- |
| `metis_da_finalized_height` | Installed consensus H of the confirmed prefix |
| `metis_da_finalized_execution_height` | Execution E of the same endpoint, including zero |
| `metis_da_finalized_scan_height` | Last durable forward window end in L1 execution blocks |
| `metis_da_finalized_target_height` | Authenticated finalized L1 execution target |
| `metis_da_finalized_last_success_timestamp_seconds` | Unix time of a successful external check in this process, including empty windows |
| `metis_da_finalized_pending_batches` | Distinct BatchIDs waiting for a Manifest, coverage, local history or a gap |
| `metis_da_finalized_errors_total{reason}` | Process counter for failed `scan`, `proof`, `history` or `index` operations |

The first six are gauges. H and E appear together after a positive prefix. When Local reaches a previously authenticated Finalized endpoint, the installed view updates both gauges without waiting for another DA poll. Scan and pending count describe the durable index. If publishing its endpoint to the node fails, these gauges can advance while H and E retain their previous values. Target follows each new authenticated L1 observation even during a local retry. It can move ahead of the committed scan. Successful check time appears after the first completed external check. Idle polls do not refresh the timestamp. Compare target minus scan for L1 lag and `metis_consensus_height` minus DA height for L2 lag. If scanned through the target, check proof errors, missing history and matched suffixes waiting on a gap. The worker retries failed windows, alternates the preferred reference between repair rounds and retries failed proofs individually. Backoff starts at six seconds after completion and doubles to five minutes. A repeat with a registration below the scan floor can briefly increase the pending count. Persistent lag behind Local triggers repair even with no new blocks. Check both ELs for log retention and state proofs. Inspect the node logs for BatchID and L1 hash. Backlog changes report missing registrations, queued history checks and matched Batches waiting after a gap. A steady DA height alone does not diagnose a stopped Publisher.

## Diagnosing a stalled node

1. Check `up` and `changes(metis_consensus_height[5m])` for the same instance. Check `metis_safety_halted` and the active `metis_sync_state`. Compare the local head with the latest remote declaration and its observation time. An installed historical block can have an old protocol timestamp and a recent local advance time.
2. For a node that is progressing slowly, compare the P95 for completed stages using `histogram_quantile(0.95, sum by (instance, stage, le) (rate(metis_sync_stage_duration_seconds_bucket{result="ok"}[5m])))`. Check `increase(metis_sync_failures_total[5m])` alongside the latency result. For a producer, compare increases in signed and installed results on the same instance. For RPC errors inside HTTP 200 responses, group `rate(metis_rpc_calls_total{result!="ok"}[5m])` by instance, method group and result.
3. Read the state-change and installation logs for that role and height. At debug level each completed stage includes its result and duration. Logs inside sampled operations include `trace_id` and `span_id`. Find the trace in the OTLP backend and inspect its fetch, replay and install spans. Trace context stays inside the node process. Compare separate nodes by protocol height and attempt.
