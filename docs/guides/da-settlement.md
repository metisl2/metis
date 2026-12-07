# Replay DA and Settlement

## Building, Publishing, and Recovering

Build the tools, then run the Builder against the administrative API of a running node to read joint commits. A Publisher in a separate process can claim a particular Batch and index. The variables identify the node admin endpoint, deployment route, approved Genesis directory, Prepared service, EL, Settlement address, and publication key file.

```sh
go build -o build/metis-da ./cmd/metis-da
build/metis-da follow --node "$NODE_ADMIN" --route "$ROUTE" --network "$SOURCE" --archive build/prepared
build/metis-da publish "$BATCH_ID" --index 0 --prepared "$PREPARED" --el "$EL" --contract "$SETTLEMENT" --key "$KEY_FILE" --journal build/publications
node tools/da/derive.mjs "$ROUTE" "$SOURCE" build/recovered
```

After the publication process exits, run `build/metis-da publication-status "$BATCH_ID" --journal build/publications --network "$ETH_GENESIS_HASH" --contract "$SETTLEMENT"` to read the broadcast and receipt history offline by publisher and index. `LastCheckedAt` records the most recent check.

`GET /batches?after=0` lists frozen jobs. `GET /batches/{id}` and `GET /batches/{id}/blobs/{index}` return the Manifest and ordered Blob data. For offline builds, use `prepare --datadir ... --through ...`, then expose reads through a separate `serve --archive ...` process. The recovery route contains `execution`, `beacon`, `address`, `genesisHash`, `settlementProfile`, and `fromBlock`. Configure `archives` to retrieve missing Blobs. The offline recovery command also accepts an optional authenticated history directory.

The deployment obtains its source height table with `go run ./cmd/metis-node genesis source-profiles --network "$SOURCE"`. A network with one Profile has one row beginning at H1. A scheduled activation starts a new batch. The Publisher journal retains every signed transaction for a BatchID and offset. Rerun the same publication command after an uncertain response. The Publisher checks the canonical receipts and matching registry events before deciding whether to replay, replace or allocate another nonce.

On restart, `follow` checks the configured network and settlement instance against the archive before opening the listener. During a source or route outage it keeps serving frozen batches. A collecting batch with at least one record seals at its original deadline. An empty batch waits for its first record. Before continuing a new batch, the Builder checks the Accepted parent against the installed source again. A conflicting record or route identity stops collection.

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
  follow --node "$NODE_ADMIN" --route /route.json --network /network --archive /data/prepared
```

Run a Publisher with `publish` as its container command. With the Builder configuration above, use `--network container:metis-node` and pass `--prepared http://127.0.0.1:8080` to `publish`. Mount the publication key read-only and put the journal on a persistent volume. For offline recovery or Accepted evidence requests, use `--entrypoint node` and pass `tools/da/derive.mjs` or `tools/da/accepted.mjs` and its arguments after the image name. Use container paths for all mounted inputs and output directories. [Local image builds](../development.md#docker-images)

## Settlement Observation and Strict DA Safe

Supply the approved settlement route and the two CL/EL references when starting the Full or Archive node. Continue to use the node's normal P2P configuration.

```sh
build/metis-node run --dir data/full --network "$SOURCE" --listen "$LISTEN" --seed "$SEED" \
  --l1-references "$L1_SOURCES" --history.settlement-route "$ROUTE" \
  --history.finality-evidence "$EVIDENCE_DIR"
```

For an existing node, set `L1References`, `History.SettlementRoute`, and `History.FinalityEvidence` in its saved `network.json`. Use the two-pair references produced by `tools/l1/up.sh` for a devnet. The route contains the deployment's `genesisHash`, `network`, `instance`, `settlementProfile`, `address`, `proxyCodeHash`, `implementation`, `implementationCodeHash`, `registry`, `registryCodeHash`, Outbox schedule, and decimal-string `fromBlock`. Optional `archives` list base URLs serving `/batches/{id}/blobs/{index}`. The live node uses the configured L1 pairs for Ethereum data. Keep execution logs available from the DA scan cursor and retain the primary EL transactions and receipts referenced by unresolved batches, including older references kept across window expiry. Enable historical state proofs at finalized views. The route's `execution` and `beacon` endpoints are used by the standalone DA and proof tools.

Use `node tools/da/accepted.mjs` to obtain the accepted-record evidence. Put the original `<checkpoint>.registration.json` and `<acceptedID>.<checkpoint>.evidence.json` files in the evidence directory. New Finalized records require the registration to be present under the synchronizer's authenticated finalized L1 state root. Previously verified finality survives restart and an evidence directory outage. Run `derive.mjs` with its own data directory for independent offline recovery. [Settlement Design](../design/da-settlement/finality.md#13-node-synchronization-safe-head-and-finalitytracker) / [Acceptance Evidence](../plans/m5.md#embedded-settlement-synchronization)

With an empty DA index, the scanner starts at the latest verified L1 finalized execution block, bounded below by the settlement deployment block. On restart it resumes from the durable cursor in `l1-settlement`. A directory with no DA cursor uses the same start rule as an empty index. The default rolling window is 14 days and uses the same `L1HistoryRetention` setting on signing nodes. Expired finalized windows are collected. The verified continuous DA prefix and any unfinalized windows needed for rollback survive. Raw Blob bytes are fetched on demand. A node started after older publications may report an Accepted or Finalized record while Strict DA Safe remains at H0 because that earlier DA coverage is missing.

Call `metis_getSettlementHeads` on the Full node's RPC. Applications read the `number` and `hash` in `executionTags.safe` and `executionTags.finalized` and can compare them with the corresponding `eth_getBlockByNumber` tags. Operators read `officialDARecovery.height`, the highest contiguous recovered consensus height H, and `next`. If `next` identifies H1–H2 with `reason=dataUnavailable` and `blobIndex=0`, retrieve the first Blob from the archive using the returned BatchID. For `publicationIncomplete`, check the official publications within that Safe view. For `validationFailed`, check the original copies and Replay inputs. A response with only the next height means the synchronizer has yet to identify the blocking Batch. A batch identity without a reason indicates that its carrier and Replay data are available and the node is waiting for matching installed history. After recovery, query the same API to see the advanced cursor and new next height.

The controlled Fulu runs cover real Blob publication, recovery against a separate CL/EL pair, continuous settlement from Fulu to Gloas, and rollback on reorg. [M5 Acceptance Evidence](../plans/m5.md#acceptance-evidence)
