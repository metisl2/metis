# DA and Executor working accounts

Use a dedicated funded EOA for each service. The operator controls the host, configuration, permission files and trusted RPC endpoints. Bind Ethereum to the approved settlement route and Metis to the verified Common Head. A local Pebble lock covers one directory. Copies on other hosts or under other roots require operational isolation.

## Provisioning

Use the [Executor fields](../../cmd/metis-executor/transactions.md) or [publisher configuration](../../internal/dapublisher/account.go). For a combined proof and execution service, set `Execution.Config` to the account file. Keep spending permission separate. Use JSON numbers for wei and gas, hexadecimal addresses and hashes, and RFC 3339 expiration times.

- Configure `Domain` with `Genesis`, `GenesisHeight`, `ChainID`, `Sender` and `AllowReorg`. Use height zero and reorg support for Ethereum. Use the installed Metis genesis height and disable reorg support for Metis. `FirstNonce` can assert a nonzero starting nonce. Initialization records the verified value.
- Set `JournalRoot`, `RPC`, `DailyBudgetWei`, `MinBalanceWei`, `BalanceWarningWei`, `StatusFile` and optionally a loopback `MetricsListen`. Use distinct paths for each service. Provide either `KeystoreFile` with `PasswordFile` or an immutable `KMSKeyARN`. Restrict access to keys, journals and configuration.
- The publisher also needs `Network` (installed source), `Route`, `ArchiveConfig`, `TaskDirectory` and a `Prepared` base URL for new tasks. Its permission binds `Authorization`, `Expires`, the approved settlement `Target`, inclusive `FirstIndex` and `LastIndex`, `GasLimit`, `FeeCapWei`, `TipCapWei`, `BlobFeeCapWei`, `MaxNetworkFeeWei` and `CumulativeBudgetWei`. See the [development fixture](../../tools/da/deploy-local.mjs) for concrete inputs.
- Explicitly enable `AllowRebroadcast` and `AllowAutoReplace` as required. Keep `AllowDuplicateSpend` disabled unless approving a manual DA action on an exposed position. Omitting the permission on a resident worker allows observation only.

Initialize once on an empty account directory after verifying exclusive control and the absence of untracked pending transactions. Initialization compares the canonical and pending nonces. During recovery, `unattributed_pending` pauses sending until the pool and the journal agree. Verify each pending transaction against a journaled broadcast hash. Only canonical receipts advance the cursor. An RPC node cannot rule out privately held signed transactions. Retain the complete journal across restarts. If an existing account loses its journal, stop spending and recover its authoritative copy.

```sh
metis-da tx init --config publisher.json
metis-executor tx init --config operator.json
```

## Normal operation

Run each worker separately. Enqueue only requested positions. Duplicate submissions of the same task are idempotent. Use a dedicated incoming directory. Enqueue confirms a directory write. Check the latest receipt in `task.Intake` for the batch and index. A waiting entry stays queued, an accepted entry is tracked in the journal, and a rejected entry is renamed with a `.rejected` suffix. Inspect rejected entries before resubmitting.

```sh
metis-da publisher run --config publisher.json --permission publication-permit.json
metis-da publisher enqueue "$BATCH_ID" --index 0 --config publisher.json
metis-executor run --config operator.json --permission execute.json
metis-da tx status --status-file publisher.status.json
metis-executor tx status --status-file executor.status.json
```

For a single position stop the resident publisher first. A timeout can leave a pending position. Resume from the same journal with the resident worker.

```sh
metis-da publisher publish "$BATCH_ID" --index 0 --config publisher.json --permission publication-permit.json
```

Recovery settings use duration strings under `Recovery`. Defaults are shown below. A configured bump can raise the pool floor. Zero automatic replacements or replays disables that action. Polling continues after limits are reached. Each recorded attempt can issue at most one KMS Sign request. A timeout can leave an outstanding signature. Keep the reservation and let the coordinator recheck the same request and permission before retrying.

| Setting | Executor | DA |
| --- | --- | --- |
| PollInterval | 5s | 12s |
| BalanceInterval | 30s | 30s |
| RPCTimeout | 10s | 10s |
| StaleAfter | 60s | 180s |
| BumpCooldown | 30s | 60s |
| PriceBumpPercent | 10 | 100 |
| MaxAutoReplacements | 3 | 2 |
| MaxRebroadcasts | 3 | 3 |
| MaxSignAttempts | 2 | 2 |

