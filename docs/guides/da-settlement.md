# Replay DA and Settlement

## Building, Publishing, and Recovering

Build the tools, then run the Builder against the administrative API of a running node to read joint commits. A Publisher in a separate process can claim a particular Batch and index. The variables identify the node admin endpoint, deployment route, approved Genesis directory, Prepared service and publication key file.

```sh
go build -o build/metis-submitter ./cmd/metis-submitter
build/metis-submitter follow --node "$NODE_ADMIN" --route "$ROUTE" --network "$SOURCE" --archive build/prepared
build/metis-submitter publish "$BATCH_ID" --index 0 --prepared "$PREPARED" --route "$ROUTE" --network "$SOURCE" --key "$KEY_FILE" --journal build/publications --archive-config "$ARCHIVES"
```

After the publication process exits, run `build/metis-submitter publication-status "$BATCH_ID" --journal build/publications --network "$ETH_GENESIS_HASH" --contract "$SETTLEMENT"` to read broadcast and receipt history offline by target, publisher and index. `LastCheckedAt` records the most recent check.

`GET /batches?after=0` lists frozen jobs. `GET /batches/{id}` and `GET /batches/{id}/blobs/{index}` return the Manifest with a separate ordered hash index and the raw Blob at each index. For offline builds, use `prepare --datadir ... --through ...`, then expose reads through a separate `serve --archive ...` process. The recovery route contains `execution`, `beacon`, `address`, `genesisHash`, `settlementProfile`, and `fromBlock`. Keep the S3 target configuration separate from the deployment route.

The deployment obtains its source height table with `go run ./cmd/metis-node genesis source-profiles --network "$SOURCE"`. A network with one Profile has one row beginning at H1. A scheduled activation starts a new batch. The Publisher journal retains the ordered hash index and every signed transaction for a BatchID, offset and settlement target. Rerun the same publication command after an uncertain response. The Publisher checks the canonical receipts and matching registry events before deciding whether to replay, replace or allocate another nonce.

The Publisher archives the Manifest and all original Blobs to every configured S3 target before broadcasting. Each `metis-submitter publish` invocation sends one Blob at the requested index. The contract’s `publishDA` entry point also supports contiguous slices. Each signed transaction carries the frozen Manifest, offset and Merkle range proof. Read `publishedBitmap(BatchID)` at the canonical L1 head to find missing positions. A canonical successful receipt and its Blob hashes locate the carrier even if a different Publisher supplied that position in a larger slice. On reorganization, journaled transactions can restore the lost coverage using the same Manifest and proof.

On restart, `follow` checks the configured Metis network against the archive before opening the listener. It selects frozen tasks for the authenticated settlement target. If the target changes, a pending collection can continue at the original deadline when the installed parent and requested range still fit. Otherwise the Builder seals the old target’s durable prefix before collecting for the new target. During a source or route outage it keeps serving frozen batches. A collecting batch with at least one record seals at its original deadline. An empty batch waits for its first record. Before continuing a new batch, the Builder checks the Accepted parent against the installed source again. A conflicting record or route identity stops collection.

## Run DA in Docker

