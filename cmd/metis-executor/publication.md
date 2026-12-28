# Executor Operations and Recovery

`metis-executor run --config service.json --permission run/permission.json` starts proof publication, transaction execution through E→M worker accounts, or both, depending on the configuration. A Proof-only setup requires no on-chain account. The paths below are relative to the repository root. Replace the RPC endpoints, S3 endpoint and bucket name with approved services. S3 uses the standard AWS SDK credential chain. The bucket must support conditional creation and ETag CAS. If you omit `Endpoint`, the SDK uses the AWS regional endpoint unless the environment or shared profile overrides it.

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
    "Store": {
      "Region": "us-east-1",
      "Endpoint": "https://origin.example",
      "Bucket": "outbox"
    }
  },
  "Execution": {
    "Config": "run/operator.json"
  }
}
```

Proof and Execution can run in separate deployments with their own index directories, account configurations, and resource budgets. In a combined deployment, one process schedules and retries the two paths independently. An unknown nonce stops new signing in that execution domain while the other enabled paths continue. Check Genesis and deployed contract artifacts before the first startup. [Worker Account Configuration and Reconciliation](transactions.md)

For recovery, reopen the same Pebble database and its adjacent `.publication` ledger. The ledger records the bucket, effective region and S3 endpoint. A change to `AWS_REGION` or `AWS_ENDPOINT_URL_S3` can change this binding even when the service file is unchanged. If startup reports `publication ledger belongs to a different store`, restore the original settings to resume.

Older development ledgers that recorded an empty endpoint cannot establish which store received the objects. For these ledgers or an intentional change of store, retain the old index, ledger and evidence and use a fresh database to index and publish from verified history.

With `EvidenceWork` configured, point `route.json` at the independent Ethereum CL/EL pair. The proof service reads the canonical Settlement record and installed Metis history each cycle. It publishes live coverage immediately to the configured bucket. A reorg may lower or clear `live.json`. Retain the staging directories, database and all immutable objects.

Run `node tools/genesis/register-checkpoint.mjs run consume-accepted [ACCEPTED_ID]` to collect shared T21 evidence. The permanent queue independently verifies the finalized Registry opening and each historical Accepted record in `run/accepted-finality/`. Only this path may recover an uninstalled endpoint from Archive and advance permanent coverage. Check the bucket for `latest.json` and the history catalogs. Live publication bypasses the collection window.

Remove `EvidenceWork` to consume only externally staged publication jobs. For controlled deployments, run `node tools/bridge/stage-root.mjs WORK RANGE CHECKPOINT STAGE MANIFEST [EPOCH L2_RPC ARCHIVE_RPC]` with `METIS_EXECUTOR_INBOX` set for job handoff. Omit the optional arguments for the current Epoch. For a sealed Epoch, supply its index and an RPC endpoint with the Accepted execution state. The script derives the one approved source instance from the deployment. Retain the stage directory until the job finishes and is backed up. Grant Inbox write access only to trusted producers of authentication materials. [Controlled Publication Entry Point](../../tools/bridge/static-delivery.sh)

If the independently authenticated finalized record is higher than the primary node's CommonHead, `ArchiveRPC` must cover the entire intervening history. The service checks the Accepted MPT proof against the settlement deployment specified by Genesis and verifies Beacon finality for the specified HistoryRegistry registration. Starting from the authenticated BlockID, it verifies archived result headers backward to the indexed parent, then installs receipts, execution requests, and Outbox data forward at each height. When a sealed Epoch requires historical MPT, the archive serves the original proof by the Accepted execution block hash.

The service polls the local index, canonical Ethereum head and permanent publication queue independently. Live discovery waits for matching installed history and immediately stages the latest eligible roots. Permanent collection merges candidates for the same Epoch until the first observation's deadline. Full Epochs take priority, including a full current Epoch that has yet to roll over. Use `--work-timeout` to bound each sync, live cycle, evidence job, permanent publication and account round. The default is five minutes.

`--interval` controls each worker's polling interval. `--once` runs one pass in sequence and reports failures. Restart resumes committed blocks and frozen references. The bucket must hold all required Tiles, Envelopes and authentication dependencies before exposure. [Static Object Encoding](../../docs/design/executor/indexing.md#develop-static-object-encoding)

After each worker finishes a pass, read the atomically replaced `StatusFile`, defaulting to `<Database>.status.json`. It reports both cursors from a single database snapshot, disk and WAL sizes, `updatedAt`, the latest successful Metis sync since startup in `lastSuccessfulSync` and unresolved worker errors in `lastError`. The last two fields appear when applicable.

Run `metis-executor status --help` for index cursor and resource queries. To repair a specific historical root, stop the service that uses the database and run `metis-executor publication publish --repair` with the corresponding verified stage, manifest, H, and the same `--region`, `--origin-bucket` and optional `--origin` as `Proof.Store`. The ledger must already contain a completed task for the exact RootRef, manifest and height. A verified backup stage may supply the same bytes. For the first publication omit `--repair`. Invalid inputs rejected before the first write can be corrected. After a possible upload restore the original frozen stage before retrying.

If the catalog update succeeded but the member marker is missing, rerun the same publication without `--repair` or restart the service with the original ledger. The retry restores missing links from their exact digest-verified pages, reconciles the member marker and finishes the pending task without duplicating the root. If the saved page is missing or its digest differs, restore the original ledger or page from backup before retrying.

For completed tasks, use `--repair` as described above. The repair reads each dependency back from the authenticated local index, restores missing objects in the bucket, and leaves both upload cursors and pending publication tasks untouched. If the same key has different contents, it reports a conflict and stops. Retain the original data before recovery. If a coverage cursor or catalog is damaged, stop the service that uses the index and run `metis-executor publication rebuild --config run/service.json`. Keep the ledger, local index, staged files and backups for the same network. Rebuild restores the retained first proofs and live objects, including withdrawn ones. This step never reactivates live pointers or advances permanent coverage. A ledger with only live objects can be repaired. An empty ledger reports that there is nothing to rebuild.

For completed permanent jobs, rebuild rechecks the bucket, restores full and exact Partial cursors and repairs missing catalog pages from their hash-verified bytes in the ledger. If those bytes are unavailable, recover the ledger or the original objects from backup. After interruption only the reverified contiguous prefix counts toward permanent coverage.

Archive repair checks native evidence, the approved historical deployment, exact record bytes and the direct or historical Outbox opening against indexed history. It works independently of current execution availability.

### Recover Live Discovery

After a reorg, an unavailable predecessor can leave `live.json` at JSON `null`. Restore the indexed history and staged files named in `lastError`. Polls that reach the repair step report the affected RootRef alongside later errors in the same pass. If the service cannot establish a canonical view, resolve that error first. On the same branch a restart resumes staged Epochs and retries the outstanding predecessors.

Check the configured S3 origin directly if the bucket lost objects. Keep the ledger and a verified backup of the stage and index.

* **Missing `live.json`**. A 404 with an acknowledged predecessor reports `missing live pointer`. An installed current endpoint can publish normally. To allow predecessor recovery, confirm the previous withdrawal from backup and restore its exact JSON `null` using a conditional create (`If-None-Match: *`, `Cache-Control: no-cache`). If another writer has created the object, leave it in place. Rebuild leaves live pointers untouched.
* **Missing `v1/rootrefs/{rootRef}.bin`**. Stop the service and run `metis-executor publication rebuild --config run/service.json` with the original store and restored local inputs. Check all 192 bytes (six 32-byte words) against the staged object before restarting. A conflicting object blocks recovery. Investigate the discrepancy and recover from a verified backup. Restoring the predecessor checks the RootRef again. Normal polling does not audit unchanged pointers or rescan every Tile and Envelope.

After recovery check that the next live poll replaces the explicit `null` with the verified Manifest or retains a newer publication. A subsequent successful check clears the repair error. Track missing first proof events separately. Check `v1/first-proofs/{digest}.bin` against the Ethereum event and protected cache on the canonical branch. The [object and recovery rules](../../docs/design/executor/indexing.md#6-incremental-releases-object-storage-and-cdn) describe replacement and CAS semantics.

## Build Wallet Transactions from Static Data

Use `node tools/bridge/static-wallet.mjs run/static-wallet.json STATIC_ORIGIN TREE_ID EPOCH NONCE [WIDTH]` for a direct Ethereum call. The client tries permanent and live preferences, same-root alternatives, then other covering roots. To open a specific reference with Go, run `metis-executor proof open --origin STATIC_ORIGIN --source-domain DOMAIN_JSON --ref ROOT_REF --nonce NONCE --network run/source --route run/route.json`. Check Transaction.To, Data and BlockHash, simulate and sign on the selected chain. Omitting both network and route returns membership only.

For several ranges, run `node tools/bridge/static-wallet.mjs run/static-wallet.json STATIC_ORIGIN --ranges run/ranges.json`. The input is an ordered JSON array. Each item contains `tree`, decimal-string `epoch` and `nonce`, optional `width`, and an optional exact historical `rootRef`. The tool keeps the given order, verifies static membership proofs for each range, combines shared authentication dependencies, and prints an unsigned `executeMessages` transaction plan. It rejects overlapping nonces within a source instance. For both single and multi-range plans, verify the destination and calldata, simulate, then sign and broadcast through your wallet.
