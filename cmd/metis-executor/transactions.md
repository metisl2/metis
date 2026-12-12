# Ethereum → Metis Execution Worker Accounts

Run against a trusted Sequencer RPC that can read the Common Head and supports `metis_estimateTransactionFees`. Scan authorized source messages and build RangeProofs by source root and contiguous nonce. Ready ranges under several authenticated roots can be combined into one ordinary transaction. Dedicate the account to worker use and set the first nonce it manages on initial startup. Persist the Pebble directory and reopen it on subsequent starts.

```sh
go run ./cmd/metis-executor transactions --config operator.json --permission permission.json
go run ./cmd/metis-executor transactions --config operator.json --report 0
```

Use hexadecimal for hashes and addresses and JSON numbers for integers in `operator.json`.

| Field | Value |
| --- | --- |
| RPC, Journal, DispatcherArtifact | Trusted local Sequencer RPC, persistent directory for the independent coordination domain, and approved Foundry L2BridgeDispatcher JSON artifact |
| Domain | GenesisHeight, Genesis (execution block hash at that height), ChainID, Sender, and FirstNonce. Use AllowReorg=false for Metis |
| Source | Bridge-approved Ethereum→Metis SourceDomain, including sourceChainId, sourceNetworkInstanceId, targetChainId, targetNetworkInstanceId, outboxInstanceId, messageVersion, commitmentVersion, and direction |
| Dispatcher, DispatcherCodeHash, FeeLedger | Approved deployed L2 Dispatcher, its runtime code hash, and the L2 FeeLedger address |
| DailyBudgetWei, MinBalanceWei | Maximum daily actual fees plus unresolved exposure, and the minimum wei balance to retain after reservations. Set both explicitly. |
| ReserveDirectory, MaxRetrySeconds | Persistent target reserve incident directory and maximum transport retry interval in seconds. Set the cap at or above the retry interval. |
| ProtocolProfile | Protocol ProfileID allowed by the current signing policy |
| KeystoreFile, PasswordFile | Metis Keystore V1 file containing the secp256k1 key for Domain.Sender, and a separate password file |
| KMSKeyARN | Set the immutable key ARN for AWS KMS. The region comes from the ARN and the AWS SDK default credential chain provides credentials |

Prepare a new worker key with the standalone generator, then use its reported `Address` as `Domain.Sender`. Apply the normal account authorization and funding procedure before use.

```sh
make metis-key-build
build/metis-key generate --algorithm secp256k1 --key-file executor.json --password-file executor.password
```

Reuse an already provisioned V1 file for an existing sender. To keep a sender whose key is in a pre-V1 file, prepare a V1 file from its key material using the V1 library. Otherwise authorize and fund a newly generated sender. A KMS worker uses `KMSKeyARN` in place of the local key and password fields. [Metis Keystore V1](../../docs/design/keystore-v1.md)

`permission.json` contains Authorization (a nonzero 32-byte ID for the current operating permission), Expires (RFC 3339 expiration time), GasLimit, FeeCapWei, TipCapWei, MaxNetworkFeeWei (the per-transaction operating reserve ceiling), CumulativeBudgetWei (the lifetime limit in wei for this authorization), and a Tasks array. MaxMessages and MaxCalldataBytes can further limit the number of messages and calldata bytes per transaction. Each element's Call is the `{to,data,value}` produced by `tools/bridge/prepare-execution.mjs`. For asset messages, also provide AssetServiceGas from the historical mapping. The worker account operator maintains the permission file. The service rereads it before signing and before proactive broadcasting. Removing a message or expiring the permission stops new spending for that item. Calls also require destination code, Envelope, and IMT proof checks at the pinned Common Head, plus fee and execution simulation against the parent state for the next NORMAL. Rerun after readiness conditions change.

The signed fields of an ordinary Metis transaction cap the execution fee at `gasLimit × maxFeePerGas`. Inclusion adds a charge at the actual DA price. The signing permission must explicitly set `"AcceptUnboundedDA": true`. `DAReserveMarginWei` adds the specified amount to the current DA estimate and defaults to 0. The sum of transaction value, the hard execution fee cap, and the DA reserve must fit both the account balance and MaxNetworkFeeWei. Before first calling Signer for each version, persist the parent block, HeightContext, Profile, DA units and price, estimated total network fee, hard execution fee cap, DA reserve, and total operating amount.