For an accepted transaction missing from the pool, the worker can replay the signed bytes after backoff. Once the transaction is stale and the bump cooldown has elapsed, an authorized automatic replacement with attempts remaining takes priority. This lets Executor refresh an expired proof even if simulation rejects the original bytes before broadcast.

Check snapshot age, last successful reconciliation and balance timestamps independently. Scrape `/metrics` and install the [alert rules](../monitoring/worker-alerts.yml). Monetary metrics use native units. For an exact balance use the wei strings in the snapshot. Allow for the maximum liability at each unresolved nonce, including prior signed versions. A payment to the account helps only after a fresh balance check.

`WorkerBudgetBlocked` reports a spending refusal even when the remaining daily budget is positive. Check `lastError` for `budget`, `daily_budget`, `authorization_budget` or `balance`. Executor keeps scanning other eligible messages. A successful submission clears the refusal for that cycle.

## Offline operations and takeover

Stop the writer and preserve the journal before using these examples. Reports use local records. Previews read current chain state. Use the current version hash or original intent from the report. Resolve any missing evidence before applying. Application rechecks current conditions. Repeating an operation ID checks its binding and returns the stored outcome or a pending state without repeating its effects. Inspect the journal after an interrupted operation.

```sh
metis-executor tx report --config operator.json --nonce 7
metis-executor tx replace --config operator.json --nonce 7 --expected-hash "$TX_HASH" --permission execute.json
metis-executor tx replace --config operator.json --nonce 7 --expected-hash "$TX_HASH" --permission execute.json --apply --operation-id "$OP_ID"
metis-executor tx cancel --config operator.json --nonce 7 --intent "$INTENT_ID" --permission cancel.json
metis-da tx rebroadcast --config publisher.json --nonce 7 --expected-hash "$TX_HASH" --permission publication-permit.json
metis-da tx reconcile --config publisher.json --nonce 7
```

If a manual replacement loses its signing response, the last version in `tx report` has signing attempts and a zero transaction hash. Preview `tx replace` again with the immediately preceding signed hash and the original spending authorization. Apply with a **fresh operation ID**. The worker retries the frozen request with the same key, fees and digest within `MaxSignAttempts`. After a signature returns, target the new hash. A rebroadcast cannot authorize a signing retry.

Only Executor accepts cancellation. Authorize it independently. An older transaction can still win. Reconciliation requires no key or spending permission. To apply a reconciliation supply `--apply --operation-id` with a fresh ID. Unknown occupancy requires the consuming transaction, canonical receipt, actual fees and business observations. Keep the account paused if any evidence is unavailable.

If an external transaction consumed a Publisher nonce, reconcile it first. For a position still missing on chain, issue a new publication authorization ID and run the publisher against the same journal. It checks coverage again before submitting at the next available nonce.

### Retire an unexposed DA publication

A successful single publication reports `batchID`, `index`, `carrierTxHash` and `accountPending`. External coverage can leave local liabilities outstanding. Continue monitoring the account when `accountPending` is true.

Use retirement only after another carrier covers the position. Stop the writer, inspect every version with `tx report` and verify that all signed bytes remained in local custody. A missing RPC result alone cannot establish this. If custody is uncertain, keep observing. Exposed versions require separate duplicate-spend approval for manual replay or replacement.

```sh
metis-da tx reconcile --config publisher.json --nonce 7 --retire-unexposed --expected-hash "$TX_HASH"
```

Check the carrier and all hashes in the preview. Adding `--apply --operation-id "$OP_ID"` attests to custody and records the retirement. The command refuses outstanding signature responses, any broadcast or inclusion, account conflicts and higher occupations. It releases the reservation without advancing the cursor. After a reorg, reuse of the same nonce for the same position requires a different signing digest, for example a fresh fee quote.

### Transfer an account

For takeover, stop the old writer, revoke its signing access and isolate its network and storage. Confirm isolation before granting the new host signing access. Transfer the complete stopped journal and associated queues, verify chain identity, compare the last report with canonical receipts and restart in observation mode. If isolation or continuity cannot be established, restrict access to offline reports and snapshots. Resume spending only after reconciliation and renewed authorization. Never edit the cursor or initialize over missing history.
