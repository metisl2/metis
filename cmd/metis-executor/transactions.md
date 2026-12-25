# Ethereum → Metis Execution Worker Accounts

Run against a trusted Sequencer RPC that can read the Common Head and supports `metis_getDAFeeConfig` and `metis_estimateTransactionFees`. Scan authorized source messages and build RangeProofs by source root and contiguous nonce. Ready ranges under several authenticated roots can be combined into one ordinary transaction. Dedicate the account to worker use and set the first nonce it manages on initial startup. Persist the Pebble directory and reopen it on subsequent starts.

```sh
go run ./cmd/metis-executor tx init --config operator.json
go run ./cmd/metis-executor run --config operator.json --permission permission.json --once
go run ./cmd/metis-executor tx report --config operator.json --nonce 0
```

Use hexadecimal for hashes and addresses and JSON numbers for integers in `operator.json`.

| Field | Value |
| --- | --- |
| RPC, JournalRoot, DispatcherArtifact | Trusted local Sequencer RPC, persistent directory for the independent coordination domain, and approved Foundry L2BridgeDispatcher JSON artifact |
| Domain | GenesisHeight, Genesis (execution block hash at that height), ChainID, Sender, and FirstNonce. Use AllowReorg=false for Metis |
| Source | Bridge-approved Ethereum→Metis SourceDomain, including sourceChainId, sourceNetworkInstanceId, targetChainId, targetNetworkInstanceId, outboxInstanceId, bridgeVersion and direction. Use the approved L1 source values from GenericBridge.L1OutboxInstanceID and GenericBridge.L1BridgeVersion |
| Dispatcher, DispatcherCodeHash, EpochCapacity | Approved L2 Dispatcher address, runtime code hash and exact capacity of its Ethereum source |
| DailyBudgetWei, MinBalanceWei | Maximum daily actual fees plus unresolved exposure, and the minimum wei balance to retain after reservations. Set both explicitly. |
| ReserveDirectory, MaxRetrySeconds | Persistent target reserve incident directory and maximum transport retry interval in seconds. Set the cap at or above the retry interval. |
| ProtocolVersion | Execution version authorized by the signing policy. Use numeric `1` for the current implementation. |
| KeystoreFile, PasswordFile | Metis Keystore V1 file containing the secp256k1 key for Domain.Sender, and a separate password file |
| KMSKeyARN | Set the immutable key ARN for AWS KMS. The region comes from the ARN and the AWS SDK default credential chain provides credentials |

Prepare a new worker key with the standalone generator, then use its reported `Address` as `Domain.Sender`. Apply the normal account authorization and funding procedure before use.

```sh
make metis-key-build
build/metis-key generate --algorithm secp256k1 --key-file executor.json --password-file executor.password
```

Reuse an already provisioned V1 file for an existing sender. To keep a sender whose key is in a pre-V1 file, prepare a V1 file from its key material using the V1 library. Otherwise authorize and fund a newly generated sender. A KMS worker uses `KMSKeyARN` in place of the local key and password fields. [Metis Keystore V1](../../docs/design/keystore-v1.md)

`permission.json` contains Authorization (a nonzero 32-byte ID for the current operating permission), Expires (RFC 3339 expiration time), GasLimit, FeeCapWei, TipCapWei, MaxNetworkFeeWei (the per-transaction operating reserve ceiling), CumulativeBudgetWei (the lifetime limit in wei for this authorization), and a Tasks array. MaxMessages and MaxCalldataBytes can further limit the number of messages and calldata bytes per transaction.

For every message kind supply only `Call` in the task. Use the `{to,data,value}` produced by `tools/bridge/prepare-execution.mjs`. Supply the global source nonce after the direction. The tool derives the fixed instance, Epoch and leaf position from the deployment and historical checkpoint. Before encoding the call it checks the selected Outbox, matches the event's MessageID, source domain and nonce to the Envelope, verifies the payload and checks membership. These checks also apply to cached roots. Regenerate old task files.

