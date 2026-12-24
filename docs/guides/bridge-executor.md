# Bidirectional Bridge and Executor

For a local transfer, [start the browser devnet](#use-the-bridge-in-a-browser) and track the source transaction in Activity. To investigate a deployment, [inspect the index](#index-and-inspect-a-deployment) before choosing [reserve recovery](#recover-an-em-reserve-incident) or [fee claims and refunds](#claim-execution-fees-and-refund-principal).

## Use the bridge in a browser

Run the local site and its two chains from the repository root. The first start builds the approved Genesis, funds the bridge and activates its routes. Setup requires Gloas and Amsterdam at genesis. The [dual-client L1](genesis-and-l1.md) uses `minimal` with three-second slots and 32 keys on each of Prysm and Lighthouse. When switching from a single wallet use a fresh directory and Compose project. Preserve each validator’s signing protection volume.

For a planned stop, `make bridge-devnet-down` first waits for both Beacon nodes to authenticate the committee transitions from the original trusted checkpoint, including a finalized signature for the current period. It then stops both validators and saves the signed envelope for a common executed tip without blobs in `beacon-resume.json`. Keep the data directory and both signing protection volumes.

The initial Beacon configuration request times out after three seconds. If the committee check or tip capture fails, `make bridge-devnet-down` still stops the Compose project and returns an error. Check the Beacon logs and keep both databases. Without a saved tip, the next start waits for both clients to report the same canonical, fully executed head from their retained data. It cannot rebroadcast a missing envelope or reconstruct blob sidecars. If the heads cannot be reconciled, both validators stay offline.

Run `make bridge-devnet-up` with the same directory. Prysm can replay the unfinalized suffix from Lighthouse. Both pairs must confirm the saved Beacon root and execution hash before either validator resumes. Before starting the validators, the launcher renames `beacon-resume.json` to `beacon-revalidated.json`. Both pairs must then advance and authenticate finality beyond that execution block. Success moves the record to `beacon-restored.json`. If this check fails, the launcher stops both validators. If the network stops during the check, run the same start command again. It rediscovers the common executed head, which may have advanced since the planned stop.

Inspect `shutdown.committee.log` and `restored.committee.log` in the work directory for each period’s participation and finalized root. A committee check can take up to two 64-slot periods with three-second slots. A brief pause may cross a boundary. The signed header, its finalized checkpoint and the strictly later signature must all belong to the same period. If only the last slot of the next period remains or the whole period has passed, startup identifies the missing period and leaves both validators stopped. An earlier restart can still fail if the committee never finalized a checkpoint from that period. Preserve the data and the original checkpoint. Restart cannot replace the missing proof. If authenticated recovery is unavailable, use a fresh directory and project for a new development chain.

Keep ports 25110 and 25111 available for the site and proof store. Member ports start at 25200 by default. Allow the setup to finish before connecting a wallet. The signing nodes collect L1 finality in process. Route activation waits for both Sequencers to report the required applied L1 origin. For a fresh acceptance deployment alongside existing data, set `METIS_BRIDGE_WORK` to a new repository-relative directory and `COMPOSE_PROJECT_NAME` to a fresh lowercase Docker Compose project name. Keep using that directory. The first start saves the Docker project in `compose-project` so later starts reconnect to the same L1 volumes. A conflicting explicit project stops the command before it touches the services.

```sh
make bootstrap-js bootstrap-contracts
make bridge-devnet-up
make bridge-devnet-status
make bridge-devnet-fund ADDRESS=0xYourWalletAddress
```

Open the site URL printed by the startup command. Connect an injected Ethereum wallet and select a deployment. The funding command transfers local Ethereum gas, Metis gas and development tokens to the specified address. The ETH and ERC20 deposits create their spendable representations on Metis. Stop the services with `make bridge-devnet-down`. Starting the same deployment again reuses its chain data, executor journals and proof stores.

- **Deposit.** Choose an asset, amount and destination recipient. For tokens, review the exact allowance for the L1 Escrow, wait for its receipt, then review the send. The configured worker normally delivers the message on Metis. Anyone with the envelope and proof may also submit to the L2 Dispatcher and pay the Metis transaction fees. Read `messageStatus(messageID)` first. Only success (1) and failure (2) are terminal. A disabled message (3) can resume. If another transaction lands first, valid duplicate delivery succeeds and skips that message. The Fee Ledger Owner can claim the source fee once as L2ETH.
- **Withdraw.** Confirm the source transaction on Metis. Approve token spending by the Outbox if needed. In Activity, switch to Ethereum when coverage becomes available, review the amount and recipient and submit one execution transaction. Keep ETH available for gas. A live record can disappear before Ethereum finalizes. Check the message effect and finalized status even after a successful receipt.
- **Contract messages.** Open Messages, choose a direction, and enter the target contract, calldata and gas limit. The ABI form accepts a pasted JSON ABI or the configured explorer's verified ABI for the target chain and address. Supply tuples and arrays as ordered JSON arrays and quote large integers inside JSON. Choose the target execution gas within the source Outbox maximum shown by the wallet. The displayed service fee uses the selected budget. Size the budget for the target’s first write with an empty state-gas reservoir. New controlled deployments permit up to 160,000 for standard ERC-20 callbacks. Check the actual token if it implements additional logic. Review the destination Caller and the zero call value. The target Dispatcher records either success or permanent call failure.
- **Generic delivery on Ethereum.** The wallet uses `executeGenericOrRevert` and simulates the final account, calldata, gas limit and fee terms. A waiting or failed call leaves this transaction unsigned. If execution conditions change after signing, an included revert costs Ethereum gas and leaves the message available unless someone else already consumed it. Activity retains the reverted transaction hash across reloads. Reopen the message to review a retry when it is eligible. Other submitters can use ordinary public delivery and commit a permanent target failure. The CALL success bit determines success, including when a token returns an ABI boolean of false.
- **Direct precompile targets.** Both source Outboxes accept these messages and charge the quoted service fee. On the current deployment a precompile with empty bytecode stays pending at the destination.
- **Recovery and refunds.** The app records the source transaction hash when the wallet submits it. Import that hash in Activity on any device using the same deployment and direction. Choose the individual message if the receipt contains more than one. For a retired asset route, the app checks for a refund entitlement against authenticated destination state. Once eligible, anyone can submit the source-chain refund, which pays the recipient fixed at send time. For assets sent by this app, that address is the original sender.

The review dialog separates principal, service fee, execution fee budget and the Metis DA estimate. Changing account, amount, recipient or deployment requires a fresh review. A successful source receipt means the bridge accepted the message. Message details use the destination Dispatcher status to report delivery and the source Dispatcher paid bit to report a refund.

### Track a submitted message

To locate an individual message, run `make bridge-devnet-status MESSAGE_ID=0x…` using its full ID from Activity. The output includes the source receipt, nonce, destination status and next stage. The deposit summary counts `succeeded` and `failed` executions separately. Its `lastMessage`, `lastStatus` and `transaction` identify the last execution. A skipped message does not emit an execution event. For deposits it checks the installed L1 origin and executor delivery. For withdrawals it compares the source execution block to the accepted settlement height and opens the published proof to check whether a withdrawal transaction can be prepared. The command also recognizes a retired route's refund entitlement and payment.

For an eligible asset on a permanently retired route, `retirement: true` means the next destination transaction can create a refund entitlement. It cannot deliver the asset. After the source block is covered, deposits show `waiting-for-retirement` until the worker acts. Withdrawals may first need settlement and proof publication. The destination call can authenticate the root on first use. At `ready-to-retire`, review **Create refund entitlement** (生成退款凭证) on Ethereum. Once the failure and entitlement are proved back to the source chain, [claim the principal](#claim-execution-fees-and-refund-principal) there.

Just before requesting a signature, the wallet rechecks the source sending switch for approvals and sends. For delivery, it rechecks the destination after proof loading and fee estimation. A new pause, ID restriction or change of action requires a fresh review. Conditions can still change while the wallet prompt is open or before inclusion. Check the individual destination outcome even after a successful receipt.

A sync committee period lasts 192 seconds on this deployment. A shutdown can leave a period without an update that finalizes a checkpoint in the same period. If neither Beacon node has a valid update, the L1 collector cannot authenticate later history. Look for `missing committee update` or `finalized header is from different period` in the logs. Preserve that deployment and its wallet records. A fresh local deployment has its own Genesis and separate assets. Keeping the Ethereum validators online preserves continuity for longer interruptions of the bridge workers.

## Change source limits and fees

Select the approved network pair and direction. Use the business Owner of the Ethereum Hub proxy for deposits and the Metis Outbox Owner for withdrawals. Complete two-step ownership acceptance before changing that source. Set `SOURCE_RPC` and `OUTBOX` from the selected deployment. Set `BLOCK` to a confirmed block number on that source chain. Use the same number for all ownership, limit and pricing reads before submitting the change.

```sh
cast chain-id --rpc-url "$SOURCE_RPC"
cast call "$OUTBOX" 'owner()(address)' --rpc-url "$SOURCE_RPC" --block "$BLOCK"
for getter in maxTargetGas maxDataBytes feeVersion; do
  cast call "$OUTBOX" "$getter()(uint64)" --rpc-url "$SOURCE_RPC" --block "$BLOCK"
done
```

1. Before raising a ceiling, exercise the maximum gas and calldata together on the applicable destination fork. Include first root authentication, Caller creation, cold access, an empty state gas reservoir, return and accounting. Measure the whole signed transaction, execution and state gas against the destination and Executor budgets. Keep the current ceilings if no delivery path fits.
2. Submit `setGenericLimits(uint64,uint64)` through the selected Owner with the target gas ceiling and calldata byte ceiling, including the selector. Gas ceiling must be positive. A zero byte ceiling admits only empty calldata. User target gas may be zero. Both controlled devnet sources start at 160,000 gas and 4,096 bytes. Read other initial values from the deployment. Check `GenericLimitsUpdated` and both getters at the receipt block. The fee version stays unchanged. Existing quotes remain usable if the call still fits and rates are unchanged.
3. On Ethereum read `baseFee()`, `bytePrice()`, `gasPrice()` and `assetServiceGasUnits()`. To reprice, submit `setFees(uint256,uint256,uint256,uint64)` with all four values in that order. The last value starts at 50,000 and may be zero. It applies to every asset and mapping version. On Metis use `setFixedFee(uint256)` for the fixed native fee. Verify the source's `FeeConfigUpdated`, getters and exactly one version increment, even for identical settings. Obtain fresh quotes on that source for every pending signature. Changing only the asset units preserves the Generic amount but invalidates its previous version too.
4. Recheck `quoteAssetFee(assetId,version)` or `quoteGenericFee(target,data,targetGasLimit)`. The browser measures encoded bytes for raw hex and ABI forms. Use **Refresh quote** after a limit change. Review changed terms again after an allowance or before signing. Check the exact fee plus any native principal. For historical deliveries and principal refunds retain the original `MessageAppended` bytes and proof. Match the locked fee to the version carried in the Envelope, including when a token callback changed rates in the same transaction.

Correct a mistake with a new Owner transaction. Never roll back the version or reset a deployment. Lowering a ceiling stops new oversized sends. Assess each outstanding message with its original target budget and keep unresolved deliveries visible.

## Pause the bridge or disable a message

Use the Owner of each affected contract. An ownership nominee must accept ownership first. Use the deployment's L1 proxy addresses and L2 predeploy addresses. Verify the network IDs against the deployment manifest before signing. The four switches are independent.

| Direction | Source for new sends | Destination for ordinary delivery and individual IDs |
| --- | --- | --- |
| Ethereum → Metis | L1BridgeHub | L2BridgeDispatcher |
| Metis → Ethereum | L2Outbox | L1BridgeDispatcher |

1. Select a row. Set `SOURCE_RPC`, `OUTBOX`, `DEST_RPC` and `DISPATCHER` from that deployment. For a single message, inspect the canonical source receipt and copy the full 32-byte `MESSAGE_ID` from the selected Outbox's `MessageAppended` event. Check the nonce, direction, kind and recipient or target, especially when the transaction contains multiple messages. You can disable an ID before its root reaches the destination.
2. Read the owner and current state on each affected chain. Skip the ID query for a chain-wide action.

```sh
cast call --rpc-url "$SOURCE_RPC" "$OUTBOX" 'owner()(address)'
cast call --rpc-url "$SOURCE_RPC" "$OUTBOX" 'sendingPaused()(bool)'
cast call --rpc-url "$DEST_RPC" "$DISPATCHER" 'owner()(address)'
cast call --rpc-url "$DEST_RPC" "$DISPATCHER" 'deliveryPaused()(bool)'
cast call --rpc-url "$DEST_RPC" "$DISPATCHER" 'messageStatus(bytes32)(uint8)' "$MESSAGE_ID"
```

3. Choose the required call. Generate its calldata below and submit it with zero value through the current Owner's wallet or multisig on the indicated chain. Replace `true` with `false` to undo that restriction. The worker account has no management role.

```sh
# Source Outbox or Hub
cast calldata 'pauseSending(bool)' true
# Destination Dispatcher
cast calldata 'pauseDelivery(bool)' true
cast calldata 'setMessageDisabled(bytes32,bool)' "$MESSAGE_ID" true
```

4. Verify the receipt from the intended address and repeat the reads at the confirmed head. Check `SendingPaused`, `DeliveryPaused` or `MessageDisabled(messageID, disabled)`. Repeating the same ID setting leaves state unchanged and emits no new event. Only `None (0)` and `Disabled (3)` can be toggled. Either call reverts after `Succeeded (1)` or `Failed (2)`. Record the network, address, ID, transaction hash, block and observed state.
5. Check Activity or run `make bridge-devnet-status MESSAGE_ID="$MESSAGE_ID"` locally. A successful batch receipt can include skipped messages. Verify the individual status and `MessageExecuted` event before counting delivery. After clearing both destination restrictions, confirm a waiting deposit returns to worker scheduling or review the withdrawal again on Ethereum. If it still waits, check root availability, mapping, reserves and Generic target code.

A sending pause rejects new asset and Generic sends. Messages already appended remain eligible. To stop both new sends and ordinary delivery in one direction, act on **both** contracts in that row. Disabling one ID leaves other messages eligible. An already signed batch may still be broadcast with its original contents. The execution order on the destination governs, so lifting a restriction before inclusion can let that transaction deliver the message.

Check whether later Generic calls depend on an earlier message before disabling it. They can still run against a different contract state. For example, an allowance update can become a more expensive first write. If that call fails and the batch commits, the call is permanently `Failed`. Releasing the earlier ID only makes that earlier message eligible again. [Signed batch examples](../plans/m7.md#delivery-restrictions-and-signed-recovery)

A skipped ID earns no E→M execution income. The M→E service fee paid at send time remains paid. Neither restriction creates a refund or changes principal. Proven permanent retirement can still settle an eligible asset as `Failed` and create its entitlement in the same transaction. Follow [the refund procedure](#claim-execution-fees-and-refund-principal) for that asset. A failed Generic call has no principal refund.

## Host the static site

```sh
pnpm install --frozen-lockfile
pnpm --filter @metisl2/bridge-spa build
node tools/bridge/site-config.mjs "$WORK" "$L1_RPC" "$L2_RPC" "$MIRROR" eth metis asset > build/bridge-spa/bridge-config.json
```

Serve the contents of `build/bridge-spa/` with a static HTTP server. The generator reads approved fresh deployment artifacts, checks both RPC genesis block hashes and emits only public configuration. List the asset kinds active on that deployment. To serve several deployments, concatenate their entries in the top-level `pairs` array. Each entry declares both chains, each with one `instance` object containing its Outbox `id`, `domain`, `bridgeVersion` and Epoch `capacity`, asset ID/version pairs, the approved settlement/finality route and the public proof origin. Use the generated file as the schema example; the executable schema is in [config.ts](../../bridge-spa/src/config.ts).

Set `BRIDGE_PUBLIC_L1_RPC`, `BRIDGE_PUBLIC_L2_RPC` and `BRIDGE_PUBLIC_MIRROR` to override the browser-facing endpoints independently of the RPCs used for generating the configuration. Use same-origin paths or endpoints that permit the site origin. Direct the Metis RPC to a node that supports transaction submission and `metis_estimateTransactionFees`. Optional `l1.explorerApi` and `l2.explorerApi` URLs accept a `contract/getabi` query. Deployments requiring a private API key can expose a same-origin relay that inserts the key on the server.

The configuration and the configured chain read endpoints are supplied by the site operator. The proof mirror supplies data for the SDK to verify against the approved route and on-chain commitments. Local development uses the controlled settlement verifier. Browser history is scoped to the deployment and the source direction.

## Execute M→E Messages from a Static Mirror

Use approved deployment inputs for the Ethereum RPC endpoint, chain ID, Genesis execution hash, Dispatcher and Settlement proxy addresses and runtime code hashes, HistoryRegistry address, `network` and `instance`. The devnet saves this route as `static-wallet.json`. Each chain entry in the site configuration carries `instance.id`, `instance.domain`, `instance.bridgeVersion` and `instance.capacity`. Generate these fields from the same approved deployment. Version 1 is supported independently for each direction.

Derive TreeID with `bridgeTreeID` using the Metis source domain, Outbox instance ID, bridge version and Epoch capacity. Use the same TreeID across Epochs. For source nonce `n`, select Epoch `floor(n / capacity)` and pass the original global nonce. The wallet checks the Accepted domain for both current and sealed roots.

```sh
node tools/bridge/static-wallet.mjs "$WALLET_ROUTE" "$STATIC_ORIGIN" "$TREE_ID" "$EPOCH" "$SOURCE_NONCE" "${WIDTH:-1}"
```

`STATIC_ORIGIN` serves the `v1/` layout. Check that manifests contain numeric `tileFormatVersion: 1` and tiles are served under `v1/tiles/1/`. A full file has 8,192 bytes. A partial file ending in `.p/N` has exactly `32 * N` bytes. Rebuild the development index and S3 publication from the same fresh source if they contain earlier encodings. Preserve formally published history and its original reader. Supply a known `rootRef` or use discovery. The client tries `latest.json`, `live.json`, other evidence for either identity and other covering roots. Switch mirrors or retry if none verifies. After a reorg reopen Activity to follow the original hash, canonical message Outcome and source payment status. Verify a replacement transaction before confirming another signature. No signature is repeated automatically.

For Go delivery, use `bridgeclient.Client` with the approved Genesis image, the Ethereum route file, an HTTP client and ordered static mirrors. Give the plan a context deadline and explicit request, catalog and Envelope budgets. A plan without a caller deadline has a 30-second deadline.

```go
client := bridgeclient.Client{
    Network: image, Route: routeFile, HTTP: httpClient,
    Mirrors: []*url.URL{primary, secondary},
    Limits: bridgeclient.Limits{StaticRequests: 512, CatalogPages: 12, EnvelopeBytes: 1 << 20},
}
terms := bridgeclient.Terms{Gas: gasLimit, MaxFeePerGas: feeCap, MaxPriorityFeePerGas: tipCap}
plan, err := client.PlanDelivery(ctx, []bridgeclient.Range{{StartNonce: first, Count: count}}, payer, terms)
```

The client derives the source and tree from the image, splits Epochs in order, verifies membership and opens the exact root through the cache or an Accepted record. All ranges and mirrors share the request, catalog page and Envelope byte limits. `StaticRequests` counts static HTTP exchanges including Tile downloads and redirects. It excludes Ethereum RPC calls. Set a context deadline to bound the entire plan. Without one, the client applies a 30-second timeout. A cache hit needs no evidence object. An unavailable or invalid candidate can fall back within that budget. The first position requiring segment 33 returns `*bridgeclient.SplitRequired`. An individual segment can contain 257 or more messages within its Epoch. Fetch budgets, transaction size, gas and spending limits still apply. The SDK leaves the decision to send separate transactions to the caller.

To choose a specific immutable reference, set `RootRef` on each range. An exact range must fit in one Epoch. The client skips discovery for it and never substitutes a different root. For a batch, pass all ranges in the required execution order to one call. Leave `RootRef` zero only for ranges that should use discovery.

```go
ranges := []bridgeclient.Range{
    {StartNonce: first, Count: 1, RootRef: firstRef, Proof: &saved},
    {StartNonce: second, Count: 1, RootRef: secondRef},
}
plan, err := client.PlanDelivery(ctx, ranges, payer, terms)
```

Here `saved` is the proof previously downloaded by `BuildRange` for that exact interval and reference. The planner verifies it again and derives MessageIDs from its Envelopes. With proofs for every interval and all roots cached by the Dispatcher, you can omit mirrors and set the static request and catalog limits to zero. Keep a positive Envelope byte limit. Ethereum RPC is still required. On a cache miss, provide a mirror and request budget to obtain the opening and Accepted record. A missing opening fails the whole plan.

Inspect `ChainID`, `Payer`, `Terms`, `BlockHash`, ordered `Ranges` and their MessageIDs, `To` and `Data`. `Simulation` is the return data of the actual zero-value call with those fees, gas and payer. Ordinary simulation can succeed while a target fails or waits. Use `client.PlanProtectedGeneric(ctx, nonce, payer, terms)` for a single Generic whose target must succeed. Recheck the block before signing and rebuild after reorganization. Neither method signs or submits. For the exact-reference CLI use `view.PrepareReference` with an approved `OpenExecutionView` and close that view after use.

For an Ethereum principal refund, open `view, err := bridgeclient.OpenExecutionView(ctx, image, routeFile)` and defer `view.Close()` after checking the error. Obtain a `bridge.RefundCandidate` from the joined receipt index or the two original logs. Pass it with the selected height, AcceptedID, original MessageID and a Metis archive client to `view.PrepareRefund`. The client checks the Metis block against the record, requests the Dispatcher account and both storage proofs, and simulates the payment at the pinned Ethereum block. Review the returned recipient, base-unit amount and transaction. If the endpoint precedes the failure, wait for a later record. If it was replaced, reopen the view and review the new proof before signing. Refunds have no RootRef dependency.

### Read delivery controls in a client

Use the same deployment and a pinned block hash on each chain. Verify the original envelope and its source domain before classifying a failure. A historical membership proof can remain valid while destination conditions change.

- Go clients can use `bridgeview.SendingPaused` on the source. On the destination, call `bridgeview.DispatcherView.Delivery` with a message decoded by `bridge.DecodeMessage`. A returned retirement takes priority over restrictions. For an asset in `Failed`, call `destination.InspectRefund(ctx, source, direction, id, candidate)` with the two approved Dispatcher views and a `bridge.RefundCandidate`. It checks the asset envelope, destination status and entitlement commitment, then reads the source payment bit. An unpaid entitlement still needs the historical proof and the original principal checks on the paying chain. Treat missing or inconsistent evidence as unavailable.
- TypeScript clients can use `readSendingPaused`, `readMessageStatus` and `deliveryState` from `@metisl2/sdk/wallet`. Inspect `waiting` for the disabled ID, local pause or missing code and `retirement` for an eligible retirement. Refresh before signing. A read error leaves the result unknown.

## Run the standalone Executor

For proof publication, configure [`Proof.Store`](../../cmd/metis-executor/publication.md) with one S3 bucket, its region and an optional custom endpoint. Keep the adjacent `.publication` ledger with the index. On restart, use the same bucket and check that the AWS SDK still resolves the same region and endpoint, including any environment or profile overrides. Check `live.json` for current coverage and `latest.json` for independently verified permanent coverage. A reader may serve these objects over HTTP.

Initialize the [working account](working-accounts.md) once before enabling execution. Set `ProtocolVersion` to the approved execution version. For `Source` use the approved `L1OutboxInstanceID` as `OutboxInstanceId` and `L1BridgeVersion` as `BridgeVersion`. The worker checks a fresh fee simulation against that protocol version and the installed parent before spending. Start the standalone Executor with `go run ./cmd/metis-executor run --config run/service.json --permission run/permission.json`. Proof publication and E→M workers can run independently or in one deployment. Configure the E→M worker’s sender and signer locally. Stop signing or withdraw access to the signer when retiring a worker. Query runtime status and the durable ledger by direction. [Service Configuration and Recovery](../../cmd/metis-executor/publication.md) / [Transactions and Budgets](../../cmd/metis-executor/transactions.md) / [M7 Acceptance Matrix](../plans/m7.md#acceptance-evidence)

For E→M Generic calls to a target awaiting deployment, operators can set `Indexed.NoCodeWaitSeconds` in the worker configuration. The default keeps retrying. A local `NoExecutableTarget` entry identifies the message and the Metis block where retries stopped. [Waiting for a Generic target to deploy](../../cmd/metis-executor/transactions.md#waiting-for-a-generic-target-to-deploy)

The AWS SDK default credential chain supplies runtime credentials for both KMS worker accounts and S3 publication. It supports temporary credentials from the environment, shared AWS profiles, and deployment roles. To use the current identity, run the command above directly. To use a named profile, run `AWS_PROFILE=executor go run ./cmd/metis-executor run --config run/service.json --permission run/permission.json`. The transaction key's region comes from `KMSKeyARN`. Object storage uses the region, bucket, and endpoint in the publication configuration.

## Index and inspect a deployment

`metis-executor index metis --db INDEX --network NETWORK --rpc METIS_RPC` reads the installed Metis Outbox from a verified node. `metis-executor index ethereum --db INDEX --network NETWORK --beacon BEACON_API --execution EXECUTION_RPC --l1-through NUMBER` waits for the index to cover the selected Ethereum execution height under Beacon finality. Use the same closed index with `metis-executor status --db INDEX` or `metis-executor refund-candidate --db INDEX --message-id MESSAGE_ID`.

Use the Genesis Hub and Dispatcher addresses and proxy runtime code hashes for all historical blocks. After an authorized upgrade, compare the implementation and governance changes with the [deployment audit record](l1-deployment.md). Verify the prior checkpoint, counts, registrations and pending messages under the same proxy bindings before resuming. A changed proxy, mismatched code or inconsistent business storage requires investigation. Preserve the last verified cursor. The indexer and wallets accept compatible upgrades without changing Genesis. Upgrade governance is responsible for code, dependencies, permissions, historical storage and business compatibility.

Use `metis-da settlement verify-registration --work DEPLOYMENT --checkpoint-id CHECKPOINT_ID --accepted-id ACCEPTED_ID` to verify [native evidence](da-settlement.md#native-registration-evidence) for a specific record offline. Use `metis-executor proof open` to read a published static proof. For each historical height retain the record’s own `ProofConfigHash`. A newer proof path never supplies a value for an earlier record.

### Rehearse a compatible upgrade locally

Run `make contracts-build` and `bash tools/da/settlement-live.sh bridge` with the [local L1 dependencies](l1-deployment.md). Use the printed `build/settlement.*` directory. This isolated test uses development keys and the development verifier.

1. Compare `settlement-deployment/addresses.json` and `bridge-deployment/addresses.json` with `source/manifest.json`. The deployment records include implementation and ProxyAdmin details. Genesis binds the proxy addresses and runtime hashes.
2. Review `upgrade-HistoryRegistry.json`, `upgrade-Settlement.json`, `upgrade-Dispatcher.json` and `upgrade-Hub.json`. Each upgrade replays the approved initialization code at a fresh implementation address. The business owner’s simulation must fail. The governance transaction must preserve the proxy code hash and the recorded business state.
3. Check `proxy-upgrade-history.log` and `static-wallet-result.json`. The earlier record must authenticate after the upgrade, the uncached root must open on the first delivery, and a replay must leave the outcome and payout unchanged. Compare the Hub’s earlier root with `cache-vector.json` and the later applied origin.
4. Inspect `alternate-branches.json` under `schedule`. This separate Anvil fork appends two future versions on the same Settlement proxy and exercises first use of the V1 root after the V3 boundary. Run `bash tools/da/settlement-live.sh asset` for the corresponding principal check in `asset-return-branches.json`. Run `forge test --offline --root contracts --match-test testFirstP1ConsumptionAfterP2Acceptance` to rehearse V2 acceptance followed by the first use of a V1 root and a second, previously cached root. Verify both transfers occur exactly once in [the recorded results](../plans/m6.md#controlled-two-way-generic). Production upgrades require their own implementation and proof approvals.

### Verify METIS backing at a historical checkpoint

Use `make contracts-build` and `bash tools/da/settlement-live.sh metis` for the dedicated local METIS Escrow. Set `WORK` to the resulting deployment directory and `ARCHIVE` to its `bridge-snapshot.*/archive` directory. Keep the matching `metis-node` binary beside that directory. Choose `asset-enabled`, `asset-minted`, `asset-return` or `asset-refunded`. Obtain `REGISTERED_CHECKPOINT_ID` independently from the approved HistoryRegistry for the selected cut. A later checkpoint may include another acceptance.

```bash
RANGE=asset-return
node tools/bridge/metis-solvency.mjs "$WORK" --offline "$RANGE" "$ARCHIVE" "$REGISTERED_CHECKPOINT_ID"
```

Retain `source/`, `bridge.json`, `route.json`, `accepted-finality/` and the range's `.accepted.json`, `.solvency.json`, `.solvency-envelopes.json` and `.solvency-openings.json` files. Count disabled principal and outstanding retirement refunds in the corresponding pending total until delivery or payment. The report names the checkpoint. The verifier checks it against the supplied ID, authenticates the Accepted record and reopens the account and message proofs. Compare `backingWei` with `outsideWei + pendingEMWei + pendingMEWei`. The [local fixture](../plans/m6.md#metis-operational-payment) has zero margin at all four cuts. On a mismatch, reconcile the registered cut, escrow funding, pending messages and original refund rights before proceeding. Shared escrow and legacy obligations need separate accounting.

## Run the Executor in Docker

Set `METIS_IMAGE_TAG` to the published tag, `CONFIG_DIR` to the absolute path containing `service.json` and its referenced configuration files, and `SOURCE` to the absolute path of the approved network directory. Use paths under `/config` and `/network` for these inputs, `contracts/out` for the bundled artifacts, and `/data` for the databases, publication ledger, and other writable paths.

```sh
image="ghcr.io/metisl2/metis/metis-executor:$METIS_IMAGE_TAG"
docker pull "$image"
docker volume create metis-executor-data
docker run -d --name metis-executor \
  --mount type=volume,src=metis-executor-data,dst=/data \
  --mount "type=bind,src=$CONFIG_DIR,dst=/config,readonly" \
  --mount "type=bind,src=$SOURCE,dst=/network,readonly" "$image" \
  run --config /config/service.json
```

To enable E→M spending, initialize the working account once and append `--permission /config/permission.json` to the container command. Without permission the worker only observes the account.

For automatic publication, point `Proof.EvidenceWork` at the shared working directory. Keep the [T21 collector](da-settlement.md#native-registration-evidence) running. The Executor reads the canonical CL/EL pair for live coverage and independently verifies the native evidence for the permanent queue. See the [publication guide](../../cmd/metis-executor/publication.md) for restart and repair.

When using a shared AWS profile, mount its files read-only and make them readable by the container user. Set `AWS_PROFILE` and point `AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE` to the mounted files inside the container. [Local image builds](../development.md#docker-images)

## Recover an E→M Reserve Incident

Set `ReserveDirectory` to the persistent incident directory shared across working-account rotations on the target deployment. When a native principal release reports insufficient reserve, list the affected mappings and amounts. After replenishing the reserve, supply the exact key printed by the list command.

```sh
go run ./cmd/metis-executor reserve list --config operator.json
go run ./cmd/metis-executor reserve recover "$INCIDENT_KEY" --config operator.json
```

Recovery checks the target chain, dispatcher, installed head, current statuses, mapping and available principal. A failed check leaves the incident open. After successful recovery the normal scheduler checks the same prerequisites again before authorizing delivery.

## Claim Execution Fees and Refund Principal

`node tools/bridge/prepare-claim.mjs "$METIS_RPC" latest "$RECIPIENT" [AMOUNT_WEI]` reads the Owner and claimable amount directly from `L2FeeLedger` at the same execution block. It returns the transaction to sign and the block hash. Omit the amount to claim the entire balance. Public submissions continue to accrue fees when a worker changes or goes offline. Once ownership transfers, the new Owner can claim all pending fees.

`node tools/bridge/prepare-refund.mjs "$ROUTE" e2m "$MESSAGE_ID" "$HEIGHT" "$ACCEPTED_ID"` checks the Metis destination state against the specified Accepted record. For the reverse direction, use `m2e "$MESSAGE_ID" "$ORIGIN_ID"` to check Ethereum destination state. Both forms accept a verified refund index directory as the final argument. When eligible, the wallet returns a transaction that any account can submit. The contract pays the principal to the recipient fixed by the source message.

See the controlled deployment and message and asset reproduction steps in [M6](../plans/m6.md#acceptance-evidence) and [M7](../plans/m7.md#acceptance-evidence).
