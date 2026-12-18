# Replay DA and Settlement

## Building, Publishing, and Recovering

### Prepare the publication inputs

Run from the repository root with `curl` and `jq`. The Builder follows a running node. The Publisher uses a separate terminal and sends an Ethereum transaction for one Blob position.

| Input | Source |
| --- | --- |
| `SOURCE` | The [approved Genesis directory](genesis-and-l1.md#build-fresh-genesis-offline) used by the source node. |
| `NODE_ADMIN` | The [node's loopback URL](full-and-archive.md#check-the-running-node), including `/node/<PeerID>`. |
| `ROUTE` | The approved settlement route JSON file. Check all bindings against the [settlement export](l1-deployment.md#check-the-settlement-export). Use the corresponding `execution` and `beacon` endpoints. Local scenarios produce `route.json`. |
| `ARCHIVES` | Path to the [S3 target array](#replay-from-the-s3-archive). Keep the S3 target configuration separate from the deployment route. The Publisher needs read and conditional write access to every required target. |
| `publisher.json` | [Working account configuration](working-accounts.md#provisioning) for a dedicated, funded sender. Set `Network`, `Route` and `ArchiveConfig` to the paths in `SOURCE`, `ROUTE` and `ARCHIVES`. |
| `publication-permit.json` | Separate spending permission for the approved settlement target, Blob indices and fee limits. |

### Start the Builder

```sh
make contracts-build
go build -o build/metis-da ./cmd/metis-da
build/metis-da builder run --node "$NODE_ADMIN" --route "$ROUTE" --network "$SOURCE" --archive build/prepared
```

Leave this process running. It prints its listener address. The default is `127.0.0.1:8080`. For offline builds, use `metis-da builder build --datadir ... --through ...`, then expose reads through a separate `metis-da archive serve --archive ...` process.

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

### Publish and verify one position

For a new account, verify exclusive control and the absence of untracked pending transactions, then initialize the journal once. Keep the journal across restarts.

```sh
build/metis-da tx init --config publisher.json
```

Stop the resident Publisher before publishing a single position. This example requests index 0. For other assigned positions, use their offsets in `BlobVersionedHashes`.

```sh
build/metis-da publisher publish "$BATCH_ID" --index 0 --config publisher.json --permission publication-permit.json
```

Verify `batchID`, `index` and `carrierTxHash` against the requested position and the canonical Ethereum receipt. Another Publisher can supply the carrier. If `accountPending` is true or the command times out, resume the [resident Publisher](working-accounts.md#normal-operation) with the same journal to track outstanding transactions. Check [settlement heads](#settlement-observation) separately for Safe and Finalized status.

With the writer stopped, inspect a local transaction by its account nonce. For example, for nonce zero run

```sh
build/metis-da tx report --config publisher.json --nonce 0
```

### Read Prepared inputs

`GET /batches/{id}` returns the Manifest and ordered hash index. `GET /batches/{id}/blobs/{index}` returns the raw Blob.

The deployment obtains its source height table with `go run ./cmd/metis-node genesis inspect source-profiles --network "$SOURCE"`. A network with one Profile has one row beginning at H1. A scheduled activation starts a new batch. The Publisher journal retains the ordered hash index and every signed transaction for a BatchID, offset and settlement target.

For external signature workers, pass `--prover-token-file FILE` to `builder run` or `archive serve`. Configure a private bearer token containing at least 32 non-whitespace bytes. Bind the listener to loopback and use authenticated TLS termination or a protected tunnel for remote access. The worker discovers durable batches from `GET /batches`. With the bearer credential it reads `GET /prover/batches/{BatchID}/heights/{H}/{part}`. The three SSZ parts are `replay`, `signature` and `signer-keys`. HTTP byte ranges support resumption. Verify the signature sidecar's RecordHash against the complete canonical replay bytes, and authenticate the two role openings against the historical parent state. The [external prover interface](../../prover/tasks.go) defines the logical task and artifact operations; the Prepared HTTP service currently exposes frozen input reads.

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

The command revalidates both archives through the node's durable finalized pruning checkpoint and compares each Prepared replay with installed history. A different finalized Batch partition may cover the same records. Outstanding pins block release. Other settlement targets retain the Batch, and overlapping Batches retain shared signing objects until their last reference closes. After release, private signature reads return HTTP 410. Replay inputs, signer public keys, manifests and Blobs remain available.


The Publisher archives the Manifest and all original Blobs to every configured S3 target before broadcasting. Each `metis-da publisher publish` invocation requests coverage for one Blob at the specified index. The contract’s `publishDA` entry point also supports contiguous slices. Each signed transaction carries the frozen Manifest, offset and Merkle range proof. Read `publishedBitmap(BatchID)` at the canonical L1 head to find missing positions. A canonical successful receipt and its Blob hashes locate the carrier even if a different Publisher supplied that position in a larger slice. On reorganization, journaled transactions can restore the lost coverage using the same Manifest and proof.

On restart, `builder run` checks the configured Metis network against the archive before opening the listener. It selects frozen tasks for the authenticated settlement target. If the target changes, a pending collection can continue at the original deadline when the installed parent and requested range still fit. Otherwise the Builder seals the old target’s durable prefix before collecting for the new target. During a source or route outage it keeps serving frozen batches. A collecting batch with at least one record seals at its original deadline. An empty batch waits for its first record. Before continuing a new batch, the Builder checks the Accepted parent against the installed source again. A conflicting record or route identity stops collection.

## Run DA in Docker

Set `METIS_IMAGE_TAG` to the published tag, and set `SOURCE` and `ROUTE` to the absolute paths of the approved network directory and Settlement route file. To follow a [node container](full-and-archive.md#run-a-node-in-docker), share its network namespace so the Builder can reach the loopback admin API. Set `NODE_ADMIN` to the node's loopback admin URL as seen inside that namespace.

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

For the Publisher, use `--network container:metis-node` and set `Route` to `/route.json`, `Network` to `/network` and `Prepared` to `http://127.0.0.1:8080` in the mounted account configuration. Set `ArchiveConfig` to the mounted S3 configuration path. Mount configuration, permission and local signing files read-only. Keep the journal on a persistent volume. After initialization, use `publisher publish "$BATCH_ID" --index 0 --config /config/publisher.json --permission /config/publication-permit.json` as the container command.

Use the `metis-node` image for offline recovery. Run the Accepted evidence utility from the development workspace with `node tools/da/accepted.mjs`. Pass the mounted S3 configuration to Replay with `--archive-config`. Use container paths for all mounted inputs and output directories. [Local image builds](../development.md#docker-images)

## Settlement observation

Configure the node with its two L1 reference pairs, the approved settlement route, and the finality evidence directory. `metis_getSettlementHeads` exposes the common Ethereum Safe L1 block hash, the locally matched `SafeID` and `FinalizedID`, and their EVM tag mappings. A Safe reorganization can withdraw the tag before the next confirmed observation. The node reads its own L1 references and uses the same installed CL/EL history for both tags.

## Replay from the S3 archive

Use a JSON array of S3 targets for the Publisher’s `ArchiveConfig` and Replay’s `--archive-config`. Each entry takes `Bucket`, `Region`, and optional `Endpoint` and `Prefix`. Use the normal AWS credential provider chain. The Publisher needs conditional write and read access. Replay needs read access. [Archive configuration schema](../../spec/da-archive.schema.json)

```sh
metis-da settlement publications collect --network "$SOURCE" --route "$ROUTE" \
  --l1-references "$REFERENCES" --accepted-id "$ACCEPTED_ID" --checkpoint-id "$CHECKPOINT_ID" \
  --registration "$REGISTRATION" --accepted-evidence "$ACCEPTED_EVIDENCE" --l1-evidence "$PUBLICATIONS"
metis-node replay finalized --network "$SOURCE" --route "$ROUTE" --accepted-id "$ACCEPTED_ID" --through "$H" \
  --l1-evidence "$PUBLICATIONS" --history "$HISTORY" --datadir "$DESTINATION" --archive-config "$ARCHIVES"
```

Keep the finalized publication evidence and History Witnesses with the published data. The second command reads the evidence from disk and fetches unsigned Blobs from the configured S3 archives. It restores the finalized commitment state and EL history using the exact Accepted evidence and DA. Replay obtains Genesis keys from the approved Genesis and recovers every NORMAL reveal opening from its Batch dictionary, including business rejections. It verifies each opening against the network, source Profile and KeyID before installing the recovered workspace. Original PoP witnesses are unnecessary for this path. Export a snapshot from an Archive with the complete authenticated public-key set. Supply `--snapshot-datadir` to start from a closed snapshot node directory whose specific AcceptedID belongs to the same verified prefix. Use `--resume` to extend an existing offline replay workspace, including one with a signed prefix from `metis-node replay signed --batch`. Finalized replay verifies the overlapping inputs before advancing the DA cursor. A failed invocation leaves the prior complete checkpoint available. An authenticated conflict persists a safety halt. The reported gap identifies the missing or invalid input. Start the recovered node with `metis-node run --datadir "$DESTINATION" --network "$SOURCE"`. Query installed unsigned inputs with `metis_getReplayRecord`. `metis_getSignedRecord` requires an original signed record.

For an unsettled Batch, put the Manifest in `manifest.json` and the Blobs in `0.blob`, `1.blob`, and so on in `DIRECTORY`. If available, include the ordered versioned hashes as a JSON array in `blob-hashes.json`. Run `metis-node replay signed --batch DIRECTORY --network SOURCE --datadir DESTINATION --records SIGNED_ARCHIVE --history HISTORY`. Independently retained `H.ssz` files supply the original signatures. The importer matches their unsigned inputs to the carrier, verifies the full native transition and installs the Batch together. Missing signatures return `SIGNATURE_AUTH_PENDING`. For a numbered signed archive with execution Witnesses, run `metis-node replay signed --network SOURCE --datadir DESTINATION --records SIGNED_ARCHIVE --through H`. Set `--history HISTORY` if L1 History Witnesses are kept separately. Use `--resume` explicitly to validate and continue an installed prefix or append another Batch.

## Verify a nonfinal Accepted range

```sh
metis-node replay safe --network "$SOURCE" --route "$ROUTE" --l1-references "$REFERENCES" \
  --accepted-id "$ACCEPTED_ID" --through "$H" --history "$HISTORY" --archive-config "$ARCHIVES"
```

Archive reads are optional for Safe replay. Omit `--archive-config` to read Blobs from the configured Beacon nodes. Finalized replay also accepts `--l1-references "$REFERENCES"` for Beacon recovery when no archive is configured or an archived Blob is unavailable. The archived L1 evidence remains required for finalized replay. Both paths verify the bytes against versioned hashes from the authenticated transactions.

The command verifies the selected acceptance in the common Safe view of the configured CL/EL references and replays its unsigned DA in temporary storage. The independent EL reference supplies the historical state proofs, transactions and receipts. On success, `SafeView`, `TargetAcceptedID` and `ProvisionalHead` identify the verified Ethereum block, acceptance and Metis head at that observation. A reorganization or failed Safe confirmation during replay discards the result. The command removes its temporary state when it finishes. Use finalized replay for a durable node directory.

## Audit a public signature proof

Use the local approval configuration for the external verifier. Supply the independently expected binary journal and the SSZ artifact delivered by the prover. To compare the journal with locally installed history as well, add `--datadir CLOSED_NODE --network APPROVED_GENESIS`. The command reconstructs the complete range against the installed endpoints and historical profile schedule before invoking the verifier.

```sh
metis-node proof verify "$VERIFIER_CONFIG" "$EXPECTED_JOURNAL" "$PROOF_ARTIFACT"
```

Success prints the ArtifactID after the pinned verifier confirms the proof. The [verification contract](../design/da-settlement/proven-replay.md#external-signature-verifier) defines the configuration, public bytes and response. This audit performs no history installation.

## Serve and synchronize proof-backed history

Set `SignatureVerifier` in the receiving node configuration to the local verifier configuration file. To seed an archive from an externally delivered proof, stop the archive node and retain the verified artifact against its installed range.

```sh
metis-node proof import --datadir "$DATADIR" --network "$NETWORK" \
  "$VERIFIER_CONFIG" "$EXPECTED_JOURNAL" "$PROOF_ARTIFACT"
```

Restart the archive node. Peers can now retrieve its proof, canonical records, public keys and retained witnesses. A node using finalized evidence obtains its checkpoint through its configured Settlement route and L1 verifier. To serve the matching manifest before the first online install, place the 320-byte ABI encoding in `History.FinalityEvidence/<BatchID>.manifest.abi`, using the 0x-prefixed hex BatchID. A node that installs the finalized range retains and serves this manifest. Missing witness or key material can come from another connected peer. An unavailable standalone verifier leaves native and independently finalized synchronization available.

## Development replay before acceptance

Run `node tools/da/derive.mjs ROUTE SOURCE DATADIR`. The tool reconstructs the ordered hashes from published transactions and checks the registered Manifest. To cross-check a Prepared index, pass the JSON lines from `metis-da builder build` with optional `--prepared-index FILE` flags. Pass `--records SIGNED_ARCHIVE` when deriving from the current Safe view. For DA-only recovery, use the finalized replay command and the specific Accepted proof. To export proof inputs for a deployed target, run `metis-da inputs export BATCH_ID --route ROUTE --network SOURCE --archive ARCHIVE --datadir DATADIR`.

### Checking a proof delivery

For a public Signature Proof covering one complete finalized Batch, run the read-only joint check from the repository root. Supply the approved signature verifier configuration, its exact 208-byte journal, the public SSZ artifact, and the raw aggregate proof submitted to `L1Settlement.acceptRange`. Use a closed node with the range installed and the authenticated publication archive for that AcceptedID.

```sh
make build-go
node tools/da/check-proof-delivery.mjs build/metis-node build/metis-da \
  "$VERIFIER_CONFIG" "$JOURNAL" "$SIGNATURE_ARTIFACT" "$AGGREGATE_PROOF" \
  "$NETWORK" "$DATADIR" "$ROUTE" "$L1_EVIDENCE" "$ACCEPTED_ID"
```

The check recomputes the signature journal from installed history, invokes the locally pinned verifier, verifies L1 finality and the official publication prefix, matches the signature range to the published Manifest and compares the aggregate bytes with the direct acceptance transaction. Its output includes the public ArtifactID, BatchID, AcceptedID and transaction hash. Use an approved production route and verifier for release evidence. The recursive child-program and VK negative fixtures belong to the external Guest delivery.

## Native registration evidence

These commands target the local Ethereum devnet (chain ID 754157) with the development HistoryRegistry instance and Fulu/Gloas history profile. From the repository root run `make contracts-build`. Set `WORK` to the deployment directory containing the approved network in `source/`, `route.json`, `sources.json` with both CL/EL pairs, the funded registrar's `registrar.key` and the persistent `window/` journal. The account must match `route.registrar`. Keep these inputs private.

Use `node tools/genesis/register-checkpoint.mjs "$WORK" follow` for continuous maintenance. For one-shot collection, stop the worker using that journal first. Set `ACCEPTED_ID` to the exact ID emitted by Settlement. Omitting that argument processes all discovered endpoints and reports incomplete work if a later checkpoint is still needed. Retry with the same journal.

```sh
node tools/genesis/register-checkpoint.mjs "$WORK" consume-accepted "$ACCEPTED_ID"
CP=$(jq -er .checkpoint.id "$WORK/window/accepted-$ACCEPTED_ID.json")
go run ./cmd/metis-da settlement verify-registration --work "$WORK" \
  --checkpoint-id "$CP" --accepted-id "$ACCEPTED_ID"
```

Compare H, E, BlockID, both state roots, execution hash and Outbox with the installed endpoint. Retain `accepted-finality/$CP.registration.json`, `$CP.registry.json` and `$ACCEPTED_ID.$CP.evidence.json` together with the approved inputs. These contain the registration preimage, authenticated finalized Ethereum state and proxy proofs, historical SSZ and Settlement openings. Use the same verification command offline. A checkpoint may cover several records. Keep a separate opening for each one. For online backing or solvency checks the collector selects the earliest authenticated execution block covering the record. Preserve `native-backing.json` alongside `native-backing.openings.json`. Offline checks use the recorded checkpoint so later registrations cannot change the state against which the account proofs open. Re-run collection after interruption and check the registration account nonce and canonical inclusion before retrying a transaction. Preserve conflicting authenticated IDs and stop affected operations.