For Prepared tasks, omit `--gas-floor` and `--require-all`. The worker requires `gasFloor=0` and `requireAll=false` so it can skip messages already delivered by another caller. It rejects strict calls before reserving a nonce or signing a replacement.

The worker checks each asset's authenticated mapping commitment, principal, recipient and refund recipient. The source service fee is independent of the delivery budget. Inspect the fee version, amount and source log position with `metis-executor index message --db INDEX --message-id ID` on a stopped index. The worker account operator maintains the permission file. The service rereads it before signing and before proactive broadcasting. Removing a message or expiring the permission stops new spending for that item. Calls also require destination code, Envelope, and IMT proof checks at the pinned Common Head, plus fee and execution simulation against the parent state for the next NORMAL. Rerun after readiness conditions change.

The signed fields of an ordinary Metis transaction cap the execution fee at `gasLimit × maxFeePerGas`. Inclusion adds a charge at the actual DA price. The signing permission must explicitly set `"AcceptUnboundedDA": true`. `DAReserveMarginWei` adds the specified amount to the current DA estimate and defaults to 0. The sum of transaction value, the hard execution fee cap, and the DA reserve must fit both the account balance and MaxNetworkFeeWei. Before requesting a signature for each version, persist the parent block ID, ProtocolVersion, estimated ExecutionTime, DA units and price, estimated total network fee, hard execution fee cap, DA reserve, and total operating amount.

