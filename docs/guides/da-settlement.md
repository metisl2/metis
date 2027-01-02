# Replay DA and Settlement

## Building, Publishing, and Recovering

### Prepare the publication inputs

Run from the repository root with `curl` and `jq`. The Builder follows a running node. Run both workers together by default or isolate the Publisher on a separate host.

| Input | Source |
| --- | --- |
| `SOURCE` | The [approved Genesis directory](genesis-and-l1.md#build-fresh-genesis-offline) used by the source node. |
| `NODE_ADMIN` | The [node's loopback URL](full-and-archive.md#check-the-running-node), including `/node/<PeerID>`. |
| `ROUTE` | The approved settlement route JSON file. Check all bindings against the [settlement export](l1-deployment.md#check-the-settlement-export). Use the corresponding `execution` and `beacon` endpoints. Local scenarios produce `route.json`. |
| `ARCHIVE_CONFIG` | Path to the [S3 configuration](#replay-from-the-s3-archive). Keep the S3 target configuration separate from the deployment route. The Publisher needs read and conditional write access to the bucket. |
| `publisher.json` | [Working account configuration](working-accounts.md#provisioning) for a dedicated, funded sender. Set `Network`, `Route` and `ArchiveConfig` to the paths in `SOURCE`, `ROUTE` and `ARCHIVE_CONFIG`. |
| `publication-permit.json` | Separate spending permission for the approved settlement target, inclusive group range and fee limits. |

Match the Settlement and HistoryRegistry proxy addresses and runtime CodeHashes, Metis network, SettlementInstanceID, history instance, history version and Ethereum chain to the approved deployment. Keep the initial implementations, their code hashes, ProxyAdmin and upgrade owner in the deployment audit. A compatible implementation upgrade preserves the route. The approved governance controls implementation code, dependencies, permissions, storage layout and historical semantics. Historical proofs authenticate the selected proxy state only. Stop on an incompatible layout or rule change until a formal protocol upgrade is approved.

In the permission’s `Target`, supply `ChainID` as a decimal string, `GenesisHash` as the Ethereum genesis hash, `Address` as the Settlement proxy and `Instance` as SettlementInstanceID. The Publisher checks the signing endpoint’s chain and canonical block, proxy code, network and instance. The intent binds the authorization, network, destination, BatchID, offset and ordered Blob commitments.

### Run the combined service

Build with `make contracts-build` and `go build -o build/metis-da ./cmd/metis-da`. Set `"Indexed": true` in both the account JSON and its separate publication permission. Review the historical backlog and spending limits before supplying permission. Existing selected Batches after canonical Accepted are immediately eligible, even on the first start.

Set `NODE_ADMIN` and create `da.json` with paths relative to the working directory. This example disables time-based sealing. **Without another Record or a forced boundary, settlement and withdrawals can wait indefinitely.** Review the [optional wait limit](#start-the-builder) before deployment.

```sh
jq -n --arg node "${NODE_ADMIN:?set the node admin URL}" '{
  "Node": $node,
  "Archive": "build/prepared",
  "Listen": "127.0.0.1:8080",
  "TargetBatchBlobs": 6,
  "MinLastBlobFillPercent": 87.5,
  "MinFreeBytes": 1073741824,
  "MaxPendingBatches": 8,
  "Publisher": {
    "Config": "publisher.json",
    "Permission": "publication-permit.json"
  }
}' > da.json
```

```sh
# Only once for a new dedicated account after the working account checks
build/metis-da tx init --config publisher.json
build/metis-da run --config da.json
curl -fsS http://127.0.0.1:8080/builder/status
jq '{lastError,canSend,nextNonce,oldest,pendingNonces,task}' "$(jq -r .StatusFile publisher.json)"
```

Existing deployments must remove `Duration`. Rename it to `MaxCollectDuration` to keep the previous positive wait limit. The old field is rejected.

Specify `StatusFile` in the account for the last command. Set optional `ProverTokenFile` in da.json to enable the protected private input API. The combined process reads Prepared data locally even if the account specifies a remote URL. It shares the signing account trust boundary with the API and Builder. Keep credentials out of da.json. Only the Publisher writes the Journal and the S3 archive.

The example reserves headroom for local development. Thirteen raw Blobs occupy 1,703,936 bytes before Prepared data and metadata. Eight maximum Batches alone can occupy 256 MiB of raw Blobs. Measure actual inputs, sealing workspace, Journal, compaction and maintenance needs on each filesystem. Raise the watermark accordingly. The service stops accepting new Records at or below the watermark or on an unknown reading. Durable input retains any original deadline. At the backlog limit, only an existing collection extending the current installed parent may finish. The Builder checks again when the first Record arrives after an idle wait. A saved prefix from another parent never grants capacity. New collection resumes automatically when both checks pass. Inclusion never deletes archive data.

For an integrated deployment, `Pending` counts selected Batches after Accepted minus the contiguous Published prefix with verified carriers. A gap keeps all following Batches pending. If the branch or Accepted anchor changes, check for `Known=false` and withdrawal of the previous credit. A rollback can put Pending above `MaxPendingBatches`. Leave the data in place and let publication catch up. A separate Builder enforces only the disk threshold and omits Pending.

Check `GET /builder/status` or the integrated `task.Builder` object. Expect `Ready=true`, `State="Ready"`, `API="Running"` and `Publisher="Running"` for a healthy combined service. A separate Builder reports `Publisher="Standalone"`. The first exiting worker appears in `Stopped` during shutdown. A paused service reports `Ready=false` and `DiskPaused` or `BacklogPaused`. Its selection can still have `State="Ready"` so the Publisher can clear the backlog. Leave recovery running. Check `Checked` for the last successful disk sample. A selected Blob that fails source commitment verification invalidates the selection until the Builder rebuilds it.

Expect increasing Prepared and Published boundaries in `task.Progress` and no persistent `lastError`. The `canSend` field reports spending capability separately. When an old nonce blocks progress, use `task.BatchID`, `task.GroupIndex`, `task.Nonce`, `task.Authorization` and `task.WaitingSeconds` to locate it. The first missing Batch on the current chain can differ from that liability. Treat `Known=false` as unconfirmed. Published is the continuous verified Included prefix after Accepted. It can retreat on reorg and does not indicate node DA finality. Selection expires after a missed five-second poll and five-second probe window. On `selection_changed`, verify the Builder's network, route, installed history and current anchor. On `source_mismatch`, inspect `pending`, `nextNonce`, `oldest` and the original authorization before changing modes. An obsolete pending transaction can block the sender indefinitely. Never delete its Journal, skip a nonce or assume that competitor coverage removes local exposure.

### Separate the workers

For process isolation, stop the combined process first. Preserve the Archive, Journal, account domain and permission. Use the Builder command below with `--min-free-bytes 1073741824` or a measured local threshold. Set `Prepared` in publisher.json to the online Builder URL and run the following on the signing host.

```sh
build/metis-da publisher run --config publisher.json --permission publication-permit.json
```

Protect cross-host traffic with an authenticated connection. Trust the designated Builder for installed L2 selection. Keep signing and archive write credentials on the Publisher host. The standalone Builder has no Publisher feedback and uses disk capacity alone. An offline archive cannot authorize discovery. Stop both processes before returning to combined mode. Reuse the original directories without repeating initialization.

### Start the Builder

Development Codec 1 carries [compact records](../design/da-settlement/publication.md#34-compactrecord-da-codec-1) and [conditional Anchor bytes](../design/da-settlement/publication.md#35-conditional-l1anchor) with [254-bit packing](../design/da-settlement/publication.md#41-254-bit-blob-packing). Earlier development carriers have the same version number and an incompatible layout. Use this procedure only for a disposable development network. A network that needs to continue existing publications requires its own approved upgrade.

1. Stop submission and publication. Keep the old binaries, deployment, data directories, signed tasks, pending transactions and archives together and isolated. Check the [shared fixtures](../development.md#da-packing-and-settlement-fixtures) with the new tools.
2. Start the matching Builder, Publisher, proof exporters, Rust consumers and recovery nodes with a fresh deployment, route, empty storage and separate object namespace. Build from the approved signed source. Confirm the first frozen Manifest, BatchID, Blob order and recovery before proceeding. Never open the old Prepared directory with the new Builder.
3. On failure save the height, Segment and record index, BatchID, Blob position, error and smallest failing input. Resume an active collection from its durable prefix with any original deadline. If the parent changes, expect the Builder to seal the old prefix locally before reading the new history. After a freeze or repair readback error, preserve the archive, restore any damaged originals including the compression and packing settings, and restart the writable Builder. Check the Prepared index and BatchID before resuming publication. Retry frozen tasks with the original bytes. Repair requires the original inputs and exact pinned identities, including the original signature if its object is lost. Missing inputs block repair. Replanning creates separate work and preserves existing obligations. Failed verification must leave the installed head unchanged.
4. To roll back, stop all new workers and restore the matching old binaries, isolated storage and old deployment together. Preserve all public commitments. Never point an old reader at a new publication or re-encode an accepted history in place.

Check the approved program identity, verifying key, `ProofConfigHash` and verifier authorization before publishing. After the first acceptance, compare the receipt's AcceptedID and height with the recovery report's `TargetAcceptedID` and `VerifiedThrough`. Require an empty `Gap` and a `CommonHead` matching the signed history.

Each Batch can carry up to 256 Blobs of 130,048 payload bytes each. The encoded stream (L), decompressed compact records (Q) and reconstructed canonical records (R) must each fit in 31.75 MiB (33,292,288 bytes), including the outer extent and complete dictionary. Both expanded Segment sizes are limited to 16 MiB. The 12 MiB native Record limit still applies. A full 64-Batch range can contain 2 GiB of raw Blobs. Size storage and measure peak memory for the actual processing path.

All three settings are optional. Omit the field to use its default. An explicit JSON `null` for any of these settings stops startup with the field name. Use `da.json` for `metis-da run` or the matching flags for `builder run` and `builder build`. Replace the old `--duration` flag with `--max-collect-duration` to retain a wait limit.

| Combined service field | Builder flag | Default | Allowed values |
| --- | --- | --- | --- |
| `MaxCollectDuration` | `--max-collect-duration` | Time-based sealing disabled | Positive duration with units (`s`, `m`, `h`). Omit to disable. Zero and negative values are rejected. |
| `TargetBatchBlobs` | `--target-batch-blobs` | `6` | Integer from 1 to 256 |
| `MinLastBlobFillPercent` | `--min-last-blob-fill-percent` | `87.5` | Percentage from 0 to 100, including fractions |

Normally the Builder seals a Batch when the encoded data occupies at least the target number of Blobs and the last Blob reaches the configured fill. With the defaults the first qualifying interval is 764,032 through 780,288 encoded bytes. At 780,289 bytes the Builder continues filling Blob seven. A setting of `0` accepts any occupied tail and `100` requires a full last Blob. Only the final group of each Batch may contain fewer than six Blobs per L1 transaction.

**Default behavior.** The Builder keeps both size thresholds unchanged as the Batch ages. Hard limits and protocol version changes can end collection earlier. If the expanded byte budget cannot fit another Record, the Builder seals without waiting for the next height, even after restart. Without a time limit, a partial Batch with room for another Record can stay open indefinitely if traffic stops. Settlement and withdrawals that depend on that Batch will also wait. An idle Builder never emits an empty Batch.

**To bound collection**, set `MaxCollectDuration` in the JSON file or add `--max-collect-duration` with a positive duration to the command below. Count from the first Record admitted locally. At expiry, the Builder stops admitting new Records and seals the complete saved prefix even during a source outage. Allow time for source lag and backpressure, preparation, the Publisher queue, archiving, L1 submission and inclusion, retries, proving, acceptance and relay. Choose the limit within the smaller remaining settlement and withdrawal budget.

Estimate filling time by dividing the target encoded bytes by measured encoded bytes per second. Measure `Manifest.encodedLength` over representative intervals, including quiet periods. If the wait limit usually arrives first, consider a smaller Blob target. Restart to change settings. New settings apply to the next Batch. A pending online Batch retains its original packing settings and deadline, including the absence of a deadline. To finish an untimed prefix at an installed height, stop the online writer and use the offline procedure below.

- Read `GET /builder/status` for `Collection.StartHeight`, `EndHeight` and `CollectionStartedAt`. A missing `Deadline` means time-based sealing is disabled for that collection. The object disappears at Prepared handoff. If the deadline passes with a persistent prefix, check preparation, storage and worker errors.
- For `task.Progress.Known=true`, compare the current time with `task.Progress.OldestPending.CollectionStartedAt` for the first selected Batch missing verified publication coverage. The `FinalizationStartedAt` and `PreparedAt` timestamps separate collection from preparation and subsequent publication delay. Check `task.Progress.Batch` and `Missing` before correlating the sender's `task.FirstBroadcastAttempt`, `FirstBroadcastObserved` and `Included` by Batch and group. A sender can still be handling a different nonce.
- Track source lag before admission and settlement after inclusion independently. The wait limit covers only collection.

```sh
make contracts-build
go build -o build/metis-da ./cmd/metis-da
build/metis-da builder run --node "$NODE_ADMIN" --route "$ROUTE" --network "$SOURCE" --archive build/prepared
```

Leave this process running. It prints its listener address. The default is `127.0.0.1:8080`. For an offline build from a closed node, run the following with an installed end height. Stop the online writer before sharing its archive.

```sh
build/metis-da builder build --network "$SOURCE" --route "$ROUTE" --datadir "$DATADIR" \
  --archive build/prepared --through "$HEIGHT"
```

By default an offline build collects by capacity and stops at `--through` or an earlier mandatory boundary. It never waits for a future Record. To impose a wait limit, supply `--max-collect-duration`. If an untimed build is interrupted, resume the closed range offline or start the online Builder to seal the saved prefix before any upstream checks. Serve the closed archive separately with `metis-da archive serve --archive build/prepared`.

Add `--next` to return only the first Batch after Accepted. The frozen Batch must fit within `--through`. If Accepted already covers the requested end, both offline modes reconcile any displaced prefix locally and print nothing.

After a rollback, `--next` preserves the deadline of a collection that follows a frozen Batch only when the Builder can verify and reuse that Batch without repair. For example, if H1–H2 is frozen and a Blob is missing, the Builder seals the pending H3 locally before repairing H1–H2. H4 then starts a separate Batch, which can increase the Blob count. Both direct reuse and successful repair preserve the original BatchID, `PreparedAt` and Blob bytes of H1–H2.

### Recover a stopped Builder

Check `GET /committed/{H}?form=header` on the Builder source. HTTP 404 on a future height means the node has yet to install H. Retry HTTP 503 subject to any collection deadline. If the signed record remains unavailable, use an Archive retaining that record.

For a missing Published opening, check `GET /committed/{parentHeight}?form=opening` on the trusted source. Expect the original parent Head and its Opening, including on an all-INHERIT Batch. A 410 means that parent predates the retained state. Switch to an Archive with the required CL state. The offline Builder also needs the stored parent state to open the Published leaf.

For an UPDATE error at H use the reported Plan with `GET /committed/{H}?form=anchor&plan={Plan}`. Expect exactly 252 raw bytes. A 404 here means the installed record lacks its preimage. Restore the matching source data or switch to an Archive. Keep the collection directory and restart with the same target. Confirm that the earlier complete prefix retained its deadline and that the next successful admission includes the missing height. If the deadline has elapsed, check for a separately frozen prefix. Every retry after a CL-only result needs its own preimage in the carrier.

Check the logged height, BatchID and range against the settlement target, authenticated Accepted anchor and jointly installed history. Keep the archive and its custody records intact.

- For a signer mismatch, correct the committed source and restart. The refused record never advances the durable prefix. A previously accepted prefix retains any original deadline. If an earlier binary already persisted an invalid witness and writable reopen fails, preserve the store and restore a known-good archive with the same obligations before retrying.
- For a failed readback, stop the writer. Check storage and restore damaged originals before writable reopen. A repair requires the exact pinned inputs, including the original signatures, and the archived compression and packing settings. Confirm the same BatchID and preparation time after repair.
- For a retired **selected** Batch, verify the route and Accepted anchor first. A finalized task may already be covered. Stop if the route still requires that exact retired witness. Its release is permanent in this archive.
- For `collection reproduced batch` on a **new target**, the Builder has dropped only the duplicate collection. A size or version boundary can reproduce the ID on every restart, even with more committed heights. Plan a distinct Batch from the same signed history.

For a new plan, pause publication, stop the Builder and any archive server, and close the source node. Use its signed data directory, the approved network and route, and the same exclusive archive. Set `END` to a committed height inside the failed range, before the previous end when possible. For example, use H1 to split a size-limited H1–H2 Batch.

```sh
build/metis-da builder build --network "$SOURCE" --route "$ROUTE" \
  --datadir "$DATADIR" --archive "$ARCHIVE" --through "$END"
```

For a one-height range forced by a version change, keep that end height and add `--none` if the original used Zstd. If the original forced NONE, enabling compression can change the bytes. The encoder can choose NONE in either mode. If no distinct ID is possible, keep publication stopped for that target and review the available signed history and settlement route. Never delete retirement markers or overwrite an accepted Batch.

Check the emitted Prepared JSON for a distinct ID, the expected parent, range and Blob order. For an unchanged range compare both Replay and Auth commitments with the original. Restart the online Builder on the same archive and confirm it extends the new selection before resuming publication.

### Select a frozen Batch

In the second terminal, set `PREPARED` and the publisher's `Prepared` field to the Builder's listener URL.

```sh
PREPARED=http://127.0.0.1:8080
curl -fsS "$PREPARED/batches?after=0" | jq '{IDs, Next}'
```

Use the returned `Next` as the next `after` cursor to read subsequent pages. If the page is empty, wait for a frozen job and query the same cursor again. Set `BATCH_ID` to the intended ID from the list. Check its height range and last block against the source history before selecting a zero-based Blob index.

```sh
curl -fsS "$PREPARED/batches/$BATCH_ID" | jq '{ID, Manifest, BlobVersionedHashes}'
```

### Publish and verify Blob groups

For a new account, verify exclusive control and the absence of untracked pending transactions, then initialize the journal once. Keep the journal across restarts.

```sh
build/metis-da tx init --config publisher.json
```

Stop the resident Publisher before a one-shot run. Select exactly one explicit group or the complete Batch. The second example assumes at least seven Blobs. A single-group request must be authorized. For `--all`, authorize every missing group before adding watches. Previously covered groups still require verification.

```sh
build/metis-da publisher publish "$BATCH_ID" --group 0 --config publisher.json --permission publication-permit.json
build/metis-da publisher publish "$BATCH_ID" --group 1 --config publisher.json --permission publication-permit.json
build/metis-da publisher publish "$BATCH_ID" --all --timeout 30m --config publisher.json --permission publication-permit.json
```

Compute N from the frozen Manifest length, g in 0…ceil(N/6)−1, offset=6g and count=min(6,N−offset). For nine Blobs, g=0 covers 0–5 and g=1 covers 6–8. No count override is accepted. The default timeout is five minutes. A budget for four Blobs can fund g=1 separately while g=0 waits.

Check `state=included`, `batchID`, `offset`, `count` and `covered == count`. Single-group reports include `groupIndex`. Each `carriers` entry reports `groupIndex`, derived `offset/count`, `txHash`, `blockNumber` and `local`. Filter the proxy by signature and BatchID. Expect exactly two topics. Compare the 256-byte `BatchRegistered` data with the Manifest and the 32-byte `DAPublished` data with the ABI word for g. Verify the canonical receipt and every ordered Blob hash against Prepared. Identify wrapper logs by block hash, transaction hash and log index. Check one carrier per requested group in ascending order, including peer transactions.

`--timeout` bounds the whole request. A shorter RPC or two-minute round deadline allows another observation within that budget. The Publisher checks the prior head before resuming a confirmed prefix and repeats verification on a replacement branch. Expiry of the request exits unsuccessfully. Before Prepared supplies the Batch length, pending results omit `offset/count` and a single request identifies its group. Inspect the last available `pending` result, including `missingGroups` when available, and check the journal. If `accountPending` is true, even after full external coverage, resume the [resident Publisher](working-accounts.md#normal-operation) with the same journal to track outstanding transactions. Check [settlement heads](#settlement-observation) separately for Safe and Finalized status.

With the writer stopped, inspect a local transaction by its account nonce. For example, for nonce zero run

```sh
build/metis-da tx report --config publisher.json --nonce 0
```

### Read Prepared inputs

`GET /batches/{id}` returns the Manifest and ordered hash index. `GET /batches/{id}/blobs/{index}` returns the raw Blob.

Check the approved [protocol schedule](genesis-and-l1.md#check-the-protocol-schedule) with `metis-node genesis inspect protocol-schedule --network "$SOURCE"`. The Builder checks the actual `ExecutionTime` of each Open and result, including CL-only records. The first record using a new version starts a new Batch. The [256-byte ABI Manifest](../design/da-settlement/publication.md#51-manifest) uses eight words. Number words from zero. In word 1, require 20 zero bytes, then read the 4-byte codec and 8-byte length. Read word 3 as four unsigned 8-byte integers in order, first the start and end heights, then the start and end execution times. All integers are big-endian. Use the exact bytes from `BatchRegistered` to recompute the BatchID before storing the manifest. Verify its `startExecutionTime` and `endExecutionTime` against the records. The Publisher retains the ordered hash index and every signed transaction for the BatchID, group index and settlement target. When a later upgrade is appended, keep the same Prepared archive, task selection and sender journal. Recheck the parent and canonical coverage before retrying. Preserve the original bytes and authorization constraints.

Before delivering a proof, compare **both** execution times of every Batch with the full approved plan. Check `checkpointVersions(checkpointID)` on the fixed Registry. Stop on zero or a mismatch with the eight-word preimage. Read `proofConfigs(P)` on Settlement using the approved ProofConfigHash. Require its enabled flag, protocol and history versions, verifier, program and VK to match. Several programs can be live for the same versions. If governance disabled P, keep the old evidence and reprove outstanding work using an enabled program. Historical verification always uses the recorded P.

Keep the approved Ethereum genesis, fork and preset rules with each Guest release. A Registry upgrade preserves old entries. Compare `scheduleCommitments(version)` with the prefix through that version. V1 uses its initial version and an empty list. V2 includes its activation. A later V3 leaves both prefixes unchanged.

### Prepare one settlement range

Supply 1–64 complete Prepared BatchIDs in execution order from a closed node and its Prepared archive. The following example joins two contiguous Batches. Use a single ID for a singleton. The command emits the verified inputs on stdout and writes the full Blobs in Manifest order separately.

```sh
metis-da inputs export "$FIRST_BATCH_ID" "$SECOND_BATCH_ID" \
  --archive "$PREPARED" --datadir "$CLOSED_NODE" --network "$SOURCE" --route "$ROUTE" \
  --blobs range.blobs --transitions range.jsonl > range.inputs.json
cargo run --locked --quiet -p metis-da-blob --bin verify-da -- range.inputs.json range.blobs
```

A persisted safety halt blocks offline collection and proof input export. Preserve the conflict evidence and investigate the halt before retrying. Protect the exported JSON as private proof input. Require one `PublishedOpenings[i]` per `Prepared[i]` in order, bound to the CL root of that Batch’s actual parent. The Rust command rejects an absent, duplicated, reordered or mismatched opening. Keep the array even when every record inherits its parent Anchor.

For State replay, keep the closed node’s Witnesses, UPDATE histories, execution openings and candidate openings through the requested range. Use distinct output paths. Consume the files only after a successful exit. `range.jsonl` contains one [unsigned transition](../design/da-settlement/proven-replay.md) per height. Pass its lines in order to `StateReplay::advance_export` under the approved parent, starting a Batch at each Manifest boundary. A missing Witness stops the export at that H. Omit `--transitions` for publication checks that need only the summary and Blobs. The stream cannot authorize signatures.

Check the ordered list, packed range, Blob count, BatchCommitment, folded replay and RangePublicationCommitment. The second command checks complete KZG commitments natively. Obtain the approved proof for the same data, State and signatures and one registered checkpoint covering all required facts. The 896-byte public values bind P at [64,96), prefix at [96,128), list, replay and publication at [128,224), checkpoint at [224,256), then parent and post. Compare every `publishedBitmap(id)` to the full mask derived from that Batch’s Blob count. Wait on missing positions. Recheck the live parent, approval, authorization and coverage immediately before submitting `acceptRange(P, (ids, range, replay, checkpoint, post), proof)`.

Expect one `RangeAccepted` with the exact ordered IDs, their commitment and P. Only the last height opens a record. Keep every individual BatchID for archive lookup. Store the consecutive 256-byte Manifests under `<BatchCommitment>.manifest.abi` for finalized synchronization. Missing data in either recovery domain blocks signature release for the range.

For external signature workers, pass `--prover-token-file FILE` to `builder run` or `archive serve`. Configure a private bearer token containing at least 32 non-whitespace bytes. Bind the listener to loopback and use authenticated TLS termination or a protected tunnel for remote access. The worker discovers durable batches from `GET /batches`. With the bearer credential, a DA worker reads the private JSON object at `GET /prover/batches/{BatchID}/published-opening` once per Batch. Check `ParentPublishedAnchorRoot` and `Proof` against the first parent’s ConsensusRoot. A signature worker reads `GET /prover/batches/{BatchID}/heights/{H}/{part}`. The three SSZ parts are `replay`, `signature` and `signer-keys`. HTTP byte ranges support resumption. Verify the signature sidecar's RecordHash against the complete canonical replay bytes, and authenticate the two role openings against the historical parent state. The [external prover interface](../../prover/tasks.go) defines the logical task and artifact operations; the Prepared HTTP service currently exposes frozen input reads.

### Releasing completed Prepared witnesses

Use the original Prepared archive and the node directory that holds the CL signature-pruning checkpoint. Stop processes holding either database before offline maintenance. Use the approved settlement route for the task and a JSON array of the two configured recovery mounts, each containing `FailureDomain` and `Root`. Relative roots resolve against the array file's directory.

An independent proof or evidence custodian registers its pin before relying on the Prepared copy. Use a distinct 32-byte owner ID per duty. Remove the pin after the duty closes or its durable handoff is verified.

```sh
metis-da inputs pin --archive "$ARCHIVE" "$BATCH_ID" "$OWNER_ID"
metis-da inputs unpin --archive "$ARCHIVE" "$BATCH_ID" "$OWNER_ID"
```

When the selected target's proof and evidence duties for this Batch are complete, run:

```sh
metis-da inputs release "$BATCH_ID" --network "$SOURCE" --archive "$ARCHIVE" --datadir "$DATADIR" \
  --route "$ROUTE" --recovery-archives "$MOUNTS" --history.signatures 1024
```

The command revalidates both archives through the node's durable finalized pruning checkpoint and compares each Prepared replay with installed history. A different finalized Batch partition may cover the same records. Outstanding pins block release. Other settlement targets retain the Batch, and overlapping Batches retain shared signing objects until their last reference closes.

If another target needs the exact BatchID, let it acquire custody before releasing the last target. That final release permanently closes signature access for the ID in this archive. Private signature reads then return HTTP 410. A new target can still prepare a different BatchID from an available signed source. Replay inputs, signer public keys, manifests and Blobs remain available.


The Publisher archives the Manifest and all original Blobs to the configured S3 bucket before broadcasting. Each transaction publishes one whole group. Expect `publishDA` for registration. After finalized registration or a successful lower-nonce full call by this sender, expect `publishDACompact` with the metadata commitment and packed total and group index. Both carry the group proof. Preserve the complete Prepared archive and sender journal. A short transaction alone cannot reconstruct the Manifest. Read `publishedBitmap(BatchID)` at the canonical L1 head to find missing positions. A canonical successful receipt and its Blob hashes locate the carrier even if a different Publisher supplied that group. On reorganization, recover the lowest outstanding nonce first. If a single-group request retry reports a lower pending nonce, resume that original request within its approved scope before retrying the single-group request. A pending full call may restore registration itself. For `lastError=waiting_for_registration`, inspect `task.BatchID`, `Target`, `Nonce` and `RegistrationMissingSince`. Use a different authorized account to restore a full publication of that exact Batch, then allow the original sender to reconcile. Review repeated groups under the duplicate-spend procedure. Keep monitoring fees until all exposed versions retire. Never delete a journal or switch methods at a frozen nonce.

Deploy this development definition on fresh state with matching contracts, tools, nodes and proof artifacts. Existing V1 IDs and their bitmaps cannot be reused. Reconcile outstanding old signatures on their original deployment. A network retaining legacy history requires a separately approved activation and replay plan.

On restart, `builder run` checks the configured Metis network against the archive before opening the listener. It selects frozen tasks for the authenticated settlement target. If the target changes, a pending collection can continue with its original settings when the installed parent and requested range still fit. Otherwise the Builder seals the old target’s durable prefix before collecting for the new target. During a source or route outage it keeps serving frozen batches. A timed Batch with at least one Record seals at its original deadline. An untimed online Batch waits for additional Records across retries and restarts. An empty batch waits for its first record. Before continuing a new batch, the Builder checks the Accepted parent against the installed source again. A conflicting record or route identity stops collection.

## Run DA in Docker

This example uses [the default collection settings](#start-the-builder). Add `--max-collect-duration` with a positive duration to bound the wait. Set `METIS_IMAGE_TAG` to the published tag, and set `SOURCE` and `ROUTE` to the absolute paths of the approved network directory and Settlement route file. To follow a [node container](full-and-archive.md#run-a-node-in-docker), share its network namespace so the Builder can reach the loopback admin API. Set `NODE_ADMIN` to the node's loopback admin URL as seen inside that namespace.

```sh
image="ghcr.io/metisl2/metis/metis-da:$METIS_IMAGE_TAG"
docker pull "$image"
docker volume create metis-da-data
docker run -d --name metis-da --network container:metis-node --stop-timeout 20 \
  --mount type=volume,src=metis-da-data,dst=/data \
  --mount "type=bind,src=$SOURCE,dst=/network,readonly" \
  --mount "type=bind,src=$ROUTE,dst=/route.json,readonly" "$image" \
  builder run --node "$NODE_ADMIN" --route /route.json --network /network --archive /data/prepared
```

The Builder and Publisher read settlement at the canonical execution hash selected by the configured Ethereum CL/EL pair.

For the Publisher, use `--network container:metis-node` and set `Route` to `/route.json`, `Network` to `/network` and `Prepared` to `http://127.0.0.1:8080` in the mounted account configuration. Set `ArchiveConfig` to the mounted S3 configuration path. Mount configuration, permission and local signing files read-only. Keep the journal on a persistent volume. After initialization, use `publisher publish "$BATCH_ID" --group 0 --config /config/publisher.json --permission /config/publication-permit.json` as the container command.

Use the `metis-node` image for offline recovery. Run the Accepted evidence utility from the development workspace with `node tools/da/accepted.mjs`. Pass the mounted S3 configuration to Replay with `--archive-config`. Use container paths for all mounted inputs and output directories. [Local image builds](../development.md#docker-images)

## Settlement observation

Set `L1References` to the two CL/EL reference pairs and `History.SettlementRoute` to the approved deployment route. Provide `History.FinalityEvidence` for Accepted-finalized evidence collection. `metis_getSettlementHeads` exposes the common Ethereum Safe L1 block hash, the locally matched `SafeID` and `FinalizedID`, and their EVM tag mappings. A Safe reorganization can withdraw the tag before the next confirmed observation. The node reads its own L1 references and uses the same installed CL/EL history for both tags.

### Check finalized publication progress

With references and the route configured, the node automatically tracks publication without a Prover, evidence directory, archive, or Blob downloads. The route must include the proxy deployment block. The ELs need historical logs and `eth_getProof` at recent authenticated finalized roots. Set `L2_RPC` to the HTTP RPC endpoint.

```sh
curl -fsS "$L2_RPC" -H 'Content-Type: application/json' \
  --data '{"jsonrpc":"2.0","id":1,"method":"metis_getSettlementHeads","params":[]}' |
  jq -e 'if .error then error(.error.message)
         elif (.result | has("daFinalized")) then
           .result | {Local,daFinalized,Accepted,Safe,Finalized,executionTags}
         else error("missing daFinalized") end'
```

A null value means tracking is disabled or there is no confirmed positive prefix. Compare `Local.H` with `daFinalized.H`. An H3 gap holds the endpoint at H2 even after H4–5 are published. Filling the gap can advance it directly to H5. The node can report a higher H at the same E. The result is a lower bound on publication. It says nothing about download availability or successful replay. Continue to use the standard tags for settlement confirmation. See [diagnostics](node-observability.md#finalized-da-publication).

## Replay from the S3 archive

Point the Publisher’s `ArchiveConfig` and Replay’s `--archive-config` at a JSON object for one S3 bucket. Set `Bucket` and `Region`. Supply `Endpoint` for a custom service and `Prefix` for a namespace within the bucket.

```json
{"Bucket":"metis-da","Region":"us-east-1","Prefix":"production"}
```

Before restarting, replace any array configuration with the object for the bucket containing the retained history. Verify access to existing objects under the same prefix. Use the normal AWS credential provider chain. The Publisher needs conditional write and read access. Replay needs read access. [Archive configuration schema](../../spec/da-archive.schema.json)

```sh
metis-da settlement publications collect --network "$SOURCE" --route "$ROUTE" \
  --l1-references "$REFERENCES" --accepted-id "$ACCEPTED_ID" --checkpoint-id "$CHECKPOINT_ID" \
  --registration "$REGISTRATION" --accepted-evidence "$ACCEPTED_EVIDENCE" --l1-evidence "$PUBLICATIONS"
metis-node replay finalized --network "$SOURCE" --route "$ROUTE" --accepted-id "$ACCEPTED_ID" --through "$H" \
  --l1-evidence "$PUBLICATIONS" --history "$HISTORY" --datadir "$DESTINATION" --archive-config "$ARCHIVE_CONFIG"
```

Keep the finalized publication evidence. In the directory passed to
`--history`, supply the native `H.history.json` Witness for every UPDATE,
including CL-only attempts. Codec 1 publishes the Anchor bytes. Safe and
Finalized replay still authenticate the exact parent and Plan
against native History. A verified cached entry can cover a retry. For
a fresh destination or snapshot suffix, supply proof files for each
attempted UPDATE. A missing proof stops replay at that height.

The second command reads the evidence from disk and fetches unsigned Blobs from the configured S3 archive. It restores the finalized commitment state and EL history using the exact Accepted evidence and DA. Replay obtains Genesis keys from the approved Genesis and recovers every NORMAL reveal opening from its Batch dictionary, including business rejections. It verifies each opening against the network, the rules at the original execution time and the registered KeyID before installing the recovered workspace. Original PoP witnesses are unnecessary for this path. Export a snapshot from an Archive with the complete authenticated public-key set. Supply `--snapshot-datadir` to start from a closed snapshot node directory whose specific AcceptedID belongs to the same verified prefix. Use `--resume` to extend an existing offline replay workspace, including one with a signed prefix from `metis-node replay signed --batch`. Finalized replay verifies the overlapping inputs before advancing the DA cursor. A failed invocation leaves the prior complete checkpoint available. Replay persists a safety halt on authenticated conflicts. This includes a different finalized AcceptedID for the same Settlement instance and local checkpoint height, even when the state roots match. A mismatch confined to the saved replay cursor stops the command without halting the node. A recovery gap identifies the height and BatchID. A failed Manifest check on a mounted archive has no Blob index. A failed Blob read includes its zero-based position and source error. A mismatch means the retrieved content failed verification. Start the recovered node with `metis-node run --datadir "$DESTINATION" --network "$SOURCE"`. Query installed unsigned inputs with `metis_getReplayRecord`. `metis_getSignedRecord` requires an original signed record.

For an unsettled Batch, put the Manifest in `manifest.json` and the Blobs in `0.blob`, `1.blob`, and so on in `DIRECTORY`. If available, include the ordered versioned hashes as a JSON array in `blob-hashes.json`. Run `metis-node replay signed --batch DIRECTORY --network SOURCE --datadir DESTINATION --records SIGNED_ARCHIVE --history HISTORY`. Independently retained `H.ssz` files supply the original signatures. The importer matches their unsigned inputs to the carrier, verifies the full native transition and installs the Batch together. Missing signatures return `SIGNATURE_AUTH_PENDING`. For a numbered signed archive with execution Witnesses, run `metis-node replay signed --network SOURCE --datadir DESTINATION --records SIGNED_ARCHIVE --through H`. Set `--history HISTORY` if L1 History Witnesses are kept separately. Use `--resume` explicitly to validate and continue an installed prefix or append another Batch.

## Verify a nonfinal Accepted range

```sh
metis-node replay safe --network "$SOURCE" --route "$ROUTE" --l1-references "$REFERENCES" \
  --accepted-id "$ACCEPTED_ID" --through "$H" --history "$HISTORY" --archive-config "$ARCHIVE_CONFIG"
```

Archive reads are optional for Safe replay. Omit `--archive-config` to read Blobs from the configured Beacon nodes. Finalized replay also accepts `--l1-references "$REFERENCES"` for Beacon recovery when no archive is configured or an archived Blob is unavailable. The archived L1 evidence remains required for finalized replay. Both paths verify the bytes against versioned hashes from the authenticated transactions.

The command verifies the selected acceptance in the common Safe view of the configured CL/EL references and replays its unsigned DA in temporary storage. The independent EL reference supplies the historical state proofs, transactions and receipts. On success, `SafeView`, `TargetAcceptedID` and `ProvisionalHead` identify the verified Ethereum block, acceptance and Metis head at that observation. A reorganization or failed Safe confirmation during replay discards the result. The command removes its temporary state when it finishes. Use finalized replay for a durable node directory.

## Audit a public signature proof

Set `VERIFIER_CONFIG` to a local JSON file containing a nonempty array of approved routes, even for a single verifier. For each route supply an absolute executable path and replace each placeholder with the approved nonzero 32-byte value in `0x` hex. Confirm the executable's SHA-256 independently. The resource limits below are examples. `MaxProofBytes` may be at most 16 MiB.

```json
[
  {
    "Executable": "/opt/metis/bin/verify-signature",
    "ExecutableSHA256": "<approved SHA-256>",
    "NetworkInstanceID": "<approved instance>",
    "ProtocolVersion": 1,
    "SignatureProofVersion": 1,
    "ProgramID": "<approved program>",
    "VerifyingKeyID": "<approved key>",
    "FormatID": "<approved format>",
    "MaxProofBytes": 1048576,
    "MaxConcurrent": 2,
    "TimeoutMillis": 30000
  }
]
```

Both versions are uint32 JSON numbers. This release supports `(1, 1)`. To approve another program, append its complete entry. The combination of network, both versions, program, verifying key and format must be unique. Keep the routes needed to verify historical proofs. An unapproved combination fails verification.

Supply an independently expected 152-byte binary journal and the public SSZ artifact delivered by the prover. To check against installed history, add `--datadir CLOSED_NODE --network APPROVED_GENESIS` together. The command reconstructs the complete range using the approved schedule and the original execution times before invoking the verifier.

```sh
metis-node proof verify "$VERIFIER_CONFIG" "$EXPECTED_JOURNAL" "$PROOF_ARTIFACT"
```

Success prints the ArtifactID after the pinned verifier confirms the proof. The [verification contract](../design/da-settlement/proven-replay.md#external-signature-verifier) defines the configuration, public bytes and response. This audit remains available after a persisted safety halt. It checks the installed range without retaining the proof or clearing the halt. Proof import, offline collection and proof input export remain blocked.

## Serve and synchronize proof-backed history

Set `SignatureVerifier` in the receiving node configuration to the local verifier configuration file. To seed an archive from an externally delivered proof, stop the archive node and retain the verified artifact against its installed range.

```sh
metis-node proof import --datadir "$DATADIR" --network "$NETWORK" \
  "$VERIFIER_CONFIG" "$EXPECTED_JOURNAL" "$PROOF_ARTIFACT"
```

Restart the archive node. Peers can now retrieve its proof, canonical records, public keys and retained witnesses. A node using finalized evidence obtains its checkpoint through its configured Settlement route and L1 verifier. To serve a finalized range before the first online install, use the indexed, 0x-prefixed `BatchCommitment` from `RangeAccepted` as the filename stem under `History.FinalityEvidence`. For the ordered IDs in the event, concatenate the corresponding binary 256-byte `manifest.abi` objects with no length header, separator or outer ABI array. Verify that `<BatchCommitment>.manifest.abi` has `256 × n` bytes and that the computed list commitment matches the record, including when n is one. The installed node retains and serves this entire sequence. Missing witness or key material can come from another connected peer. An unavailable standalone verifier leaves native and independently finalized synchronization available.

## Development replay before acceptance

Run `node tools/da/derive.mjs ROUTE SOURCE DATADIR`. The tool reconstructs the ordered hashes from published transactions and checks the registered Manifest. To cross-check a Prepared index, pass the JSON lines from `metis-da builder build` with optional `--prepared-index FILE` flags. Pass `--records SIGNED_ARCHIVE` when deriving from the current Safe view. For DA-only recovery, use the finalized replay command and the specific Accepted proof. To export proof inputs for a deployed target, run `metis-da inputs export BATCH_ID --route ROUTE --network SOURCE --archive ARCHIVE --datadir DATADIR`.

### Checking a proof delivery

For a public Signature Proof covering one complete finalized Batch, run the read-only joint check from the repository root. Supply the approved signature verifier configuration, its exact 152-byte journal, the public SSZ artifact, and the raw aggregate proof submitted to `L1Settlement.acceptRange`. Use a closed node with the range installed and the authenticated publication archive for that AcceptedID.

```sh
make build-go
node tools/da/check-proof-delivery.mjs build/metis-node build/metis-da \
  "$VERIFIER_CONFIG" "$JOURNAL" "$SIGNATURE_ARTIFACT" "$AGGREGATE_PROOF" \
  "$NETWORK" "$DATADIR" "$ROUTE" "$L1_EVIDENCE" "$ACCEPTED_ID"
```

The check recomputes one signature journal from installed history, invokes the locally pinned verifier, verifies L1 finality and the official publication prefix, matches the signature range to one complete Manifest and compares the aggregate bytes with the direct acceptance transaction.

For a multi-Batch delivery:

1. Authenticate the deployment, final `RangeAccepted` event, ordered BatchIDs, BatchCommitment, transaction and AcceptedID independently. Require one `(BatchID, journal, artifact)` entry per position in that order, with no gaps or duplicates.
2. In list order run the command above for **every** entry. Change only the journal and its signature artifact. Keep the verifier, aggregate, range, finality evidence and AcceptedID fixed. An internal Batch endpoint need not have its own Accepted record.
3. Save each output. Match `batchID` to that index and `batchCommitment`, `acceptedID` and `transactionHash` to the common evidence. Check both versions, ArtifactID, network, heights, parent, last block and AuthList against the approved route, installed journal and corresponding Manifest. Fail the entire delivery on any omission, mismatch, duplicate, reordering or verifier error.
4. Independently verify the aggregate with the approved backend, including each child program, key and schedule binding. Matching submitted bytes establishes only which proof was submitted. Record the [external acceptance results](../design/da-settlement/proof.md#external-acceptance-record) separately.

## Recover a local development submission

Use the original local deployment and the same verified inputs, Blobs and saved `PART.checkpoint.json`. Stop the submitting worker before manual recovery. Run `node tools/da/accept-local.mjs "$WORK" "$PART" next --resume` from the repository root. If a matching range was already included, the `RangeAccepted` event and the successful receipt must identify the same transaction and block. If either block hash is missing or they differ, check the local chain and retry recovery once the RPC view is consistent. The command verifies the historical proof configuration, account 4 as the receipt sender, the exact calldata and the accepted record before rebuilding `PART.accepted.json`. If no matching acceptance exists, the command can pin and submit a new development proof. The independent finalized evidence reader accepts any protocol-authorized Prover.

For a new submission, the driver waits for the `pin` block and one successor. It checks the exact public values and proof against the canonical inclusion block before the Prover sends `acceptRange`. This leaves acceptance observable before finality. If the pin disappears, the driver waits for the same transaction to be included and confirmed again within the original 120-second timeout. A failed canonical check stops submission.

The driver prints both transaction and block hashes at inclusion, before it validates and saves the accepted record. If submission fails, the error includes the hashes available so far. For a reverted transaction, the driver reports `gasUsed` and requests the original block trace from the local Geth container over IPC. Inspect `executionError` and `revertData`, or `traceError` if the trace could not be verified.

## Native registration evidence

These commands target the local Ethereum devnet (chain ID 754157) with the development HistoryRegistry instance and `HistoryVersion` 1 for Gloas from genesis. From the repository root run `make contracts-build`. Set `WORK` to the deployment directory containing the approved network in `source/`, `route.json`, `sources.json` with both CL/EL pairs and the persistent `window/` journal. The [local registrar](l1-deployment.md#local-ethereum-roles) uses Ethereum account 2 and must match `route.registrar`. Keep these inputs private.

Use `node tools/genesis/register-checkpoint.mjs "$WORK" follow` for continuous maintenance. For one-shot collection, stop the worker using that journal first. Set `ACCEPTED_ID` to the exact ID emitted by Settlement. Omitting that argument processes all discovered endpoints and reports incomplete work if a later checkpoint is still needed. Retry with the same journal.

```sh
node tools/genesis/register-checkpoint.mjs "$WORK" consume-accepted "$ACCEPTED_ID"
CP=$(jq -er .checkpoint.id "$WORK/window/accepted-$ACCEPTED_ID.json")
go run ./cmd/metis-da settlement verify-registration --work "$WORK" \
  --checkpoint-id "$CP" --accepted-id "$ACCEPTED_ID"
```

Compare H, E, BlockID, both state roots, execution hash and Outbox with the installed endpoint. Recompute `BatchCommitment` from the ordered IDs and match it and `ProofConfigHash` to the specific `RangeAccepted` event. The command authenticates the Registry proxy and registration, then the historical Settlement proxy, network, instance and all twelve record words. It recomputes the requested AcceptedID with the proof hash stored in that record. A missing or substituted proof hash fails verification even if a newer version is active.

Keep access to a Beacon archive that serves the checkpoint state at its registered slot. A provider may prune the lookup by state root first. On first use, the collector reads `/eth/v2/debug/beacon/states/{slot}` and checks the decoded SSZ state against the registered root before caching `accepted-finality/$CP.checkpoint.ssz`. Keep this file to open additional records after pruning. A missing state needs an archive with the same history. On a root mismatch check the network, checkpoint, rules and provider before retrying.

Retain `accepted-finality/$CP.registration.json`, `$CP.registry.json` and `$ACCEPTED_ID.$CP.evidence.json` together with the approved inputs. These contain the registration preimage, authenticated finalized Ethereum state and proxy proofs, historical SSZ and Settlement openings. Use the same verification command offline. A checkpoint may cover several records. Keep a separate opening for each one. For online backing or solvency checks the collector selects the earliest authenticated execution block covering the record. Preserve `native-backing.json`, `native-backing.openings.json` and `native-backing.receipts.json.gz` together for the [opening checks](bridge-executor.md#verify-bridge-solvency-at-a-historical-checkpoint). Offline checks use the recorded checkpoint so later registrations cannot change the state against which the account proofs open. Re-run collection after interruption and check the registration account nonce and canonical inclusion before retrying a transaction. Preserve conflicting authenticated IDs and stop affected operations.
