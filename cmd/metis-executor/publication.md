# Executor Operations and Recovery

`metis-executor run --config service.json` starts proof publication, transaction execution through E→M worker accounts, or both, depending on the configuration. A Proof-only setup requires no on-chain account. The paths below are relative to the repository root. Replace the RPC endpoints, storage endpoints, and bucket names with approved services. S3 uses the standard AWS SDK credential chain. Both storage endpoints must support conditional creation and ETag CAS.

```json
{
  "Proof": {
    "Database": "run/outbox",
    "StatusFile": "run/outbox.status.json",
    "Inbox": "run/ready",
    "EvidenceWork": "run",
    "Network": "run/source",
    "Contracts": "contracts/out",
    "RPC": "https://node.example",
    "ArchiveRPC": "https://archive.example",
    "CollectSeconds": 30,
    "Stores": {
      "Region": "us-east-1",
      "Endpoints": ["https://origin.example", "https://replica.example"],
      "Buckets": ["outbox", "outbox"]
    }
  },
  "Execution": {
    "Config": "run/operator.json",
    "Permission": "run/permission.json"
  }
}
```

Proof and Execution can run in separate deployments with their own index directories, account configurations, and resource budgets. In a combined deployment, one process schedules and retries the two paths independently. An unknown nonce stops new signing in that execution domain while the other enabled paths continue. Check Genesis and deployed contract artifacts before the first startup. For recovery, reopen the same Pebble database and its adjacent `.publication` ledger. [Worker Account Configuration and Reconciliation](transactions.md)

T21 and the proof provider supply the registration, specific Accepted record, and evidence. Run `node tools/genesis/register-checkpoint.mjs run supply-executor ACCEPTED_ID` in the development workspace to deliver a ready notification to `run/executor-demands`. The Go service verifies the selected Accepted record and Beacon-finalized registration. It reads the indexed root at that height and opens historical Outbox storage at the Accepted execution root when required. It verifies the supplied finality proof and durably stages the objects before submitting the job to the Inbox. Sealed Epoch cursors advance after the job is durable.

Remove `EvidenceWork` to consume only externally staged publication jobs. For controlled deployments, `tools/bridge/stage-root.mjs` can produce the same objects and accept `METIS_EXECUTOR_INBOX` for the job handoff. Retain the stage directory until the job finishes and is backed up. Grant Inbox write access only to trusted producers of authentication materials. [Controlled Publication Entry Point](../../tools/bridge/static-delivery.sh)

If the notified Accepted record is higher than the primary node's CommonHead, `ArchiveRPC` must cover the entire intervening history. The service checks the Accepted MPT proof against the settlement deployment specified by Genesis and verifies Beacon finality for the specified HistoryRegistry registration. Starting from the authenticated BlockID, it verifies archived result headers backward to the indexed parent, then installs receipts, execution requests, and Outbox data forward at each height. When a sealed or closed Epoch requires historical MPT, the archive serves the original proof by the Accepted execution block hash.

The service catches up to installed history before receiving jobs. It coalesces unfrozen candidates for the same Epoch using the deadline from the first observation. Sealed and closed roots take priority. `--work-timeout` limits each sync, evidence notification, root publication, and account round separately. It defaults to five minutes. Sync resumes from the committed block cursor, and frozen jobs reuse their existing references. For a persistent backlog, adjust the timeout to the amount of work per item.

`--interval` controls the scan interval. `--once` exits after one round and can be used for acceptance. After restart, frozen jobs resume using their original references. Publication completes both replicas of the Tiles, Envelopes, and authentication dependencies before exposing RootRef and static discovery. Both the historical root catalog and the evidence catalog for the same root are available through mirrors. [Static Object Encoding](../../docs/design/executor/indexing.md#develop-static-object-encoding)

At the end of each proof service round, the service atomically updates `StatusFile`. By default it sits next to the database at `<Database>.status.json`. Read this JSON directly at runtime. It reports bidirectional cursors from one database snapshot, disk and WAL sizes, the round's end time in `updatedAt`, the latest successful Metis sync since startup in `lastSuccessfulSync`, and the round's error in `lastError`. The last two fields appear when observed.

Run `metis-executor status --help` for index cursor and resource queries. To repair a specific historical root, stop the service that uses the database and run `metis-executor publication publish --repair` with the corresponding verified stage, manifest, H, and the same pair of storage destinations. The repair reads each dependency back from the authenticated local index, fills in the exact dependencies on both replicas, and preserves contiguous cursors for other heights. If the same key has different contents, it reports a conflict and stops. Retain the original data before recovery. If a coverage cursor or catalog is damaged, stop the service that uses the index and run `metis-executor publication rebuild --config run/service.json`. Starting from completed jobs in the dedicated ledger and the retained stage data, it rebuilds full and Partial cursors from the published count, reads data back from both replicas, and restores the catalog. On interruption the ledger retains only the reverified contiguous prefix. The operation can also restore missing content-addressed pages in the original catalog from the other mirror. Restore the ledger, authentication preimages, and replicas from backups for the same network.

Before creating a RootRef, the service uses the same frozen preimage to reverify the specific Accepted record, the registered checkpoint, the current finality/verifier route, and the exact proof. For a historical Epoch it also verifies MPT at the pinned post-state. The service reads `route.json`, `source/`, and `accepted-finality/` from the deployment directory. Use `--work` to specify it for a one-off publication. The job remains queued while RPC is unavailable, the proof has yet to be registered, or the route currently cannot accept a submission. Restore the historical catalog for a published RootRef from verified preimages. If a submission's outcome is unknown, first check the objects and catalogs at both destinations.

## Build Wallet Transactions from Static Data

`node tools/bridge/static-wallet.mjs run/static-wallet.json STATIC_ORIGIN TREE_ID EPOCH NONCE [WIDTH]` finds a published historical root covering the range and returns the destination address, calldata, and value for ordinary Ethereum transactions. The wallet verifies the Ethereum chain, Dispatcher, registration, and authentication route. Follow the output order for first-time Accepted authentication and message execution. With a cached root, only the execution transaction is needed.

For several ranges, run `node tools/bridge/static-wallet.mjs run/static-wallet.json STATIC_ORIGIN --ranges run/ranges.json`. The input is an ordered JSON array. Each item contains `tree`, decimal-string `epoch` and `nonce`, optional `width`, and an optional exact historical `rootRef`. The wallet keeps the given order, verifies static membership proofs for each range, combines shared authentication dependencies, and returns an `executeMessages` transaction. It rejects overlapping nonces within a source instance. The wallet verifies, signs, and broadcasts the transaction.