Set `METIS_IMAGE_TAG` to the published tag, and set `SOURCE` and `ROUTE` to the absolute paths of the approved network directory and Settlement route file. To follow a [node container](full-and-archive.md#run-a-node-in-docker), share its network namespace so the Builder can reach the loopback admin API. Set `NODE_ADMIN` to the node's loopback admin URL as seen inside that namespace.

```sh
image="ghcr.io/metisl2/metis/metis-submitter:$METIS_IMAGE_TAG"
docker pull "$image"
docker volume create metis-submitter-data
docker run -d --name metis-submitter --network container:metis-node --stop-timeout 20 \
  --mount type=volume,src=metis-submitter-data,dst=/data \
  --mount "type=bind,src=$SOURCE,dst=/network,readonly" \
  --mount "type=bind,src=$ROUTE,dst=/route.json,readonly" "$image" \
  follow --node "$NODE_ADMIN" --route /route.json --network /network --archive /data/prepared
```

The image runs the Go Submitter directly. The Builder and Publisher read settlement at the canonical execution hash selected by the configured Ethereum CL/EL pair.

Run a Publisher with `publish` as its container command. With the Builder configuration above, use `--network container:metis-node` and pass `--route /route.json --network /network --prepared http://127.0.0.1:8080` to `publish`. Mount the publication key read-only and put the journal on a persistent volume. Use the `metis-replay` image for offline recovery. Run the Accepted evidence utility from the development workspace with `node tools/da/accepted.mjs`. Mount the S3 configuration and pass `--archive-config` to the Submitter and Replay. Use container paths for all mounted inputs and output directories. [Local image builds](../development.md#docker-images)

## Settlement observation

Configure the node with its two L1 reference pairs, the approved settlement route, and the finality evidence directory. `metis_getSettlementHeads` exposes the common Ethereum Safe L1 block hash, the locally matched `SafeID` and `FinalizedID`, and their EVM tag mappings. A Safe reorganization can withdraw the tag before the next confirmed observation. The node reads its own L1 references and uses the same installed CL/EL history for both tags.

## Replay from the S3 archive

Supply `--archive-config` as a JSON array of S3 targets. Each entry takes `Bucket`, `Region`, and optional `Endpoint` and `Prefix`. Use the normal AWS credential provider chain. The Submitter needs conditional write and read access. Replay needs read access. [Archive configuration schema](../../spec/da-archive.schema.json)

```sh
metis-replay l1-history collect-publications --network "$SOURCE" --route "$ROUTE" \
  --references "$REFERENCES" --accepted-id "$ACCEPTED_ID" --checkpoint-id "$CHECKPOINT_ID" \
  --registration "$REGISTRATION" --accepted-evidence "$ACCEPTED_EVIDENCE" --l1-evidence "$PUBLICATIONS"
metis-replay da --network "$SOURCE" --route "$ROUTE" --accepted-id "$ACCEPTED_ID" --through "$H" \
  --l1-evidence "$PUBLICATIONS" --history "$HISTORY" --datadir "$DESTINATION" --archive-config "$ARCHIVES"
```

Keep the finalized publication evidence and History Witnesses with the published data. The second command reads the evidence from disk and fetches unsigned Blobs from the configured S3 archives. It restores the finalized commitment state and EL history using the exact Accepted evidence and DA. The replay needs neither original PoP witnesses nor signer public keys. After restart, obtain any missing active public keys from the configured replicas before the node can participate in live consensus. Export a snapshot from an Archive with the complete authenticated public-key set. Supply `--snapshot-datadir` to start from a closed snapshot node directory whose specific AcceptedID belongs to the same verified prefix. Use `--resume` to extend an existing offline replay workspace, including one with a signed prefix from `metis-replay import`. Finalized replay verifies the overlapping inputs before advancing the DA cursor. A failed invocation leaves the prior complete checkpoint available. An authenticated conflict persists a safety halt. The reported gap identifies the missing or invalid input. Start the recovered node with `metis-node run --dir "$DESTINATION" --network "$SOURCE"`. Query installed unsigned inputs with `metis_getReplayRecord`. `metis_getSignedRecord` requires an original signed record.

For an unsettled Batch, provide the retrieved `manifest.json` and numbered `N.blob` files in `DIRECTORY`. Run `metis-replay import DIRECTORY --network SOURCE --datadir DESTINATION --records SIGNED_ARCHIVE --history HISTORY`. Independently retained `H.ssz` files supply the original signatures. The importer matches their unsigned inputs to the carrier, verifies the full native transition and installs the Batch together. Missing signatures return `SIGNATURE_AUTH_PENDING`. Use `metis-replay files` to recheck a numbered signed archive with its execution and history witnesses.

## Verify a nonfinal Accepted range

```sh
metis-replay da-safe --network "$SOURCE" --route "$ROUTE" --references "$REFERENCES" \
  --accepted-id "$ACCEPTED_ID" --through "$H" --history "$HISTORY" --archive-config "$ARCHIVES"
```

Archive reads are optional for Safe replay. Omit `--archive-config` to read Blobs from the configured Beacon nodes. Finalized replay also accepts `--references "$REFERENCES"` for Beacon recovery when no archive is configured or an archived Blob is unavailable. The archived L1 evidence remains required for finalized replay. Both paths verify the bytes against versioned hashes from the authenticated transactions.

The command verifies the selected acceptance in the common Safe view of the configured CL/EL references and replays its unsigned DA in temporary storage. The independent EL reference supplies the historical state proofs, transactions and receipts. On success, `SafeView`, `TargetAcceptedID` and `ProvisionalHead` identify the verified Ethereum block, acceptance and Metis head at that observation. A reorganization or failed Safe confirmation during replay discards the result. The command removes its temporary state when it finishes. Use finalized replay for a durable node directory.

## Development replay before acceptance

Run `node tools/da/derive.mjs ROUTE SOURCE DATADIR`. The tool reconstructs the ordered hashes from published transactions and checks the registered Manifest. To cross-check a Prepared index, pass the JSON lines from `metis-submitter prepare` with optional `--prepared-index FILE` flags. Pass `--records SIGNED_ARCHIVE` when deriving from the current Safe view. For DA-only recovery, use the finalized replay command and the specific Accepted proof. To export proof inputs for a deployed target, run `metis-submitter range-input BATCH_ID --route ROUTE --network SOURCE --archive ARCHIVE --datadir DATADIR`.
