# DA and Executor working accounts

Use a dedicated funded EOA for each service. The operator controls the host, configuration, permission files and trusted RPC endpoints. Bind Ethereum to the approved settlement route and Metis to the verified Common Head. A local Pebble lock covers one directory. Copies on other hosts or under other roots require operational isolation.

## Provisioning

Use the [Executor fields](../../cmd/metis-executor/transactions.md) or [publisher configuration](../../internal/dapublisher/account.go). For a combined proof and execution service, set `Execution.Config` to the account file. Keep spending permission separate. Use JSON numbers for wei and gas, hexadecimal addresses and hashes, and RFC 3339 expiration times.

- Configure `Domain` with `Genesis`, `GenesisHeight`, `ChainID`, `Sender` and `AllowReorg`. Use height zero and reorg support for Ethereum. Use the installed Metis genesis height and disable reorg support for Metis. `FirstNonce` can assert a nonzero starting nonce. Initialization records the verified value.
- Set `JournalRoot`, `RPC`, `DailyBudgetWei`, `MinBalanceWei`, `BalanceWarningWei`, `StatusFile` and optionally a loopback `MetricsListen`. Use distinct paths for each service. Provide either `KeystoreFile` with `PasswordFile` or an immutable `KMSKeyARN`. Restrict access to keys, journals and configuration.
- The Publisher also needs `Network` (installed source), `Route` and `ArchiveConfig`. Set `Prepared` to the online Builder URL for separate deployment. Explicit queue mode also requires `TaskDirectory`. Its permission binds `Authorization`, `Expires`, the approved settlement `Target`, inclusive `FirstGroup` and `LastGroup`, `GasLimit`, `FeeCapWei`, `TipCapWei`, `BlobFeeCapWei`, `MaxNetworkFeeWei` and `CumulativeBudgetWei`. See the [development fixture](../../tools/da/deploy-local.mjs) for concrete inputs.
- For [automatic DA publication](da-settlement.md#run-the-combined-service), set `Indexed` to true in both files. Leave both absent or false for explicit enqueue and one-shot publication. Indexed mode ignores the queue and rejects explicit requests. Supply the signer and a fixed permission path at startup. Missing, expired, invalid or mismatched permission pauses spending. Replace the file atomically at that path to resume. Omitting the path starts observation only. Restart to change the path, backend or account. Configure [one S3 bucket](da-settlement.md#replay-from-the-s3-archive). The Publisher must confirm the entire Batch there before each broadcast. Dual-domain retention evidence is a separate gate.
- The first writable Publisher open labels legacy publication records Explicit. Each new signing attempt retains its original round’s source. A switch of modes cannot authorize a pending nonce. Restore the matching configuration for eligible recovery. A failed or externally consumed nonce requires renewed authorization. A stale selection can require another independently authorized sender. DA has no automatic cancellation.
- Set both group bounds explicitly in 0…42. Remove `MaxBlobsPerTx`, even if zero, and replace legacy index permissions. Each transaction carries six Blobs or the remaining tail. If a group exceeds the fee budget or balance floor it waits intact.
- Explicitly enable `AllowRebroadcast` and `AllowAutoReplace` as required. Enable `AllowDuplicateSpend` only for a reviewed manual DA operation involving competing coverage. Omitting the permission on a resident worker allows observation only.

Use a new deployment, dedicated development accounts, an empty task directory and a new journal. Keep exposed signatures with the old deployment and reconcile liabilities there. Record the build commit, deployed code hashes, network, genesis, proxy and instance. Development versions alone cannot identify the format. For rollback restore contracts, binaries, nodes and data from the same prior revision together.

Initialize once on an empty account directory after verifying exclusive control and the absence of untracked pending transactions. Initialization compares the canonical and pending nonces. During recovery, `unattributed_pending` pauses sending until the pool and the journal agree. Indexed Executor retains the queue bindings and retry deadlines for the unresolved nonce while importing earlier receipts. Verify each pending transaction against a journaled broadcast hash. Only canonical receipts advance the cursor. An RPC node cannot rule out privately held signed transactions. Retain the complete journal across restarts. If an existing account loses its journal, stop spending and recover its authoritative copy.

```sh
metis-da tx init --config publisher.json
metis-executor tx init --config operator.json
```

## Normal operation

Run each worker separately. Enqueue only requested groups. Duplicate submissions of the same task are idempotent. Use a dedicated incoming directory. Enqueue confirms a directory write. Check the latest receipt in `task.Intake` for the Batch and GroupIndex. A waiting entry stays queued, an accepted entry is tracked in the journal, and a rejected entry is renamed with a `.rejected` suffix. Inspect rejected entries before resubmitting. If the worker reports an intake error, check the incoming directory and file permissions even if tracked groups are still advancing.

```sh
metis-da publisher run --config publisher.json --permission publication-permit.json
metis-da publisher enqueue "$BATCH_ID" --group 0 --config publisher.json
metis-da publisher enqueue "$BATCH_ID" --group 1 --config publisher.json
metis-executor run --config operator.json --permission execute.json
metis-da tx status --status-file publisher.status.json
metis-executor tx status --status-file executor.status.json
```

For nine Blobs enqueue groups 0 and 1 separately with permission for both. The filenames are `<BatchID>-group-0.json` and `<BatchID>-group-1.json`. A worker may track a group while Prepared is unavailable. If the authenticated length excludes that group, correct the rejected request before resubmitting. The worker never infers additional tasks from permission bounds.

For [one-shot publication](da-settlement.md#publish-and-verify-blob-groups) stop the resident publisher first. A timeout can leave pending groups. Resume from the same journal with the resident worker.

```sh
metis-da publisher publish "$BATCH_ID" --group 0 --config publisher.json --permission publication-permit.json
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

For a new full publication allow at least 300,000 execution gas on Osaka when Amsterdam is unscheduled. Allow at least 400,000 as soon as the approved Ethereum configuration schedules Amsterdam, including after activation and when a peer has already registered. This covers first registration after reorganization under the [development measurements](../plans/m5.md#fixed-six-blob-publication). Compact calls use the actual estimate. Check `MaxNetworkFeeWei`, cumulative and daily budgets against the entire authorized gas limit plus Blob fees. The publisher never raises the limit.

Set the publisher's `GasLimit` to cover the execution estimate and intrinsic gas, including the calldata floor. It must fit both the active Ethereum fork and the current block. If this check fails before the first signing request, correct the permission and retry with the same journal. Check `tx report` first if signing may have started. Blob replacements retain the signed gas limit. If Amsterdam was scheduled after signing, replay the original request only if it still passes current simulation, gas limits, permissions and budgets. The new registration reserve applies only before freezing. Increasing the permission cannot change a frozen request. If the block limit falls below the signed limit during archival, the publisher keeps the signed transaction without broadcasting it. Retry when the block limit permits it.

For a new publication, the publisher gives local receipt checks and optional finalized registration reads separate `RPCTimeout` windows. It reads the Prepared manifest and selected Blobs within a separate `RPCTimeout`. It refreshes the approved route before signing and repeats planning if the authenticated head changes. After signing, it verifies the saved sidecar and checks the configured S3 bucket before each send. It fills missing objects from the signed sidecar. For positions outside that sidecar, it reads missing Blobs from Prepared with a separate `RPCTimeout`. The publisher then samples the approved route again and checks the account and every selected position at that head. Normal head advancement during archival does not require another signature. After checking the first Blob, the publisher verifies up to eight positions concurrently. The rotating task gets one `RPCTimeout` to verify coverage and a fresh `RPCTimeout` to check finality and canonical blocks. Both windows are independent of the two-minute send deadline. A pending nonce on another settlement target blocks sending while the current target continues to track coverage.

Check the worker's `lastError` before retrying. For `blob_capacity`, check the active fork and provider limits for the complete group. For `permission`, check the target, expiration, authorization and group bounds. For `unavailable`, check the RPC and archive diagnostics. A fee cap, daily budget or balance error has its own reason. Keep the same BatchID and group while resolving the limit. A queue file ending in `.rejected` can indicate a group outside the frozen Batch even if the current permit also excludes it.

For a covered group, the publisher checks signed transaction receipts and any known carrier first. To locate another publisher's transaction, the Ethereum RPC must serve historical logs back to the route's `FromBlock`, receipts and transactions by hash. The publisher searches backwards in pages of at most 2,048 blocks and reduces the page size on Geth range errors. A set bitmap without a verified carrier keeps the group under observation. The watch tracks the next signed or known transaction, page and log to try. A log query that runs out of time after receipt checks gets the next window. If a peer receipt times out after a log query, the publisher saves its transaction and block hashes and retries it directly. A stalled first lookup yields to the next candidate across rounds. Keep the journal across restarts so that it can resume after verifying the original search head. A reorg that changes the search head restarts pagination. The publisher checks the carrier and any local inclusion against the canonical chain after reading finality before it stops watching.

`Expires` sets the deadline for KMS initialization, signing and broadcast. Local keystore decryption can finish later, but signing still requires a valid deadline. After opening the key and verifying the sender, the worker rechecks the permission and spending limits before recording a signing attempt. The refreshed expiration bounds the signature request. If the configured KMS key belongs to another sender, correct the ARN and restart with the same journal. Inspect the journal before retrying a timeout. An existing unsigned request remains bound to its recorded key. An outstanding attempt can still represent a signature or transaction in flight.

Allow Executor to call `metis_getDAFeeConfig` and `metis_estimateTransactionFees` on its RPC endpoint. Before simulation, it checks the execution cap, next DA charge and reserve margin against the balance and spending limit at the selected parent and protocol version. Recheck the parent, predicted execution time, version and budget on a retry, replacement or cancellation. A new version can apply while the parent is unchanged. At the snapshot anchor, a missing historical `Charged` value is independent of the next estimate. Wait for a supported prediction if the next version is unavailable.

If fees rise above the signed caps before the first send, a worker with `AllowAutoReplace` can raise fees after `BumpCooldown` from version creation, subject to budget and `MaxAutoReplacements`. With an unknown signing result, the worker must recover the original request first. For an automatically managed signed version with no broadcast attempts, the publisher reports `fee_cap` and `canSend=false` if either base fee exceeds its signed cap and automatic replacement is disabled or exhausted. Waiting for the cooldown alone keeps the budget alert clear. Check the saved caps with `tx report` before approving a replacement or waiting for fees to fall.

For an uncovered group with a lost signing response, restart the publisher with the same journal, key and authorization. If the original fees are now too low, the worker saves the recovered signature without broadcasting. Check `tx report` for the original digest, signed hash and zero broadcast attempts on that version. A later poll can then apply the normal replacement policy. If automatic replacement is disabled, preview `metis-da tx replace` with that hash and the original permission before applying a fee increase. No other publisher needs to cover the position. A manually staged replacement still needs an explicit retry.

A pending hash suppresses automatic replay even if the broadcast RPC lost its response. For an automatically managed transaction accepted and then dropped from the pool, the worker can replay the signed bytes after backoff. Once the transaction is stale and the bump cooldown has elapsed, an authorized automatic replacement with attempts remaining takes priority. This lets Executor refresh an expired proof even if simulation rejects the original bytes before broadcast. If the automatic quote exceeds a unit price cap or preflight rejects the bump for total fees, budget or retained balance, the worker can still replay the saved bytes after the pool absence and retry delays. Replay requires permission, remaining attempts, sufficient fee caps, a successful simulation and a fresh spending check. This fallback ends when the replacement signing request is journaled. If a replay loses its response, the worker checks the pool again and honors the next retry deadline. A manual replacement still reports the cap error.

Peer coverage stops automatic sends. Compare the group and ordered hashes in `tx report` with the canonical receipt and transaction. The entire nonce remains reserved. For an intentional duplicate enable `AllowDuplicateSpend` under the original authorization, stop the worker and preview the complete frozen transaction.

```sh
metis-da tx rebroadcast --config publisher.json --nonce 7 --permission publication-permit.json --expected-hash "$HASH" --ack-duplicate-spend
```

Review `GroupIndex`, `DuplicateSpend` and the full reservation. Use `tx replace` with the same flags for a fee bump. Keep `--ack-duplicate-spend` on both preview and execution, even after an earlier broadcast attempt. Add `--apply --operation-id "$OP_ID"` to execute, then disable duplicate spending. A retry must preserve the complete frozen group.

When another publisher covers the group before any local broadcast attempt, the local nonce can remain reserved. For `publish --all` the blocking nonce determines recovery status even if other groups are missing or a different group appears in the last receipt. After a reorg, a single-group report moves a displaced receipt from `Included` to `PastInclusions` even when the blocking nonce prevents a retry. Check `accountPending` independently of the list of carriers. The publisher reports `lastError=operator_recovery_required` and `canSend=false` while continuing to observe coverage. Use `tx report` to check for a [lost signing response](#recover-a-lost-da-signing-response-after-competing-coverage) or review [retirement eligibility](#retire-an-unexposed-da-publication) for a saved signature.

If the publisher reports `lastError=sign_attempts_exhausted`, the lowest pending nonce has reached `MaxSignAttempts` without a saved signature. Observation continues with `canSend=false`. Check the signing service and use `tx report` to identify the pending request. Preserve the journal and original key. Review the risk of another signature before increasing the limit and restarting. A manual request still requires operator recovery.

Check snapshot age, last successful reconciliation and balance timestamps independently. A background balance refresh retains the last complete transaction snapshot and can mark it stale. A failed balance read preserves the previous value and timestamp. Both workers pause signing and broadcasting. After successful nonce reconciliation the publisher can still verify finality and remove completed watches. When nonce reconciliation succeeds, it can still rebuild the pending message bindings from the journal and settle receipts during a balance outage. After more than three balance intervals without a successful read, `WorkerObservationLost` fires even if reconciliation continues. Scrape `/metrics` and install the [alert rules](../monitoring/worker-alerts.yml). Monetary metrics use native units. For an exact balance use the wei strings in the snapshot. Allow for the maximum liability at each unresolved nonce, including prior signed versions. A payment to the account helps only after a fresh balance check.

`WorkerBudgetBlocked` reports a spending refusal even when the remaining daily budget is positive. Check `lastError` for `budget`, `daily_budget`, `authorization_budget`, `balance` or `fee_cap`. Indexed Executor keeps checking receipts and reports spending refusals throughout backoff, including waits before nonce allocation. A manual replay or replacement saves the binding and closes the queue before sending. After a lost reply, check `tx report` and the pool before retrying. Reconciliation clears the old refusal after any later send is accepted or its hash appears in the pool, even if a subsequent replacement fails. An I/O retry preserves the last refusal. Removing a source stops its unreserved alerts while retaining deferred rows for reactivation. The binding and retry deadline remain intact.

Check `lastError` for `fee_cap` when a new batch quote exceeds a unit price cap or a saved transaction exceeds the current `GasLimit`, `FeeCapWei` or `TipCapWei` under the same authorization ID. A new batch retries together after `Indexed.RetrySeconds` without reserving a nonce. Indexed recovery retains the original nonce and all message bindings, including positions outside `ScanLimit`. It defers the transaction for `Indexed.RetrySeconds` and continues checking other receipts. During that wait, healthy polls still report `fee_cap` and `canSend=false`. Switching to observation preserves the deadline. Compare `Gas`, `FeeCapWei` and `TipCapWei` in the latest `tx report` version with the current permission before adjusting the limits. An earlier broadcast can still be included during this wait.

## Offline operations and takeover

Stop the writer and preserve the journal before using these examples. Reports use local records. Spending previews check the current chain and match pending nonces against journaled broadcast hashes. For unsigned retries, preview and apply check the configured key ID locally. A mismatch leaves a new operation ID available after you correct the configuration. For Indexed delivery replay or replacement, set `Indexed.Queue` and choose `Indexed.RetrySeconds` from 1 through `MaxRetrySeconds`. Preview checks these settings without creating the queue. Correcting these configuration errors does not require a new operation ID. A mismatch blocks the preview without claiming an operation ID or changing replay timers. Use the current version hash or original intent from the report. Resolve any missing evidence before applying. Application rechecks current conditions. Repeat the original command and operation ID with the same journal, target and authorization ID to read the saved result or pending state locally. Keep the permission file for spending operations. Its expiry and RPC availability do not affect this lookup. A changed binding returns an operation ID conflict. Inspect the journal after an interrupted operation.

```sh
metis-executor tx report --config operator.json --nonce 7
metis-executor tx replace --config operator.json --nonce 7 --expected-hash "$TX_HASH" --permission execute.json
metis-executor tx replace --config operator.json --nonce 7 --expected-hash "$TX_HASH" --permission execute.json --apply --operation-id "$OP_ID"
metis-executor tx cancel --config operator.json --nonce 7 --intent "$INTENT_ID" --permission cancel.json
metis-executor tx rebroadcast --config operator.json --nonce 7 --intent "$INTENT_ID" --expected-hash "$CANCEL_HASH" --permission cancel.json
metis-da tx rebroadcast --config publisher.json --nonce 7 --expected-hash "$TX_HASH" --permission publication-permit.json
metis-da tx reconcile --config publisher.json --nonce 7
```

For manual Indexed replay or replacement, configure a writable `Indexed.Queue` and a valid `Indexed.RetrySeconds`. Applying the operation restores the nonce binding before sending, even for one message in an empty queue. Preview leaves the queue unchanged.

For an Indexed Executor replacement, [sync the Ethereum index](bridge-executor.md#index-and-inspect-a-deployment) through the applied L1Origin first. Preview opens the index read-only. The executor rebuilds the proof for the original ordered messages against the pinned head and checks the new call before signing. If the rebuilt proof needs more gas, raise `GasLimit` in the current permission and check that the budget covers the new execution limit and DA reserve. Both automatic and manual replacements use that limit. Check `Reservation.MaxExecutionFeeWei` in the preview before applying. Exact retries for one message or a batch use the saved gas limit, calldata and proof. They still require current authorization, readiness, successful simulation and sufficient reserves. If the current DA estimate exceeds the signed version's frozen reserve, both preview and apply refuse recovery. Wait for a lower estimate or preview a separately authorized replacement with a new reservation.

An interrupted manual DA replacement reports `operator_recovery_required` and `canSend=false` while awaiting its signature or first broadcast, unless the signing limit has been reached. Check all versions with `metis-da tx report` because an earlier transaction may still win. If the replacement was signed but archiving failed, restore the archive and use the latest signed hash to preview `tx rebroadcast` or, if the fee caps are too low, `tx replace`. Recheck coverage and fees before applying with a fresh operation ID. If the node explicitly rejects a manual replacement and no version is currently pending, the publisher reports `operator_recovery_required` again. If the node accepted the replacement and later dropped it, the same alert appears once `StaleAfter` has elapsed since acceptance, the replacement has been absent for `Backoff` and no version is pending. If the broadcast result is `unknown` and the node has never shown the replacement pending, the same rule uses the latest broadcast attempt as the start of `StaleAfter`. The publisher waits for manual action. Check the pool and receipts for every version before retrying.

If a manual replacement loses its signing response, the last version in `tx report` has signing attempts and a zero transaction hash. Preview `tx replace` again with the immediately preceding signed hash and the original spending authorization. Apply with a **fresh operation ID**. The worker retries the frozen request with the same key, fees and digest within `MaxSignAttempts`. After a signature returns, target the new hash. A rebroadcast cannot authorize a signing retry.

Only Executor accepts cancellation. Authorize it independently. An older transaction can still win. If a signed cancellation disappears from the pool, read the original record ID and the latest cancellation hash from `tx report`. Preview `tx rebroadcast` as shown above with the same cancellation authorization. Check the quoted fees and reservation, then add `--apply --operation-id "$OP_ID"` with a fresh ID. The returned hash must match `$CANCEL_HASH`. The signer is not called again. Automatic recovery never broadcasts a cancellation.

If the cancellation signer lost its response, run the Executor report above. Use `Record.ID`, `SigningVersion` (one-based) and `SigningDigest` from that report and the original independent cancellation permission. Preview the interrupted request at its saved fees.

```sh
metis-executor tx resume-signing --config operator.json --nonce 7 \
  --permission cancel.json --intent "$INTENT_ID" \
  --version "$VERSION" --expected-digest "$DIGEST"
```

Check the quote, remaining `MaxSignAttempts` and reservation. Append `--apply --operation-id "$OP_ID"` with a fresh ID. Success returns the cancellation hash. If the operation stops again, inspect the latest report. Once signed bytes exist, use `tx rebroadcast` with their hash. Running `tx cancel` again requests a fee bump.

For a Metis `unknown_nonce` freeze, use an endpoint that has reached the recorded Common Head. The block hash at the frozen height must still match. A delayed local receipt can clear the freeze once pending transactions are accounted for. If the hash differs, the worker records `history_conflict` and keeps signing disabled across restarts. Preserve the journal and investigate the conflicting histories before resuming operations.

Reconciliation requires no key or spending permission. To apply a reconciliation supply `--apply --operation-id` with a fresh ID. Unknown occupancy requires the consuming transaction, canonical receipt, actual fees and business observations. The coordinator searches backwards from the current head. For a recent occupation, a node with limited state history can suffice. If the transaction predates the available window, switch to an endpoint with the required history and repeat reconciliation. Keep the account paused if any evidence is unavailable.

Executor's `tx report` shows `PendingSettlement=true` only while the journal has outstanding message settlement work. An external transaction that consumed a nonce without a local request has no such work.

An Indexed Executor can rebuild message receipts from saved account reports even if the queue was empty at inclusion. You can remove a settled source from `Indexed.AdditionalSources` before rebuilding the queue. Keep the account journal and saved reports. A scan verifies the old messages against the original transaction and imports their outcomes and fees without enabling new delivery from that source. Keep sources with outstanding delivery requests configured for replay or replacement. If the queue reserved a nonce before a signing request reached the journal, keep the old source index available. The executor checks the saved proposal there before releasing the nonce for another message, even after you disable the old source. Each successful scan imports up to `Indexed.ScanLimit` account nonces, independently of message discovery. An unknown nonce keeps the account frozen while independent historical receipts continue to import. Resolve any message identity conflict before import can continue. If the report is missing, the RPC must still serve the receipt and Dispatcher state at the inclusion block. Batch recovery keeps earlier bindings until their receipts can be saved. If historical state is unavailable and no report exists, restore RPC access to the inclusion block and retry. Investigate any disagreement between the saved report and journal before resuming.

If the RPC head is behind a recorded inclusion, the Ethereum finalized tag is behind the saved checkpoint, or the observed nonce is below `FirstNonce`, wait for it to catch up or switch to a synchronized endpoint. The worker returns `resample canonical head`, preserves recorded charges and retries without creating a new freeze. A delayed receipt for a local transaction can resolve an unknown occupation on the original history once the pool checks pass.

A spending preview can require reconciliation even when the Ethereum account nonce is unchanged. The latest recorded charge may belong to a displaced block. Reconcile the account and repeat the spending preview before applying it. The rejected preview leaves the operation ID available.

After an Ethereum reorg, preview `metis-da tx reconcile` for the account's current `nextNonce`. A local transaction may have won on the new branch, moving this cursor beyond `Frozen.Nonce` while the freeze remains active. If the same nonce has a new unknown occupant, use the updated freeze from the current branch. Compare `Nonce`, `PendingNonce` and the frozen block in `Frozen`. Wait until the RPC head reaches `Frozen.Height`. A shorter view returns `resample canonical head` and keeps the account frozen. If `Frozen.RequiresOperator` is true, a later local receipt cannot clear the freeze automatically. Verify the local winner and the advanced cursor before applying reconciliation, even if the refreshed anchor is still canonical. If the occupation disappeared without a winner, require a different canonical hash at `Frozen.Height`. Apply the same command with a fresh operation ID. The publisher verifies the chain and pending transactions before clearing `unknown_nonce`. A successful response reports `nextNonce`. A finalized history conflict detected while identifying the external transaction upgrades the freeze to `history_conflict`. It requires investigation and remains frozen even if the original RPC history and a local receipt return.

A reorg can remove an external transaction and leave a gap below a signed publication. When the status snapshot shows `pendingAboveGap`, inspect that higher nonce with `tx report`. Preview `tx reconcile` at `nextNonce`, the gap with no active transaction record. The publisher pauses new allocations for every position and continues reporting the age and cost of outstanding requests. If the external transaction returns, verify its receipt and apply reconciliation at the gap. Check that the cursor advances before recovering the higher transaction. If the gap remains unexplained, keep the account paused and investigate the original external submission.

If an external transaction consumed a Publisher nonce, reconcile it first. For a group still missing on chain after external consumption or a failed receipt, issue a new publication authorization ID distinct from the latest consumed round and run the publisher against the same journal. It checks coverage again before submitting at the next available nonce.

### Handle a frozen Indexed publication

Stop the writer and use `metis-da tx report` to identify the lowest unresolved nonce, original authorization, group and version. Keep the original account mode. The automatic worker requires a current selection for every signing or sending action. You can still handle the exact recorded transaction if the Builder goes offline or selects another chain. A spending preview reports `SelectionChecked=false`. The Batch may still be selected.

For an uncovered signed request, preview `tx rebroadcast` or `tx replace` with the nonce, latest signed hash and original permission. Check the reservation, current group authorization, fee limits and remaining budget before applying. A verified competing carrier requires separate `AllowDuplicateSpend` and `--ack-duplicate-spend` approval for an eligible duplicate. For lost responses or unexposed versions, use the procedures below. Recovery cannot allocate a new nonce or authorize a different Batch.

The Journal can supply the signing request while the Builder is offline. Sending still requires successful simulation and a complete S3 archive. If other groups are missing, restore their exact Blobs or bring the Prepared service back online. Inspect the saved hash and broadcast attempts before retrying.

### Recover a lost DA signing response after competing coverage

Use this procedure when another publisher has covered the group and the local signer lost its response before the first broadcast. For an uncovered group, the same command can recover a missing signature if the original fees are too low. In that case verify `SignatureOnly=true` and `DuplicateSpend=false` in preview. The command still requires the acknowledgement flag. Only covered positions require `AllowDuplicateSpend`. Confirm that the signing backend could neither publish nor expose the missing signature. Keep the worker stopped if you cannot establish custody. Recovery can pay a second publication fee even when coverage is already complete.

1. Read the local journal with `metis-da tx report --config publisher.json --nonce 7`. Record `ID`, `SigningVersion` (one-based) and `SigningDigest` as `INTENT`, `VERSION` and `DIGEST`. Review the reserved fees. A missing signing recovery target means this command does not apply.
2. Use the original spending authorization and the recorded publication mode. Enable `AllowDuplicateSpend` only for verified competing coverage. Confirm the key, operation budget, S3 archive and remaining `MaxSignAttempts`. Preview the exact request.

```sh
metis-da tx resume-signing --config publisher.json --nonce 7 \
  --permission publication-permit.json --intent "$INTENT" \
  --version "$VERSION" --expected-digest "$DIGEST" --ack-duplicate-spend
```

3. Verify `DuplicateSpend` and the reservation. Append `--apply --operation-id "$OP_ID"` with a fresh ID to authorize the operation. The publisher rechecks coverage and retries the frozen request. If archiving interrupted the operation after signing, repeat with a fresh ID to send the saved bytes. If you already signed a replacement before coverage arrived, use the latest version and digest from a fresh report. Earlier signing attempts still prevent retirement. Once a broadcast attempt is recorded, use hash-based recovery.
4. If the original signature is still missing and the execution or Blob base fee exceeds its cap, preview and apply report `SignatureOnly=true`. Apply saves the signature without broadcasting. Check the apply output because prices can change after preview. For this result or a recovered signature held by an archive outage, check the report again before raising fees. Confirm that a signed version has `SigningAttempts` greater than one and that all versions have zero broadcast `Attempts`. Set `HASH` to the latest signed version's `Hash`. Keep the original authorization and review the new limits before previewing a fee increase.

```sh
metis-da tx replace --config publisher.json --nonce 7 \
  --permission publication-permit.json --expected-hash "$HASH" \
  --ack-duplicate-spend
```

5. Check `DuplicateSpend`, `FeeWei`, `TipWei`, `BlobWei` and `Reservation`. To approve the new price, repeat the command with `--apply --operation-id "$OP_ID"` using a fresh ID. The original signed transaction can still win. The journal retains both versions and reserves the larger liability at this nonce.
6. Disable duplicate spending again. Check the report for the winning receipt and actual charges. The nonce and maximum exposure stay reserved until canonical consumption.

### Retire an unexposed DA publication

A successful publication reports the requested group or Batch, `carriers` and `accountPending`. External coverage can leave local liabilities outstanding. Continue monitoring the account when `accountPending` is true.

Use retirement only after a verified external transaction covers the entire signed group. The preview identifies its `Carrier` and frozen `Record`. Stop the writer, inspect every version with `tx report` and verify that all signed bytes remained in local custody. A missing RPC result alone cannot establish this. If custody is uncertain, keep observing. Exposed versions require separate duplicate-spend approval for manual replay or replacement.

```sh
metis-da tx reconcile --config publisher.json --nonce 7 --retire-unexposed --expected-hash "$TX_HASH"
```

Check the carrier and all hashes in the preview. If a prior inclusion changed despite an unchanged nonce, reconcile the account before retrying retirement. A change to the pinned head during the final checks leaves the task and reservation intact. If apply confirms a conflict with finalized history, the account stays frozen with `history_conflict` across restarts. Preserve the journal and investigate the conflicting Ethereum views. Adding `--apply --operation-id "$OP_ID"` attests to custody and records the retirement. The command refuses outstanding signature responses, any local broadcast or local inclusion, account conflicts and higher occupations. If a reorg removed a transaction recorded by `ResolveExternal`, check that every entry in `PastInclusions` has `External` set. Such history alone permits retirement when all custody and coverage checks pass. It releases the reservation without advancing the cursor. If a reorg removes a previous round’s receipt, inspect the lowest unresolved nonce with `tx report` and use that round’s original authorization for recovery. The retired retry’s authorization cannot replace it. If several unexposed rounds retire in succession, check the restored predecessor after each retirement. When coverage disappears, any new attempt must use an authorization distinct from the latest remaining consumed round. After a reorg, reuse of the same nonce for the same position requires a different signing digest. If a replacement preview reports `publication request retired`, obtain a different fee quote and repeat the preview before applying.

### Transfer an account

For takeover, stop the old writer, revoke its signing access and isolate its network and storage. Confirm isolation before granting the new host signing access. Transfer the complete stopped journal and associated queues, verify chain identity, compare the last report with canonical receipts and restart in observation mode. If isolation or continuity cannot be established, restrict access to offline reports and snapshots. Resume spending only after reconciliation and renewed authorization. Never edit the cursor or initialize over missing history.
