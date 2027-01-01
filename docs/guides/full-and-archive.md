# Standalone Full and Archive Nodes

## Startup and Synchronization

Run `make metis-node-build`. For a fresh network, distribute `build/metis-node` and the complete approved network directory to each operator. Include `execution.l2state`. For a legacy migration, also distribute the matching `contracts/out/` and select it with `--artifacts`. Point `--network` at the approved network directory on first startup. For a legacy migration, first install the verified migration Genesis offline. The node checks the Genesis materials and local databases on restart. [Genesis package contents](genesis-and-l1.md)

Set `SOURCE` to the approved directory above. [Check the protocol schedule](genesis-and-l1.md#check-the-protocol-schedule) before initial startup and when upgrading the node. To verify standalone signature proofs, set `SignatureVerifier` to the path of the [approved verifier array](da-settlement.md#audit-a-public-signature-proof). For each node choose its own data directory, listener and admin port. The examples below run the Archive and Full processes in separate terminals.

Start each Archive node in its own data directory. Set `LISTEN` to the local QUIC listen multiaddr and `ANNOUNCE` to a QUIC multiaddr that other nodes can dial. Set `SEED` to a public node address on the same network, including `/p2p/<PeerID>`. Pass `--seed` more than once to provide multiple addresses. To join an existing loopback devnet, first start a public node on the Gateway's host, using the Gateway's loopback address as its seed. Give other machines the public node's reachable advertised address.

```sh
build/metis-node run --history.mode archive --datadir data/archive --network "$SOURCE" \
  --listen "$LISTEN" --announce "$ANNOUNCE" --seed "$SEED"
```

For TCP fallback, add `--tcp-listen /ip4/0.0.0.0/tcp/24900` and, behind NAT, `--tcp-announce /dns4/node.example/tcp/24900`. The JSON fields are `TCPListen` and `TCPAnnounce`. Pass both reachable multiaddresses with the same PeerID in repeated `--seed` values. In a core member’s `Gateways` list, use the fixed IP and port for each transport so the authenticated connection matches its address allowlist. Use two distinct Gateway identities on a public network. Private networks support one or two. Keep listener and announcement fields empty on Validator and Sequencer members. A public node advertises only transports it could bind. A dedicated Gateway’s `Seeds` list can include its partner Gateway for history recovery across a Validator rotation.

You can also put the startup options in JSON. For example, save the following as `archive.json`, replace the Genesis path and listen address, and run `build/metis-node run --config archive.json`.

```json
{
  "Dir": "data/archive",
  "History": {"Mode": "archive"},
  "Network": "data/approved-genesis",
  "Listen": "/ip4/127.0.0.1/udp/24900/quic-v1"
}
```

Fields supplied by defaults or the CLI are optional. Explicit CLI flags override JSON. Each of `--seed` and `--archive-peer` replaces the entire corresponding list. JSON accepts `Seeds`, `Archives`, `AdminPort`, and nested `History` and `RPC` objects. Unknown fields and type errors are rejected. Peer lists and optional history windows accept `null` for unset values. Genesis and artifact paths resolve against the command's working directory. On first startup, the node writes `network.json` and a private `peer.key` into its data directory. Restart with `metis-node run --datadir data/archive` to reuse the saved configuration, PeerID, and databases. You can also repeat the same startup configuration. To change settings, edit the saved configuration before restarting. Keep the key with the data directory, including when using a persistent Docker volume. If a previously configured node cannot load its key, restore the original key before restarting.

Once each Archive is running, read its PeerID with `metis-node status --datadir DATA` and set `ARCHIVE_A` and `ARCHIVE_B` to their respective PeerIDs for the Full configuration. The DHT resolves each identity to its actual address. The admin endpoint binds to loopback. Set a separate `--admin-port` for each node running on the same host. Use a second terminal to query status.

```sh
build/metis-node run --history.mode full --datadir data/full --network "$SOURCE" \
  --listen "$LISTEN" --announce "$ANNOUNCE" --seed "$SEED" \
  --archive-peer "$ARCHIVE_A" --archive-peer "$ARCHIVE_B"
```

### Check the configuration offline

Use the same node inputs as `run`. For a new Archive, use the file above. For an existing Full node, supply its data directory and any temporary RPC overrides.

```sh
build/metis-node config check --config archive.json
build/metis-node config check --datadir data/full --http --http.api eth,net,web3,metis
```

Compare `NetworkInstanceID` and `GenesisBlockID` with the approved network. Check the Observer role, public sync mode, listen and announcement addresses, effective history windows, Witness budget, enabled RPC namespaces and dependency counts. `RPC.KeyReveal` requires at least one endpoint serving `metis`. The report omits identity files, paths, reference URLs, PeerIDs and proof commands. The check reads existing inputs, including a saved identity and any supplied L1 references, settlement route and verifier configuration. It leaves data directories and keys unchanged.

Stop a running Observer before checking its installed directory. The check opens the installed Genesis stores read-only and compares their consensus and execution commitments with the selected network. If they differ, verify the saved network path and selected data directory before starting. For `--http.addr` and `--ws.addr` use a host name or an IP literal such as `::1`. Set the port separately. The check rejects URLs, credentials, paths and embedded ports without echoing the host argument.

For a migration network, a saved configuration alone is insufficient. If Genesis is absent, the check verifies the pending [snapshot import](#start-a-node-from-a-finalized-snapshot) journal and its Accepted endpoint. The check leaves the installation untouched. Startup resumes the installation and verifies the remaining state. After a rejected import, correct the inputs and repeat the import or install the verified migration Genesis offline.

This offline check covers standalone Observer configurations. It does not bind ports, contact peers, run external proof commands, test archive coverage or enter signing. Missing or invalid configured verifier files fail the check even though a running node can continue without proof-based sync. Use live status to check readiness and actual retained history.

### Check the running node

Set `NODE_DIR` to the running node's data directory, for example `data/archive`. In a second terminal, use the saved admin port and the PeerID reported by that node.

```sh
build/metis-node status --datadir "$NODE_DIR" | jq '{Role, PeerID, Head, SyncMode, State, Reason, L1Source, Ranges, RangesAtH}'
peer=$(build/metis-node status --datadir "$NODE_DIR" | jq -er '.PeerID')
port=$(jq -er '.AdminPort' "$NODE_DIR/network.json")
NODE_ADMIN="http://127.0.0.1:$port/node/$peer"
curl -fsS "$NODE_ADMIN/ready"
```

A successful readiness response returns the process ID. Check synchronization separately. Compare `Head.H` and `Head.BlockID` with the expected history at the same consensus height. A consensus-only result can advance `Head.H` without advancing `Head.E`. Use this `NODE_ADMIN` for the [DA Builder](da-settlement.md#start-the-builder) on the same host.

Every role supports [local status](node-observability.md#read-local-status), including Validator and Sequencer. `RangesAtH` identifies the installed `Head.H` used to read coverage. Indexing and pruning can advance independently of that height.

For a Full or Archive observer, compare the configured `Retention.Mode` with the current history `Ranges`. `FirstRecord` is the first locally installed replay input and is zero when the range is empty. A node recovered from finalized DA serves unsigned inputs when the evidence and current approval permit replay. A signed source serves retained Records even after it prunes their state Witnesses. The syncing node authenticates the L1 source and replays once from its installed parent state. For recovered heights it checks the signed decision window start in the final Record or authenticated replay input. Use an Archive with the required coverage to retrieve an old state Witness. `CLStateFrom` reports the state boundary, and `WitnessPrunedThrough` reports the consecutive pruned Witness prefix. Manual Witness pruning can also leave gaps above that prefix. `L1Source` reports the published and applied source roots, Beacon slot, execution block number, and timestamp. `GET /metrics` reports H/S/E, source time, sync status, background stream and byte budgets, and cumulative rejections. `Head.H` and `Head.E` are the last successfully installed native and execution heights. `checking_source` indicates that source checks are in progress. `syncing` means local replay has advanced, and `waiting_header` means a responding source supplied no height that can be installed next. For `waiting_source`, check seed nodes, advertised addresses, and reachability. For `blocked_history`, check `Source` and `Reason` and inspect the signed Record and required L1 source proof at the next height on that peer. `safety_halt` indicates that consensus recorded an authenticated conflict. `Source` identifies the history source tried during synchronization. The last Common Head is still available after restart, with an empty source. Pruning requires exactly two independent archives. Once both replays succeed, the command returns the range and the Common Head at its end.

### Replay Witness budget

Set `ReplayWitnessBytes` in the node configuration to limit the full length in bytes of a staged replay Witness. Zero selects 128 MiB for Full or 256 MiB for Archive. A Witness over 8 MiB travels separately in authenticated segments. If a valid index exceeds this local budget, provide sufficient memory and disk, raise the budget and restart to resume synchronization. A local refusal has no effect on consensus or penalties.

## JSON-RPC endpoints

See [node RPC capabilities](node-rpc.md) for the method list, role restrictions, H/E pinning, missing results and recovery after a disconnect.

On a standalone node the default endpoint is the private Unix socket `metis.ipc` in its data directory. IPC serves the methods available to the node's role. To enable HTTP and WebSocket on an initialized node, run:

```sh
build/metis-node run --datadir data/full --http --ws --http.api eth,net,web3,metis
```

HTTP listens on `localhost:8545` and WS on `localhost:8546`. Each defaults to `eth,net,web3`. Add `metis`, `txpool` or `debug` to the desired transport's API list to expose its methods. Query `rpc_modules` on that connection to see its namespaces. The loopback management port serves the node CLI, status and metrics.

| CLI options | Fields under `RPC` in JSON |
| --- | --- |
| `--http`, `--http.addr`, `--http.port`, `--http.api` | `HTTP`, `HTTPAddr`, `HTTPPort`, `HTTPAPI` |
| `--http.vhosts`, `--http.corsdomain`, `--http.rpcprefix` | `HTTPVHosts`, `HTTPCorsDomain`, `HTTPRPCPrefix` |
| `--ws`, `--ws.addr`, `--ws.port`, `--ws.api` | `WS`, `WSAddr`, `WSPort`, `WSAPI` |
| `--ws.origins`, `--ws.rpcprefix` | `WSOrigins`, `WSRPCPrefix` |
| `--ipcdisable`, `--ipcpath` | `IPCDisable`, `IPCPath` (absolute or relative to the node directory) |
| `--rpc.batch-request-limit`, `--rpc.batch-response-max-size`, `--rpc.http-body-limit` | `BatchRequestLimit` (1,000 calls), `BatchResponseMaxSize` (25,000,000 bytes), `HTTPBodyLimit` (5,242,880 bytes) |

Use JSON arrays for module, host and origin lists, or comma-separated values on the CLI. HTTP virtual hosts select accepted Host headers. HTTP CORS and WS origins select browser origins. With an empty prefix the endpoint is at `/`. The following config serves HTTP at `http://localhost:8545/rpc` and WS at `ws://localhost:8545/events` on one TCP listener:

```json
{
  "RPC": {
    "HTTP": true, "HTTPRPCPrefix": "/rpc",
    "WS": true, "WSPort": 8545, "WSRPCPrefix": "/events",
    "WSOrigins": ["https://wallet.example"]
  }
}
```

Save this as `rpc.json` and start the existing node with `build/metis-node run --datadir data/full --config rpc.json`. RPC settings supplied at restart apply to that run. Edit `network.json` to persist them. First startup saves the effective settings.

Use `eth_subscribe` over WS or IPC with `["newHeads"]` or `["logs", {"address": "0x…", "topics": [...]}]`. Pass `["logs", {}]` for all new logs. Both log subscriptions and `eth_getLogs` accept up to 100 addresses per filter. Use the returned ID with `eth_unsubscribe`. Events start with the next installed execution block. A single history installation can deliver several consecutive execution blocks. Consensus-only heights add no events.

Each WS or IPC connection shares a budget of 128 pending execution blocks across its subscriptions. The writer removes an entire interval from this count when it starts delivery. A publication can take the pending count above 128 in one step. If at least 128 blocks are still pending when the next execution interval is published, the node disconnects that client.

Save the last fully processed execution height for each stream. When a connection drops, reconnect, subscribe again, and query blocks or logs from the last processed height to fill the gap.

## Run a Node in Docker

Set `METIS_IMAGE_TAG` to the published tag and `SOURCE` to the absolute path of the approved network directory. This example publishes QUIC on UDP port 24900. Set `ANNOUNCE` to the reachable QUIC multiaddr and `SEED` to a public peer on the same network.

```sh
image="ghcr.io/metisl2/metis/metis-node:$METIS_IMAGE_TAG"
docker pull "$image"
docker volume create metis-node-data
docker run -d --name metis-node --mount type=volume,src=metis-node-data,dst=/data \
  --mount "type=bind,src=$SOURCE,dst=/network,readonly" \
  --publish 24900:24900/udp "$image" run --history.mode archive --datadir /data/node --network /network \
  --listen /ip4/0.0.0.0/udp/24900/quic-v1 --announce "$ANNOUNCE" --seed "$SEED"
docker exec metis-node metis-node status --datadir /data/node
```

Use [Docker Images](../development.md#docker-images) to build a local image and substitute its tag above.

## Start a Node from a Finalized Snapshot

Stop the exporting node. Export requires enough local history and execution state to reconstruct the requested finalized checkpoint. Import into a new directory before its first `run`. Set `Dir` to `data/full` in `full.json`, and supply the approved network path, listen address, and history sources as for a regular node. On both sides, use the locally approved Settlement route, the independently verified HistoryRegistry registration ID, its nonzero `checkpointVersions[id]` value as `HISTORY_VERSION` and the selected AcceptedID. Verify the mapping against an authenticated Registry state before export and import. A newer implementation’s current history version can differ.

```sh
build/metis-node snapshot --datadir data/archive export checkpoint.json \
  --route "$ROUTE" --checkpoint-id "$CHECKPOINT_ID" --history-version "$HISTORY_VERSION" --accepted-id "$ACCEPTED_ID" \
  --registration "$REGISTRATION" --accepted-evidence "$ACCEPTED_EVIDENCE"
build/metis-node snapshot import checkpoint.json --config full.json \
  --route "$ROUTE" --checkpoint-id "$CHECKPOINT_ID" --history-version "$HISTORY_VERSION" --accepted-id "$ACCEPTED_ID"
build/metis-node run --datadir data/full
```

For [bridge reconciliation](bridge-executor.md#verify-bridge-solvency-at-a-historical-checkpoint), append `--legacy-inventory inventory.json` to the export command. Both output paths must be new. The additional file binds `ExecutionHash` to the exported state and lists `L1Token`, `L2Asset` and integer `Supply` for every distinct inherited ERC20, even without an approved route. For Legacy, compare the frozen Genesis `ControllerCodeHash` and `ApprovedMappings` against the cutover record. A missing approval root field represents the all-zero root. An empty inventory is valid for Fresh. A missing or unreadable inherited representation stops export.

The node accepts records starting at the height after the anchor. If installation is interrupted, restart with the same directory. You can import with either history mode. In archive mode the node retains history from the imported checkpoint onward. Query an Archive with the required coverage for earlier history. [M5.3.10 Acceptance Evidence](../plans/m5.md#archive-replay-and-settlement-tags)

## History Retention

Nodes store execution state in a Path MPT. Rebuild old-format data directories from authenticated history. A Full node can also import an authenticated dual-root snapshot into a new directory.

For execution penalties 2 and 5, `GET /archive/{height}` serves the isolated candidate header and execution requests while the signed record and Witness are retained. Rotating CL/EL state leaves this material available. Witness pruning removes the candidate opening at the same height.

By default, a Full node retains Witness data for the latest 1,024 consensus heights, and state and proofs for the latest 2,048 consensus heights and 1,024 execution heights. FilterMaps indexes roughly 65,536 execution blocks, and transaction hashes are indexed for the entire history by default. Nodes retain raw execution data locally. Log queries outside index coverage scan receipts. Archive and signing nodes retain their complete installed Witness and state history by default.

Use `metis-node run --history.mode full|archive` to select a retention policy. The default is `full`. The `archive` mode retains local Witness and state data. Changing an existing node to archive mode preserves its current coverage and stops further Witness and state pruning. Recover earlier pruned data from authenticated history. Configure Gateway, Validator and Sequencer retention in their member launch files. [Gateway retention](devnet.md#gateway-retention) · [Signing member retention](devnet.md#signing-member-retention)

On first startup, set `--history.witness`, `--history.cl-state`, `--history.state`, `--history.logs`, `--history.logs.disable`, and `--history.transactions` as needed. For an existing node, edit `History` in `network.json` and restart. Set the mode in `History.Mode`. The corresponding configuration fields are `Witness`, `CLState`, `State`, `Logs`, `DisableLogs`, and `Transactions`. A zero Witness window disables automatic pruning. Set both state windows to zero to retain all state. A zero log or transaction index window indexes all local history for that index.

Configure [node settlement synchronization](da-settlement.md#settlement-observation) on the Full node and both Archive nodes. Set the approved route, two independent L1 CL/EL reference pairs and `History.FinalityEvidence` pointing to the raw registration and Accepted evidence. On the Full node, pin both independent Archives with `--archive-peer`. Run `metis-node status --datadir data/full` to see current coverage and any blocker. [Retention and Reclamation Rules](../../node/state_rotation.go)

Manual Witness pruning is a separate maintenance operation. Only run it for an interval you intend to remove locally. The node checks both recovery archives. This example selects heights 2 through 4 inclusive. Inspect coverage before and after with `status`.

```sh
build/metis-node status --datadir data/full
build/metis-node history prune-witnesses --datadir data/full --from 2 --to 4
build/metis-node status --datadir data/full
```

If an Archive connection or transfer is interrupted, the command reports `503 Service Unavailable`. Check both Archives and retry the same interval once they are reachable. A failed verification leaves the local Witnesses and both Archive cursors in place. Check `Ranges.WitnessPrunedThrough` for the consecutive pruned prefix. For `409 Conflict`, inspect the reported cause, such as invalid evidence or another maintenance operation, before retrying.

After deploying to independent hosts, record the on-site results in [Cross-Host Recovery Acceptance](../release.md#cross-host-recovery).

### Finalized signature retention

Full, Archive and signing nodes keep original signatures for at least the last 1,024 locally installed consensus heights by default. Set `History.SignatureHistory` or `--history.signatures` to change this minimum. A zero minimum still requires the complete finalized settlement range, local duty reconciliation and two successful archive recoveries.

On a production network, enable reclamation only after the [production release gates](../release.md#release-gates) pass. Configure the Settlement route and finality tracker, then add two durable mounts to the node configuration. Operators must place these on independent failure domains and retain both copies for the history they cover.

```json
{
  "History": {
    "SignatureHistory": 1024,
    "SignatureArchives": [
      {"FailureDomain": "east", "Root": "/archives/east"},
      {"FailureDomain": "west", "Root": "/archives/west"}
    ]
  }
}
```

Each root uses the Publisher's object names `<NetworkInstanceID>/<BatchID>/manifest.abi` and `<NetworkInstanceID>/<BatchID>/blobs/<index>`. IDs include the `0x` prefix. Place the complete output of `metis-da settlement publications collect` in `finality/`, or in `finality/<AcceptedID>/` for per-target evidence. Place the native History for every Codec 1 UPDATE in `history/<H>.history.json`. Each mount must be able to restore from Genesis through the target, with the approved Genesis and Settlement route as trusted inputs. Budget temporary disk and time for a fresh replay of the complete prefix on each mount.

A shared `finality/` directory may include later settlements. Before selecting the replay target, maintenance compares every authenticated endpoint in that evidence with local finality. A conflicting AcceptedID at any common endpoint stops reclamation and persists a safety halt. Preserve both sources for investigation. An absent target alone calls for repairing the mount and retrying.

Determine the approved recovery program separately for each interval. For every height lacking unsigned replay approval, place the original signed Record in `history/<H>.ssz` **on each mount**. The default build has no approved production program. Missing records leave `SIGNATURE_AUTH_PENDING` at the affected height. Restore the original file in that domain and repeat the check. Neither a second mount nor the live node supplies missing files during verification.

Every node, including an observer without a local signer, needs signer approval for each applicable historical program before reclaiming original CL signatures or releasing the corresponding custody obligations. Check the finalized certificate, retention window, pins and outstanding duties. With observer approval alone, the node keeps the original signatures and its pruning watermark stays unchanged.

A signing node also checks signer approval and archive coverage before retiring its journal. An independent Signature Proof installed before or after a finalized certificate remains available for replay and reconciliation if observer or signer approval changes. This applies only to heights covered by the verified proof, including after native sidecar release. Keep the proof, certificate and record bindings together. A missing binding on an otherwise unauthenticated height or a corrupt bound certificate blocks every operation that depends on it. After rotation, [check the retained inputs](#check-retained-history-after-a-restart) separately from the current head. A Signature Proof alone cannot authorize signature reclamation, Prepared custody release or journal retirement.

Maintenance advances one whole Accepted range at a time. Missing even one Blob of its last Batch in either domain keeps all signatures in the range and the previous cursor. To run the same check manually, use `metis-node history prune-signatures --datadir DATA`. The response includes the durable height, AcceptedID, domains, reclaimed sidecar count and logical bytes. Read the indexed `BatchCommitment` from the matching `RangeAccepted` event. Query `GET /signature-coverage/<BatchCommitment>` on the admin endpoint using the 0x-prefixed hash. The receipt covers the whole interval and identifies the AcceptedID and both verified domains. An individual BatchID has no receipt, even for a singleton. Current mount health comes from fresh recovery. When caught up, maintenance rechecks the pruned prefix hourly. Repair a failed mount and repeat the check. Monitor `metis_signature_pruned_through_height`, `metis_signature_prune_lag_heights`, `metis_signature_released_bytes_total` and `metis_signature_compaction_disk_delta_bytes`. Compare the CL watermark with `metis_signer_retired_through_height` on signing nodes. The CL delta includes concurrent writes. `metis_signer_compaction_disk_delta_bytes` reports the corresponding file-size change for the separate Signer Journal compaction. A proof-only height contributes zero removed sidecars.

During shutdown the admin connection can close while local compaction is still running. The node waits for that operation before closing its stores. After restart, check the durable pruning height before retrying a disconnected request.

A custodian that needs this node's original material reserves its range through the loopback admin API using `PUT /signature-pins/<owner>/<from>/<to>` with a unique 32-byte owner ID. A successful response means the entire native range is locally available and durably pinned. Release the pin with `DELETE /signature-pins/<owner>` only after fulfilling the duty or verifying the durable handoff. Pins survive restarts. Prepared Submitter batches hold their own content-addressed inputs. Preserve both originals independently whenever a penalty needs two signatures.

### Restarting a retired signer

Restart the same exclusive key backend with its original, intact Signer Journal and current CL/EL databases. Reuse the original `SignerJournal` setting in `operator.json`. The journal binds its retired height to the network, key, BlockID and AcceptedID. For a selected height still in progress, the journal retains the signed recovery authorization and any sealed Result request needed to resume that exact duty. Consensus signing waits for local authenticated finality and reconciliation of the remaining duties. A missing response from a remote signer requires the existing KMS reconciliation procedure. For a planned key change, follow the [operator rotation procedure](devnet.md#validator-and-sequencer-signing-keys).

A restored old Signer Journal cannot establish that it contains the latest unfinalized signing duties. Run recovered backups and imported snapshots as observers. Keep the original key disabled when exclusive control or the current journal cannot be established.

### Recovery before automatic state rotation

Each Archive persists a snapshot of the verified registered checkpoint C under `recovery-snapshots/<AcceptedID>.<RegisteredID>.json`. Before reclaiming state, the Full node independently restores C from each Archive and replays to the same pinned Common Head T. It also verifies the retired interval from its preceding recovery baseline through C using each Archive separately. Missing or invalid required data blocks reclamation. The Archives retain these materials after handoff. Confirm actual fault-domain independence and recovery time during release acceptance.

### Check retained history after a restart

Use [local status](#check-the-running-node) to identify the state checkpoint C
(`Ranges.CLStateFrom`) and installed head T (`Head.H`). S is the original
snapshot height or Genesis. Only a non-signing node that has rotated past S
can defer checking retained inputs from S+1 through C. This is automatic.
Startup still verifies the anchors, CL and EL state, Outbox and L1 finality,
preserves any safety halt, recovers pending writes and range installations,
and executes C+1 through T. A proof needed for startup is checked across
its entire required interval, even when it starts before C.

To test a retained input, enable the [`metis` HTTP namespace](#json-rpc-endpoints)
and set `H` to a hexadecimal native height above S and at or below C.
For example, use `0x1` for H1 on a node that started at Genesis.

```sh
RPC_URL=http://127.0.0.1:8545/
H=0x1
jq -nc --arg h "$H" '{jsonrpc:"2.0",id:1,method:"metis_getReplayRecord",params:[$h]}' |
  curl -fsS -H 'Content-Type: application/json' --data-binary @- "$RPC_URL" |
  jq -e 'if .error then error(.error.message) else (.result | startswith("0x")) end'
```

`true` confirms the requested replay input is available. Use
`metis_getSignedRecord` to check for the original signed bytes. A published
head or an advertised range alone guarantees neither result. The first
read can require verifying a complete proof interval. Later reads can
reuse successful checks in memory and still require current authorization.

On failure, check the requested height, [authentication failures](node-observability.md#synchronization-storage-and-historical-queries),
storage health and approval for the interval. Restore missing or damaged
history and its evidence from a verified backup or [replay into a fresh directory](da-settlement.md#replay-from-the-s3-archive).
Retry the same height. Unrelated history can remain available. If the node
reports `safety_halt`, preserve the conflicting evidence and keep signing
disabled pending investigation.

### Recover a missing Witness through a Gateway

Configure two distinct Archive peers and verify their coverage before pruning.
A receiver checks each height against its current parent. On missing or
damaged data it tries the other Archive from the beginning of that height.
A Gateway keeps each transfer on the requested Archive. Upgrade both ends of
the relay to use the second slot. If neither works, restore Archive service
and retry from the installed Head. Authenticated contradictions halt recovery.
These Archive peers are independent of the Publisher's single S3 bucket.