The UTC day follows the pinned block timestamp. A replacement competes with earlier versions at the same nonce. The account reserves their maximum total and carries it across midnight and authorization rotation. Separate nonces add. Canonical inclusion charges only the winning permission for the actual execution and DA fees. An eligible reorg rolls back both counters and reopens the liability. A balance exactly equal to the minimum after reservations is sufficient. For reserve incident inspection and manual recovery, see [Recover an E→M Reserve Incident](../../docs/guides/bridge-executor.md#recover-an-em-reserve-incident).

Check a fresh `metis_estimateTransactionFees` response against the installed parent, H+1, approved protocol version, DA meter and spending limits on every retry. A simulated execution time only describes that quote. If the price exceeds the frozen reserve, stop proactive signing or rebroadcasting and issue a replacement under a permission that is still valid.

`tx report` reads persisted versions and the inclusion-block `Statuses` map keyed by message ID. The `Attributed` map contains only executions or cancellations emitted by the approved Dispatcher in that transaction. A result at block end can belong to a competing transaction. Use `tx status` for aggregate exposure. See [working accounts](../../docs/guides/working-accounts.md) for permission switches, recovery defaults and takeover.

Set `Indexed` to true in the spending permission and leave `Tasks` empty. Supply one fixed `Source` and its `EpochCapacity` in the worker configuration. Set `Indexed.Directory` to the verified Ethereum index and `Indexed.Queue` to durable local storage. The queue isolates obligations by Genesis, chain ID and account. `ScanLimit` bounds discovery and rechecks. `RetrySeconds` controls the recheck interval. Set `Network`, `Contracts`, `EthereumRPC` and `BeaconURL` to let the worker catch up the finalized Ethereum index to the origin applied on Metis.

The worker orders due work by deadline and nonce. It uses `executeMessages` for every delivery with zero gas floor and ordinary skips. Split contiguous ranges at waiting messages and Epoch boundaries. A transaction can contain up to 32 disjoint ranges. The first use of an uncached root carries its proof. A positive `MaxMessages` limits total membership. A positive `MaxCalldataBytes` limits the full calldata. The worker bounds the initial window by encoded envelope size, rebuilds proofs for shorter prefixes and checks the signed type-2 size against the 128 KiB pool limit. Gas, DA fees and account budgets can further shorten a prefix. Keep reservations and signed requests in their exact order across restart even after reducing `ScanLimit`. Restore permission for all members before resuming an in-flight transaction.

### Waiting for a Generic target to deploy

Set `Indexed.NoCodeWaitSeconds` in `operator.json` to control how long this E→M worker keeps an unreserved Generic message in its automatic queue. `RetrySeconds` controls how often the worker rechecks the queue.

| NoCodeWaitSeconds | Action on a verified empty target |
| --- | --- |
| Omitted | Keep the message queued for future checks. |
| `0` | Stop scheduling it on the first observation. |
| Positive integer | Persist the first observation’s Metis block timestamp. Stop on a recheck when the elapsed block time reaches the configured seconds and the target still has no executable code. |

Both single and batch scheduling read the target at the pinned Common Head and follow one EIP-7702 delegation. If code is present on the deadline check, the message proceeds through ordinary delivery. A pause, missing proof or RPC error follows its usual retry path. Signed and in-flight transactions follow receipt reconciliation.

Stopping atomically records `NoExecutableTarget`, the message ID, first observation time and final block hash and time in the queue and removes the unreserved retry row. The worker logs the stop on stderr. The original message stays independently deliverable. The service fee already paid on the source remains in the operations Vault.

### Paused and disabled messages

Check the [destination controls](../../docs/guides/bridge-executor.md#pause-the-bridge-or-disable-a-message) at the current Common Head. Fresh batches omit disabled messages and can deliver eligible ranges on either side. A disabled ID waits even when its Generic target lacks code. The scheduler rechecks it after release. A proven asset retirement before the exclusive cutoff remains eligible during a pause or individual restriction.

If only some signed members become disabled, the worker may broadcast the original bytes when another member is executable. Authorization, balance, reserve, simulation and budget checks still apply. Include disabled principal in the reserve check because it may be released before inclusion. Keep the same signature, nonce, fee fields, order and proof. Do not issue a replacement to skip the disabled member. Observe an existing pooled version even if a fee increase would otherwise be due. An evicted version still needs rebroadcast permission. If none can execute, wait and continue observing the nonce. A source removed from scheduling blocks new spending for that source. Continue importing receipts for included transactions before attempting recovery.

Reconcile each inclusion against `result(id)`. Codes 1, 2 and 3 mean success, cancellation by recipient and cancellation by retirement. A disabled or skipped message can remain pending. Charge the transaction once even for an outer revert. Reverted batches are retried as isolated members. For a paid single Generic revert, inspect the canonical receipt and transaction, diagnose the target, proof and outer gas, and fix any recoverable cause. Further automatic payments stay blocked across restart. To resume deliberately, authorize one exact single-message Prepared task under a fresh `Authorization` and the same account journal. User-funded execution remains available.

### In-flight transactions and recovery

After a restart, the worker can rebroadcast a signed batch whose asset or Generic messages have partially settled through public delivery. If all messages have settled and the nonce is still outstanding, check for inclusion or use the separately authorized cancellation procedure.

If the journal contains a strict call, keep the original record and check `tx report` for inclusion. The worker can reconcile that signature but rejects rebroadcast, including after a switch to Indexed mode. For an unresolved signed transaction with pending messages, authorize an ordinary Prepared call with the same ordered MessageIDs and authorization ID. Use `tx replace` with the original nonce and current transaction hash. Verify that the report retains the original version and shows the replacement at the same nonce.

When a broadcast result is unknown, repeating the same request rebroadcasts the original bytes. Persist the batch and each member's recheck time together. After restart, recover every member in its original order even if the current ScanLimit is below the batch's message count. Use `tx replace` with the expected hash and sufficient fee ceilings to sign a same-nonce replacement for the same messages and destination contract. A same-nonce replacement can update the authenticated root proof for the same messages. To cancel, use `tx cancel` with the original intent for one invocation and supply a separate permission ID. Set the original Intent and Nonce in the permission's Cancel object, leave Tasks empty, and set Indexed to false. Cancellation signs only a zero-value self-transfer at the same nonce. If the original request reached Signer and its response was lost, a separate permission can still authorize cancellation. Retain the original signing request and any known raw transaction until actual inclusion is reconciled. The worker checks execution and DA fees against the actual canonical receipt, reads message statuses from the inclusion block, and identifies outcomes from matching Dispatcher events. An unknown transaction occupying the nonce freezes new signing. Previously verified inclusions remain available for queries.

Each round atomically updates `StatusFile` (default `<JournalRoot>.status.json`). Compare the balance and reconciliation timestamps with the current time before acting.

## Reproduce the Checks

```sh
go test -count=1 ./txmanager
make contracts-build && bash tools/da/settlement-live.sh bridge
METIS_EXECUTOR_INDEX="build/settlement.<run>/executor-ethereum" METIS_EXECUTOR_ARCHIVE="build/settlement.<run>" go test -count=1 -run '^TestSignedBridgeArchive$' -v ./internal/executorrun
```

Use the artifact directory from the current Generic bridge run. The archive test restores the parent CommonHead in an empty database, submits the worker transaction to the public pool and installs the signed NORMAL. Two ranges spanning Epochs cover three successful calls. Check their individual Dispatcher events, the earlier unexecuted no-code position, and one execution and DA charge per transaction. The duplicate at the next nonce exercises the unknown-nonce freeze. At the same parent, reduce the calldata or network budget below the full batch requirement and verify that only the eligible prefix is submitted.

Confirm that `disabled_after_signing`, `disabled_after_signing_last_approval`, `disabled_after_unknown_broadcast` and `disabled_after_accepted_broadcast` ran. These cases need the index as well as the signed history. Compare the original bytes and ordered members, then check the individual statuses and fees against the receipt. In this fixture the second approval has a smaller gas budget than the first. Skipping the first changes the cost of the second. Check the token’s `Approval` events at inclusion and after release. See [the signed recovery results](../../docs/plans/m7.md#bridge-protocol-revision).

The asset gate uses the same entry point to check recipient asset balances. Replace the paths above with the current asset artifact directory. If the index has yet to cache the MPT proof for a sealed root, set METIS_EXECUTOR_ARCHIVE_L1=1 to retrieve the proof from retained geth history by the original block hash.

Run `make contracts-build && METIS_BRIDGE_MIXED=1 bash tools/da/settlement-live.sh eth` to activate Generic and asset delivery on one controlled ETH bridge. A public delivery precedes the worker’s signed batch. Check `mixed-delivery.json` and the matching receipts for one asset delivery by the public transaction and two Generic executions by the worker. The worker skips the delivered deposit. A Generic target without code remains pending. At retirement the replacement worker wins and the duplicate emits no delivery log. Reconcile source service income in the Vault and record each transaction’s actual network costs. Continue with bidirectional refunds, the static wallet and strict DA replay.

## Worker Account Takeover

Stop new reservations and signing on the old instance. At the signing boundary, isolate its KMS Sign permission or local Keystore access and cut off its ability to broadcast. Save and restore the latest nonce ledger, signing requests, and all signed versions. Keep versions with unknown responses in the risk reserve. Recover using the same Genesis, ChainID, sender, and current Common Head. Reconcile on-chain nonces, receipts, pending messages, local signing and spending permissions, and available budget. Resume signing on the new instance only after isolation and reconciliation. If the latest ledger or isolation evidence is unavailable, suspend new signing for that account. Existing records remain available for read-only reconciliation. See the M7 release gate for actual cross-host and IAM takeover.

Use `go test -count=1 ./txmanager -run '^TestLocalKeystoreTakeover$'` to reproduce a local Keystore takeover. While the old instance holds the ledger, the OS file lock denies a second process opening the same path. The test locks the old Keystore key in memory and removes its encrypted file, then verifies that both old signing and unlocking again fail. The new instance takes over with a separate Keystore and the original ledger. If the broadcast response is lost, rebroadcast the original bytes. If the signing response is lost, reuse the original request and retain any previously unknown signatures. For cross-host deployments, also verify that the old process cannot reach any copy of the key, the new instance's credentials, or the broadcast endpoint. The local file lock for a shared path covers one ledger on one host.