The UTC day follows the pinned block timestamp. A replacement competes with earlier versions at the same nonce. The account reserves their maximum total and carries it across midnight and authorization rotation. Separate nonces add. Canonical inclusion charges only the winning permission for the actual execution and DA fees. An eligible reorg rolls back both counters and reopens the liability. A balance exactly equal to the minimum after reservations is sufficient. For reserve incident inspection and manual recovery, see [Recover an E→M Reserve Incident](../../docs/guides/bridge-executor.md#recover-an-em-reserve-incident).

If the price exceeds the frozen reserve, stop proactive signing or rebroadcasting and issue a replacement under a permission that is still valid.

`--report` reports exposure for each nonce and for all unresolved nonces on the account. Use the maximum spend among competing versions at the same nonce, then sum across distinct nonces. UnknownSignatures includes attempts that may have succeeded without returning a signature to the caller. These attempts still count after re-signing. MaxSignedFieldsWei is the transaction value plus the hard execution fee cap. OperatingTotalWei is the operating reserve. UnboundedDA means the signature cannot cap actual DA expenditure. Every transaction version in the ledger must include a fee reserve. If a reserve is missing, report the nonce and version and stop reading that record. After inclusion, reconcile ActualDAWei and DAOverReserveWei against the version actually included. If a charge exceeds the reserve, freeze new spending under that permission. The original signature can still be included. A new operating permission requires a distinct Authorization. If the canonical chain removes the inclusion, restore pending exposure and remove the freeze caused by that receipt.

For a worker account responsible for an approved source instance, set `Indexed: true` in the permission to enable automatic scheduling and leave Tasks empty. In the Indexed object in operator.json, set Directory (the contiguous Ethereum index), Queue (the parent directory of scheduling databases, which isolate signed obligations by execution Genesis, ChainID, and worker account), ScanLimit (maximum number of messages discovered and rechecked in a round), and RetrySeconds (the recheck interval for waiting and in-flight messages). AdditionalSources can list other approved Outbox instances on the same pair of chains, including historical instances where sending has closed. Prioritize jobs by due time, then rotate by source nonce. executeRange verifies contiguous messages within one Epoch with a single RangeProof. execute accepts a single leaf. Split ranges at waiting messages, Epoch boundaries, and instance boundaries. executeMessages combines ranges and their RootInputs in one transaction. Ranges may share a root. Automatic batching allows up to 32 ranges and 256 messages. Authenticate all roots and members first, then execute the ranges in input order. Nonce ranges in the same source domain must be disjoint. Shrink batches to fit actual calldata and transaction byte limits, simulated gas for the next NORMAL, and DA cost. Submit single leaves separately. Each Generic message always uses the source's frozen targetGasLimit. To catch up L1 with the Common Head, set Network, Contracts, EthereumRPC, and BeaconURL. Initialize from approved Genesis and update the index according to actual Ethereum finality. Pass `--interval 10s` to run continuously. Each round reads the finalized Ethereum snapshot that matches the Origin currently applied on L2, then builds the corresponding proofs from historical MPT and Tiles. Queued messages survive restart. Confirm terminal states only from destination Storage. Query each Outcome/Earn by transaction hash and MessageID. Messages in one batch share execution and DA costs. Deduplicate by transaction hash when aggregating network fees.

### Waiting for a Generic target to deploy

Set `Indexed.NoCodeWaitSeconds` in `operator.json` to control how long this E→M worker keeps an unreserved Generic message in its automatic queue. `RetrySeconds` controls how often the worker rechecks the queue.

| NoCodeWaitSeconds | Action on a verified empty target |
| --- | --- |
| Omitted | Keep the message queued for future checks. |
| `0` | Stop scheduling it on the first observation. |
| Positive integer | Persist the first observation’s Metis block timestamp. Stop on a recheck when the elapsed block time reaches the configured seconds and the target still has no executable code. |

Both single and batch scheduling read the target at the pinned Common Head and follow one EIP-7702 delegation. If code is present on the deadline check, the message proceeds through ordinary delivery. A pause, missing proof or RPC error follows its usual retry path. Signed and in-flight transactions follow receipt reconciliation.

Stopping writes `NoExecutableTarget`, the message ID, first observation time, and final block hash and time to the queue database and logs them to stderr. The record and removal from the retry queue commit together and survive restart. The message stays deliverable on chain. Its E→M service fee stays locked until a later delivery settles it under the existing rules. The local stop creates neither earnings nor a refund. M→E delivery stays user-submitted on Ethereum.

### In-flight transactions and recovery

After a restart, the worker can rebroadcast a signed batch whose asset or Generic messages have partially settled through public delivery. If all messages have settled and the nonce is still outstanding, check for inclusion or use the separately authorized cancellation procedure.

When a broadcast result is unknown, repeating the same request rebroadcasts the original bytes. Persist the batch and each member's recheck time together. After restart, recover every member in its original order even if the current ScanLimit is below the batch's message count. Explicitly pass `--replace` and raise both fee rates in the permission file to sign a same-nonce replacement for the same messages and destination contract. A same-nonce replacement can update the authenticated root proof for the same messages. To cancel, pass `--cancel` explicitly for one invocation and supply a separate permission ID. Set the original Intent and Nonce in the permission's Cancel object, leave Tasks empty, and set Indexed to false. Cancellation signs only a zero-value self-transfer at the same nonce. If the original request reached Signer and its response was lost, a separate permission can still authorize cancellation. Retain the original signing request and any known raw transaction until actual inclusion is reconciled. The report checks execution and DA fees against the actual canonical receipt, reads message Outcomes from the inclusion block, and extracts earnings from the transaction's FeeLedger events. An unknown transaction occupying the nonce freezes new signing. Previously verified inclusions remain available for queries.

Each execution round atomically updates `<Journal>.status.json`. It reports the worker address, the Common Head verified in the round, the lowest pending nonce seen during coordinator reconciliation, and fee exposure for all unresolved nonces. If a nonce is unknown, retain the error and signing obligations that are still readable. If RPC is unavailable, report only the fields actually obtained in that round.

## Reproduce the Checks

```sh
go test -count=1 ./executor/txmanager
make contracts-build && bash tools/da/settlement-live.sh bridge
METIS_EXECUTOR_INDEX="build/settlement.<run>/executor-ethereum" METIS_EXECUTOR_ARCHIVE="build/settlement.<run>" go test -count=1 -run '^TestSignedBridgeArchive$' -v ./internal/executorrun
```

Use the artifact directory from the current live Generic bridge acceptance run. The archive test installs the parent Common Head of the first E→M delivery in a separate empty database, submits the worker-signed transaction to a real transaction pool, and installs the historical signed NORMAL. Check inclusion, message terminal states, source-fee earnings, and execution and DA fees by the original transaction hash. A duplicate transaction independently submitted in the same block triggers the unknown-nonce freeze. Two ranges across Epochs cover three messages. Check the success, failure, and success terminal states and the three service fees, and verify network fees once per transaction. At the same parent Common Head, separately reduce the calldata byte limit or the network budget including DA to just below what is needed. The independent pool accepts only the prefix that still fits within the resource budget. The asset gate uses the same entry point to check recipient asset balances. Replace the paths above with the current asset artifact directory. If the index has yet to cache the MPT proof for a sealed root, set METIS_EXECUTOR_ARCHIVE_L1=1 to retrieve the proof from retained geth history by the original block hash.

`make contracts-build && METIS_BRIDGE_MIXED=1 bash tools/da/settlement-live.sh eth` enables the Generic and asset paths on the same controlled ETH bridge. A public transaction delivers ETH before the worker's signed multi-root batch. The batch skips the delivered deposit, executes one successful Generic call and records a terminal revert for another. The Generic message targeting an account without code remains queued. In `mixed-delivery.json`, compare the transaction hash and `earnedWei` in `publicDelivery` and `workerBatch` with their respective receipts. The two credits sum to `claimableETHWei`. At retirement the replacement worker delivers first, the public replay succeeds without emitting logs, and the Fee Ledger Owner claims the accumulated fees. The same network continues with permanent asset retirement, bidirectional refunds, the static wallet, and strict DA replay.

## Worker Account Takeover

Stop new reservations and signing on the old instance. At the signing boundary, isolate its KMS Sign permission or local Keystore access and cut off its ability to broadcast. Save and restore the latest nonce ledger, signing requests, and all signed versions. Keep versions with unknown responses in the risk reserve. Recover using the same Genesis, ChainID, sender, and current Common Head. Reconcile on-chain nonces, receipts, pending messages, local signing and spending permissions, and available budget. Resume signing on the new instance only after isolation and reconciliation. If the latest ledger or isolation evidence is unavailable, suspend new signing for that account. Existing records remain available for read-only reconciliation. See the M7 release gate for actual cross-host and IAM takeover.

Use `go test -count=1 ./executor/txmanager -run '^TestLocalKeystoreTakeover$'` to reproduce a local Keystore takeover. While the old instance holds the ledger, the OS file lock denies a second process opening the same path. The test locks the old Keystore key in memory and removes its encrypted file, then verifies that both old signing and unlocking again fail. The new instance takes over with a separate Keystore and the original ledger. If the broadcast response is lost, rebroadcast the original bytes. If the signing response is lost, reuse the original request and retain any previously unknown signatures. For cross-host deployments, also verify that the old process cannot reach any copy of the key, the new instance's credentials, or the broadcast endpoint. The local file lock for a shared path covers one ledger on one host.
