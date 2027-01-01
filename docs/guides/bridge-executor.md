# Bidirectional Bridge and Executor

For a local transfer, [start the browser devnet](#use-the-bridge-in-a-browser) and track the source transaction in Activity. To investigate a deployment, [inspect the index](#index-and-inspect-a-deployment) before choosing [reserve recovery](#recover-an-em-reserve-incident) or [cancellation and principal refunds](#cancel-and-refund-principal).

## Use the bridge in a browser

Run the local site and its two chains from the repository root. The first start builds the approved Genesis, funds the bridge and activates its routes. Setup requires Gloas and Amsterdam at genesis. The [dual-client L1](genesis-and-l1.md) uses `minimal` with three-second slots and 32 keys on each of Prysm and Lighthouse. When switching from a single wallet use a fresh directory and Compose project. Preserve each validator’s signing protection volume.

Bridge setup waits up to ten minutes for both Sequencers to apply each required L1 origin. New devnets use a five-second minimum publication interval. When reusing an older devnet, check the Metis Validator’s `operator.json` before startup. Set [`L1AnchorMinPublishInterval`](genesis-and-l1.md#l1-source-synchronization-and-the-public-publication-plan) to `"5s"` for the local fixture. Omitting it applies the 15-minute node default.

For a planned stop, `make bridge-devnet-down` stops workers and signals all Metis members, allowing up to 60 seconds for request draining and database closure. If a stop fails, inspect the reported worker or member log. The command continues shutting down the remaining services and returns a failure. Confirm the processes have stopped before restarting. The local Prysm validator uses immediate shutdown on the short-slot preset.

The shutdown procedure waits for both Beacon nodes to authenticate the committee transitions from the original trusted checkpoint, including a finalized signature for the current period. Leave both validators running while the command waits for a block without blobs in the first half of an eight-slot epoch. A late pause can advance Lighthouse finality on restart before its archive can serve the previous checkpoint to Prysm. The command stops both validators, checks the common executed tip again and saves its signed envelope in `beacon-resume.json`. Keep the data directory and both signing protection volumes.

The initial Beacon configuration request times out after three seconds. If the committee check or tip capture fails, `make bridge-devnet-down` still stops the Compose project and returns an error. Check the Beacon logs and keep both databases. Without a saved tip, the next start waits for both clients to report the same canonical, fully executed head from their retained data. It cannot rebroadcast a missing envelope or reconstruct blob sidecars. If the heads cannot be reconciled, both validators stay offline.

Restart with the same directory. Prysm can replay the unfinalized suffix from Lighthouse. Both pairs must confirm the saved Beacon root and execution hash before either validator resumes. Before starting the validators, the launcher renames `beacon-resume.json` to `beacon-revalidated.json`. Both pairs must then advance and authenticate finality beyond that execution block. Success moves the record to `beacon-restored.json`. If this check fails, the launcher stops both validators. If the network stops during the check, run the same start command again. It rediscovers the common executed head, which may have advanced since the planned stop.

For a [client upgrade](genesis-and-l1.md#upgrade-an-existing-dual-client-l1), build the target revision before stopping the old services. For a planned restart on the same revision, use the browser acceptance sequence below. Keep both validators running during compilation and leave the checkout unchanged between these commands. The final command runs the same startup and verification steps as `make bridge-devnet-up` with the artifacts built before shutdown.

```sh
make bridge-devnet-build
make bridge-devnet-down
bash tools/devnet/bridge.sh up
```

Inspect `shutdown.committee.log` and `restored.committee.log` in the work directory for each period’s participation and finalized root. A committee check can take up to two 64-slot periods with three-second slots. A brief pause may cross a boundary. The signed header, its finalized checkpoint and the strictly later signature must all belong to the same period. If only the last slot of the next period remains or the whole period has passed, startup identifies the missing period and leaves both validators stopped. An earlier restart can still fail if the committee never finalized a checkpoint from that period. Preserve the data and the original checkpoint. Restart cannot replace the missing proof. If authenticated recovery is unavailable, use a fresh directory and project for a new development chain.

If setup stops after signing an Ethereum transaction, keep the saved `*.tx` files. On restart, the bridge checks the submitting client first and rebroadcasts the saved bytes only if both clients report the transaction missing. If a lookup fails, restore RPC connectivity and retry with the same directory.

Keep ports 25110 and 25111 available for the site and proof store. Member ports start at 25200 by default. Allow the setup to finish before connecting a wallet. The signing nodes collect L1 finality in process. Route activation waits for both Sequencers to report the required applied L1 origin. For a fresh acceptance deployment alongside existing data, set `METIS_BRIDGE_WORK` to a new repository-relative directory and `COMPOSE_PROJECT_NAME` to a fresh lowercase Docker Compose project name. Keep using that directory. The first start saves the Docker project in `compose-project` so later starts reconnect to the same L1 volumes. A conflicting explicit project stops the command before it touches the services.

```sh
make bootstrap-js bootstrap-contracts
make bridge-devnet-up
make bridge-devnet-status
make bridge-devnet-fund ADDRESS=0xYourWalletAddress
```

Open the site URL printed by the startup command. Connect an injected Ethereum wallet and select a deployment. The funding command transfers local Ethereum gas, Metis gas and development tokens to the specified address. The ETH and ERC20 deposits create their spendable representations on Metis. Stop the services with `make bridge-devnet-down`. Starting the same deployment again reuses its chain data, executor journals and proof stores.

### Verify a fresh development deployment

Set `METIS_BRIDGE_WORK` to an unused repository-relative directory under `build/` and `COMPOSE_PROJECT_NAME` to an unused project name before starting the network. Keep existing deployments in their own directories and projects. Startup does not transfer ownership.

The Ethereum Hub and Dispatcher start with local account 3 as Owner and no pending Owner. Before route setup, initialization checks that both planned Owners match account 3, then the deployer tops up the planned address to 0.1 test ETH. Setup reads `registryOwner`, `dispatcherOwner` and `outboxOwner` from the bridge plan. Account 3 prepares receiving, enables sending and signs the browser controls. A saved setup transaction must match the planned signer, chain, destination, calldata and value before reuse. Account 0 registers assets and pins development proofs. Account 1 governs upgrades and proof configurations. Account 2 registers checkpoints and account 4 submits settlement ranges. See the [local Ethereum roles](l1-deployment.md#local-ethereum-roles) for funding and permission checks. In `bridge-deployment/plan.json`, check `config.outboxOwner` and `config.dispatcherOwner` against account 3. The browser checks both creation blocks from `bridge-deployment/addresses.json` and expects only the initial ownership event for each proxy through setup.

The browser test funds a temporary wallet, operates both Owners' pause controls and restarts the local network with four pending withdrawals. Keep the same directory and Compose project for the whole run. Run these commands after the routes are ready and before stopping the services.

```sh
pnpm --dir bridge-spa browser-live
node tools/devnet/bridge-observations.mjs
METIS_BROWSER_RUN="$PWD/${METIS_BRIDGE_WORK:-build/bridge-devnet}" go test -count=1 -v ./bridgeview -run '^TestBrowserMessageStatus$'
```

Inspect `browser-transactions.json` for nine source messages. Eight should have an execution receipt. The Generic call to a missing selector should remain pending and reproduce `CallFailed()` when simulated. Compare the receipt, storage and account checks in `message-observations/`. The script independently reconstructs each delivery from source RPC history at the parent of its destination block. It also simulates cancellation by each asset recipient and sets the gas floor to twice the original target budget for both successful Generic calls. These simulations produce unsigned calldata in `history-rehearsals.json` and submit no wallet transactions. To prepare a new transaction, read the current head and simulate again.

Check all twelve submitted control hashes against mined senders, destinations, calldata, events and pinned state. A replacement transaction fails the control check. In `message-observations/fees.json`, compare the Ethereum Vault balance immediately before the first charged block with its balance at the last charged block. The difference must cover exactly the current session's source fees, including the pending call. Keep unrelated sends and Vault withdrawals outside this interval.

The browser records the first verified observation of each RootRef in `firstVisibleMs`, measured from the start of the publication check. Before restarting, it waits for at least one permanent reference, saves `first-shutdown.committee.log` and compares the restored bytes with `restoredRootRefs`. A missing pointer or a withdrawn `live.json` can coexist with a valid permanent reference. Each advertised candidate must serve its RootRef, message, required Tiles and RootEvidence. The browser opens these against Settlement even if the Dispatcher already cached the root.

For each delivered withdrawal, the browser allows up to 12 minutes for either catalog to cover the exact root. It also waits up to 12 minutes for permanent coverage of the complete set. Inspect `proofCoverage` for the first authenticating transaction and its Accepted ID, and for the mirror's independently verified reference and Accepted ID. Compare each root identity with `permanent`. Two valid proofs of one root may open different Accepted heights.

Keep both services running. Wait for each corresponding `user-<height>.complete` marker and `last-settlement.json` covering the last withdrawal. The marker records registration. Check the permanent references separately. Run the following block in Bash before the final shutdown. A missing record or an unsuccessful verification leaves acceptance pending.

```sh
set -eu
work=${METIS_BRIDGE_WORK:-build/bridge-devnet}
run="$work/browser-transactions.json"
test -s "$work/first-shutdown.committee.log"
jq -e '.permanent as $p | (.proofCoverage | length) == 4 and
  all(.proofCoverage[]; $p[.rootIdentity].rootRef != null)' "$run"
ids=$(jq -er '[.proofCoverage[] | .acceptedID, .mirrorAcceptedID] +
  [.permanent[].acceptedID] | unique[]' "$run")
for id in $ids; do
  h=$(jq -r --arg id "$id" 'select(.acceptedID == $id) | .height' "$work"/user-*.accepted.json | sort -u)
  test -f "$work/user-$h.complete"
  for evidence in "$work/accepted-finality/$id".*.evidence.json; do
    test -s "$evidence"
    checkpoint=${evidence#*"$id."}
    "$work/metis-da" settlement verify-registration --work "$work" \
      --accepted-id "$id" --checkpoint-id "${checkpoint%.evidence.json}"
  done
done
make bridge-devnet-status MESSAGE_ID="$(jq -r '.messages[-1].messageID' "$run")"
make bridge-devnet-status MESSAGE_ID="$(jq -r '.messages[] | select(.status == 0) | .messageID' "$run")"
```

Expect the last withdrawal to have executed and the failed Generic call to remain pending. Preserve the output with the initial stop and `restored.committee.log`. Then run `make bridge-devnet-down` and retain the new `shutdown.committee.log`.

### Send and recover a transfer

For each inherited ERC20, use its registered `mappingCommitment` in the site's `assets` list. A single Ethereum token can have several historical Metis contracts. When symbols match, the selector includes part of the commitment. Check the full **Original Metis token** address when selecting the asset and again in each signing dialog. Both deposits and withdrawals use that contract. Activity uses the original commitment even when the asset is absent from the current list. Check the address and commitment again when executing, cancelling or claiming a refund. A missing or inconsistent Registry entry or a one-way Legacy entry blocks signing. A closed send path can still have payments due.

1. Select **Deposit** or **Withdraw**, a mapping, the principal, a destination recipient and a source refund address. The default refund address is your connected account. Verify it even when the destination belongs to someone else. For an ERC20, approve the exact amount to the Ethereum Escrow or Metis Outbox if prompted. Wait for inclusion and review the fresh quote before signing the send.
2. Review each transaction separately. The dialog shows the attached value, outer gas limit and execution fee budget. Metis transactions also show the DA fee. The browser checks the estimated units, price multiplication and required balance for each request. Review and confirm again if the gas limit, execution budget or DA fee changes, even when the total stays the same or decreases. If the estimate is incomplete or inconsistent, check the RPC and retry simulation before signing. The service fee applies once on the source send. The approval dialog previews the later send fee. Leave enough native balance for the value and both applicable network costs.
3. Open **Activity**. On another device, select the deployment and source network, import the source transaction hash and choose the individual message. The source receipt identifies the message and price. A confirmed source send can still be pending on the destination.
4. The configured worker normally delivers deposits. For either direction you can submit from Activity once the destination can verify a covering root. Pay the destination network fee from the connected wallet. The site can recover from the configured source RPC when the mirror is offline. Ethereum uses an Accepted record and Metis uses an applied L1 origin. The source endpoint must retain the historical block, original logs and any required storage proofs.
5. Check the destination outcome and finality. A pending asset can be [cancelled and refunded](#cancel-and-refund-principal) under the rules below.

### Send a contract message

Open **Messages**, choose a direction and enter the destination target, calldata and a positive target gas budget within the current limits. The ABI form accepts pasted JSON or a verified ABI from the configured explorer for that target chain. Supply tuples and arrays as ordered JSON arrays and quote large integers. Review the destination Caller, zero call value and calldata. Allow for an initial storage write. Both controlled devnet sources start at a maximum of 160,000 target gas.

**Generic authorizations remain valid indefinitely.** Anyone can retry with more gas. There is no cancellation or service-fee refund. The Dispatcher checks target eligibility at execution time, including active direct precompiles. An unavailable target can become executable later. A successful EVM call counts as delivery even when its ABI return value is false.

In Activity, use **Gas floor for this attempt** to increase a self-funded retry. The forwarded budget is the larger of the original target gas and that floor. A floor of zero keeps the original budget. The wallet simulates `executeMessages` with `requireAll=true` before signing. A mined revert costs network fees and rolls back the entire batch, leaving the message retryable unless another transaction already delivered it. Check your attempt's event and the current status independently. A skipped message in an ordinary batch has no execution event.

### Track a submitted message

Run `make bridge-devnet-status MESSAGE_ID=0x…` using the full ID from Activity. The output includes the source receipt, nonce, target block, status and next stage. The deposit summary counts `succeeded` and `cancelled` separately. Its `lastMessage`, `lastStatus` and `transaction` describe the last effect. For deposits check the installed L1 origin. For withdrawals check Accepted coverage and published proof availability.

`result(messageID)` on the destination Dispatcher returns the code and retirement cutoff. Code 0 leaves the message pending, 1 confirms success, 2 confirms recipient cancellation, 3 confirms retirement cancellation and 4 indicates an individual restriction. Codes 1–3 are terminal. Check the source Outbox's `debit(messageID)` for asset principal. A recorded debit (1) plus proven cancellation permits a refund. Code 2 confirms that the refund was paid.

When `retirement` is true, ordinary delivery is closed for that asset. Deposits may show `waiting-for-retirement`. Withdrawals can show `ready-to-retire` after settlement and publication. Review **Cancel transfer** on the destination, then wait for the authenticated cancellation to reach the source.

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
2. Submit `setGenericLimits(uint64,uint64)` through the selected Owner with the target gas ceiling and calldata byte ceiling, including the selector. Gas ceiling must be positive. A zero byte ceiling admits only empty calldata. User target gas must also be positive. Both controlled devnet sources start at 160,000 gas and 4,096 bytes. Read other initial values from the deployment. Check `GenericLimitsChanged` and both getters at the receipt block. The fee version stays unchanged. Existing quotes remain usable if the call still fits and rates are unchanged.
3. On Ethereum read `baseFee()`, `bytePrice()`, `gasPrice()` and `assetFee()`. The Owner calls `setFees(uint256,uint256,uint256,uint256)` in that order. Generic pricing uses base plus the per-byte and per-gas terms. The last parameter is a fixed asset fee in wei across all mappings. On Metis call `setFees(uint256)` for the single native fee. Check `FeesChanged`, the getters and one fee version increment even for identical inputs.
4. Refresh `quoteAsset((bytes32,uint256,address,address))` or `quoteGeneric(uint64,uint256)`. Use the mapping commitment, amount, recipient and refund recipient for assets. For Generic use the requested gas and actual calldata length in bytes. Check the source domain, current fee version, enabled route and pause state. Verify the exact payment, including native principal. A token approval must name the route's source token and spender. A zero token and spender means no approval. Retain the original `MessageAppended` log with its fee amount and fee version alongside the message bytes.

Each source sends fees directly to its Operations Vault. Reconcile receipts using `MessageAppended`, accounting separately for direct transfers, withdrawals and Metis DA income. Delivery, retries, cancellation and principal refunds leave the source fee unchanged.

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
cast call --rpc-url "$SOURCE_RPC" "$OUTBOX" 'paused()(bool)'
cast call --rpc-url "$DEST_RPC" "$DISPATCHER" 'owner()(address)'
cast call --rpc-url "$DEST_RPC" "$DISPATCHER" 'paused()(bool)'
cast call --rpc-url "$DEST_RPC" "$DISPATCHER" 'result(bytes32)(uint8,uint64)' "$MESSAGE_ID"
```

3. Choose the required call. Generate its calldata below and submit it with zero value through the current Owner's wallet or multisig on the indicated chain. Replace `true` with `false` to undo that restriction. The worker account has no management role.

```sh
# Source Outbox or Hub
cast calldata 'pauseSending(bool)' true
# Destination Dispatcher
cast calldata 'pauseDelivery(bool)' true
cast calldata 'setMessageDisabled(bytes32,bool)' "$MESSAGE_ID" true
```

4. Verify the receipt from the intended address and repeat the reads at the confirmed head. Check `SendingPaused`, `DeliveryPaused` or `MessageDisabled(messageID, disabled)`. Only `None (0)` and `Disabled (4)` can be toggled. Repeating an ID setting or changing a terminal ID reverts. Record the network, address, ID, transaction hash, block and observed state.
5. Check Activity or run `make bridge-devnet-status MESSAGE_ID="$MESSAGE_ID"` locally. A successful batch receipt can include skipped messages. Verify the individual status and `MessageExecuted` event before counting delivery. After clearing both destination restrictions, confirm a waiting deposit returns to worker scheduling or review the withdrawal again on Ethereum. If it still waits, check root availability, mapping, reserves and Generic target code.

A sending pause rejects new asset and Generic sends. Messages already appended remain eligible. To stop both new sends and ordinary delivery in one direction, act on **both** contracts in that row. Disabling one ID leaves other messages eligible. An already signed batch may still be broadcast with its original contents. The execution order on the destination governs, so lifting a restriction before inclusion can let that transaction deliver the message.

Check whether later Generic calls depend on an earlier message before disabling it. For example, an allowance update can become a more expensive first write. If the target call reverts, every effect in that execution transaction rolls back. Recheck statuses before retrying or splitting the batch. A pause or ID restriction allows eligible asset cancellations and proven principal refunds to continue.

## Host the static site

```sh
pnpm install --frozen-lockfile
pnpm --filter @metisl2/bridge-spa build
node tools/bridge/site-config.mjs "$WORK" "$L1_RPC" "$L2_RPC" "$MIRROR" eth metis asset > build/bridge-spa/bridge-config.json
```

Serve the contents of `build/bridge-spa/` with a static HTTP server. The generator reads approved deployment artifacts, checks both RPC genesis block hashes and emits only public configuration. List the asset kinds active on that deployment. To serve several deployments, concatenate their entries in the top-level `pairs` array. Each entry declares both chains, each with one `instance` object containing its Outbox `id`, `domain`, `bridgeVersion` and Epoch `capacity`, asset mapping commitments and display symbols, the approved settlement/finality route and the public proof origin. Use the generated file as the schema example; the executable schema is in [config.ts](../../bridge-spa/src/config.ts).

For a migration, save the selected original ERC20 mappings in `$WORK/asset-legacy-routes.json` as a JSON array. Each item contains `mappingCommitment` (the full registered C) and `symbol`. Include each selected commitment once, even when two contracts share a symbol. Pass `legacy` alongside any other requested asset kinds. To generate a site listing only those ERC20s, run the following command.

```sh
node tools/bridge/site-config.mjs "$WORK" "$L1_RPC" "$L2_RPC" "$MIRROR" legacy > build/bridge-spa/bridge-config.json
```

Check that both Registries agree on each listed route, the original pair is in the migration inventory, and the direction mask is 3. The generator rejects mismatches. Compare `l2.genesisHeight` with `ExecutionGenesisHeight` and `l2.genesisHash` with `ExecutionBlockHash`. The generator starts the Metis event scan at that height. A later `fromBlock` does not change the Genesis check and can omit earlier receipts. Ethereum and Fresh Metis use height zero. The wallet checks the configured height and hash again before signing.

Set `BRIDGE_PUBLIC_L1_RPC`, `BRIDGE_PUBLIC_L2_RPC` and `BRIDGE_PUBLIC_MIRROR` to override the browser-facing endpoints independently of the RPCs used for generating the configuration. Use same-origin paths or endpoints that permit the site origin. Direct the Metis RPC to a node that supports transaction submission and `metis_estimateTransactionFees`. Optional `l1.explorerApi` and `l2.explorerApi` URLs accept a `contract/getabi` query. Deployments requiring a private API key can expose a same-origin relay that inserts the key on the server.

The configuration and the configured chain read endpoints are supplied by the site operator. The proof mirror supplies data for the SDK to verify against the approved route and on-chain commitments. Local development uses the controlled settlement verifier. Browser history is scoped to the deployment and the source direction.

## Execute M→E Messages from a Static Mirror

Use approved deployment inputs for the Ethereum RPC endpoint, chain ID, Genesis execution hash, Dispatcher and Settlement proxy addresses and runtime code hashes, HistoryRegistry address, `network` and `instance`. The devnet saves this route as `static-wallet.json`. Each chain entry in the site configuration carries `instance.id`, `instance.domain`, `instance.bridgeVersion` and `instance.capacity`. Generate these fields from the same approved deployment. Version 1 is supported independently for each direction.

Pass the Metis source domain, bridge version and Epoch capacity to `bridgeTreeID`. The domain already commits to the Outbox instance and version. Use the same TreeID across Epochs. For source nonce `n`, select Epoch `floor(n / capacity)` and pass the original global nonce. The wallet checks the Accepted domain for both current and sealed roots.

```sh
node tools/bridge/static-wallet.mjs "$WALLET_ROUTE" "$STATIC_ORIGIN" "$TREE_ID" "$EPOCH" "$SOURCE_NONCE" "${WIDTH:-1}"
```

`STATIC_ORIGIN` serves the `v1/` layout. Check that manifests contain numeric `tileFormatVersion: 1` and tiles are served under `v1/tiles/1/`. A full file has 8,192 bytes. A partial file ending in `.p/N` has exactly `32 * N` bytes. Rebuild the development index and S3 publication from the same fresh source if they contain earlier encodings. Preserve formally published history and its original reader. Supply a known `rootRef` or use discovery. The client tries `latest.json`, `live.json`, other evidence for either identity and other covering roots. Switch mirrors or retry if none verifies. After a reorg reopen Activity to follow the original hash, canonical message Outcome and source payment status. Verify a replacement transaction before confirming another signature. No signature is repeated automatically.

The TypeScript SDK verifies the 192-byte RootRef, requested message and membership proof. For an uncached root it also checks the RootEvidence against the pinned Accepted record and any required historical opening. The on-chain first-proof digest covers the original proof bytes. The evidence ID covers the complete evidence object.

Use `prepareGenericSend` or `prepareAssetSend` from `@metisl2/sdk/wallet`, `prepareExecution` or `prepareCancellation` from `@metisl2/sdk/delivery`, and `prepareRefund` from `@metisl2/sdk/refund`. These functions return unsigned transactions. Verify the connected account and both deployments before signing. `transactionEffect` checks matching Dispatcher logs for the selected message. Pass the approved source Dispatcher as `sourceDispatcher` on the history route to `messageView`. Supply the current `account` and saved `attempts` with each action, sender and transaction hash. The returned view checks the current status and source debit, opens an eligible refund before offering it and checks the finalized state for confirmation. `observeAttempt` separates the matching effect in one transaction from the result or debit at the end of its block. A replaced attempt loses its previous effect.

For Go delivery, use `bridgeclient.Client` with the approved Genesis image, the Ethereum route file, an HTTP client and ordered static mirrors. Give the plan a context deadline and explicit request, catalog and Envelope budgets. A plan without a caller deadline has a 30-second deadline.

```go
client := bridgeclient.Client{
    Network: image, Route: routeFile, HTTP: httpClient,
    Mirrors: []*url.URL{primary, secondary},
    Limits: bridgeclient.Limits{StaticRequests: 512, CatalogPages: 12, EnvelopeBytes: 1 << 20},
}
terms := bridgeclient.Terms{Gas: gasLimit, MaxFeePerGas: feeCap, MaxPriorityFeePerGas: tipCap}
plan, err := client.PrepareExecution(ctx, []bridgeclient.Range{{StartNonce: first, Count: count}}, payer, terms, 0, false)
```

The client derives the source and tree from the image, splits Epochs in order, verifies membership and opens the exact root through the cache or an Accepted record. All ranges and mirrors share the request, catalog page and Envelope byte limits. `StaticRequests` counts static HTTP exchanges including Tile downloads and redirects. It excludes Ethereum RPC calls. Set a context deadline to bound the entire plan. Without one, the client applies a 30-second timeout. A cache hit needs no evidence object. An unavailable or invalid candidate can fall back within that budget. The first position requiring segment 33 returns `*bridgeclient.SplitRequired`. An individual segment can contain 257 or more messages within its Epoch. Fetch budgets, transaction size, gas and spending limits still apply. The SDK leaves the decision to send separate transactions to the caller.

To choose a specific immutable reference, set `RootRef` on each range. An exact range must fit in one Epoch. The client skips discovery for it and never substitutes a different root. For a batch, pass all ranges in the required execution order to one call. Leave `RootRef` zero only for ranges that should use discovery.

```go
ranges := []bridgeclient.Range{
    {StartNonce: first, Count: 1, RootRef: firstRef, Proof: &saved},
    {StartNonce: second, Count: 1, RootRef: secondRef},
}
plan, err := client.PrepareExecution(ctx, ranges, payer, terms, 0, false)
```

Here `saved` is the proof previously downloaded by `BuildRange` for that exact interval and reference. The planner verifies it again and derives MessageIDs from its Envelopes. With proofs for every interval and all roots cached by the Dispatcher, you can omit mirrors and set the static request and catalog limits to zero. Keep a positive Envelope byte limit. Ethereum RPC is still required. On a cache miss, provide a mirror and request budget to obtain the opening and Accepted record. A missing opening fails the whole plan.

Inspect `ChainID`, `Payer`, the confirmed account `Nonce`, `Terms`, `ExecutionBudget`, `BlockHash`, ordered `Ranges` and their MessageIDs, `To`, `Data` and `Simulation`. The Ethereum plan checks the confirmed balance against gas limit times fee cap. It has zero attached value and no Metis DA charge. Check pending wallet nonces before signing. Ordinary execution can skip members. Request `requireAll=true` to revert on any skip. A target revert always aborts the transaction. An optional gas floor raises the self-funded forwarding budget without changing the original message. Recheck the block and simulate the actual payment before signing. For a single asset cancellation call `client.PrepareCancellation(ctx, one, payer, terms)`, with `one.Count=1`. The exact-reference CLI uses `view.PrepareReference` and requires an approved `OpenExecutionView`. Close the view after use.

### Prepare wallet transactions on either chain

Create `wallet := bridgeclient.Wallet{Network: image, Ethereum: ethereumClient, Metis: metisClient}` with approved clients and a bounded context. Call `wallet.PrepareGenericSend(ctx, direction, payer, call, terms)` or `wallet.PrepareAssetSend(ctx, direction, payer, asset, terms)`. Review the source domain, version, principal, service fee, recipient, refund recipient and allowance. When `Approval` is true, review and submit only that approval, wait for inclusion and prepare the asset again. Review `Transaction`, `Payer`, `Block`, execution budget and any Metis DA charge separately. A simulated message ID can change when another append precedes yours. Resolve the actual ID from the source receipt.

For E→M construct `bridgeclient.AppliedClient{Wallet: wallet, Index: index, EnvelopeBytes: 1 << 20}` using a local Ethereum receipt index. Call its `PrepareExecution` or `PrepareCancellation` with the same arguments as the static client and omit `RootRef` and `Proof`. Catch the index up to the installed origin and retry if coverage is missing. An expired projection requires a fresh proof.

For either refund, pass a `bridgeclient.RefundRequest` containing the original `Direction`, `MessageID`, `SourceNonce` and `Envelope` to `wallet.PrepareRefund(ctx, payer, terms, request)`. For an Ethereum payment also set `Height` and `AcceptedID` to a record covering the cancellation. For a Metis payment the client reads the retained Applied origin. The client verifies the destination Dispatcher account and one result slot, then simulates the payment. Verify the original refund recipient and amount, recheck the payment chain and sign only the reviewed transaction. No RootRef or cancellation receipt is required.

### Read delivery controls in a client

Use the same deployment and a pinned canonical block hash on each chain. Verify the original envelope and its source domain before classifying a failure. A historical membership proof can remain valid while destination conditions change.

- Go clients can use `bridgeview.SendingPaused` on the source. Call `OutboxView.Messages` with the approved domain and source transaction hash. Select the message by ID and preserve its transaction index, block-wide log index and fee. Repeated payloads have distinct source positions. At the pinned destination call `DispatcherView.Delivery` or `DispatcherView.Inspect` with the source Outbox view, caller, proof readiness and `bridgeview.History`. Pass delivery or cancellation hashes in `Destination` and principal refund hashes in `Refunds` with the approved `SourceDispatcher`. The latter method reports actions, waits, result, debit and receipt attribution. Check `Outcome` or `Refunded` separately from `BlockEndResult` or `BlockEndDebit`. A recipient can still cancel a restricted pending asset. Retirement permits anyone to cancel eligible earlier positions. For multiple sequential checks at one pinned block, call `batch := view.NewDeliveryBatch()` and `batch.Delivery(ctx, msg)` for each message. Discard the batch before changing views or making a new spending decision. Refresh all observations after a reorganization.
- TypeScript clients can use `readSendingPaused`, `readMessageStatus` and `deliveryState` from `@metisl2/sdk/wallet`. Inspect `waiting` for the disabled ID, local pause or missing code and `retirement` for an eligible retirement. Refresh before signing. A read error leaves the result unknown.

## Run the standalone Executor

For proof publication, configure [`Proof.Store`](../../cmd/metis-executor/publication.md) with one S3 bucket, its region and an optional custom endpoint. Keep the adjacent `.publication` ledger with the index. On restart, use the same bucket and check that the AWS SDK still resolves the same region and endpoint, including any environment or profile overrides. Check `live.json` for current coverage and `latest.json` for independently verified permanent coverage. A reader may serve these objects over HTTP.

Initialize the [working account](working-accounts.md) once before enabling execution. Set `ProtocolVersion`, `Source`, `Dispatcher`, `DispatcherCodeHash` and `EpochCapacity` from the approved deployment. Use `L1OutboxInstanceID` and `L1BridgeVersion` for the source. The [worker configuration](../../cmd/metis-executor/transactions.md) describes signer permissions, gas, DA, daily and cumulative budgets and paid-revert recovery. Keep the account journal when rebuilding a queue.

For E→M Generic calls to a target awaiting deployment, operators can set `Indexed.NoCodeWaitSeconds` in the worker configuration. The default keeps retrying. A local `NoExecutableTarget` entry identifies the message and the Metis block where retries stopped. [Waiting for a Generic target to deploy](../../cmd/metis-executor/transactions.md#waiting-for-a-generic-target-to-deploy)

The AWS SDK default credential chain supplies runtime credentials for both KMS worker accounts and S3 publication. It supports temporary credentials from the environment, shared AWS profiles, and deployment roles. To use the current identity, run the command above directly. To use a named profile, run `AWS_PROFILE=executor go run ./cmd/metis-executor run --config run/service.json --permission run/permission.json`. The transaction key's region comes from `KMSKeyARN`. Object storage uses the region, bucket, and endpoint in the publication configuration.

## Index and inspect a deployment

`metis-executor index metis --db INDEX --network NETWORK --rpc METIS_RPC` reads installed Metis receipts. `metis-executor index ethereum --db INDEX --network NETWORK --execution ETHEREUM_RPC --beacon BEACON_URL` verifies finalized Ethereum history. Stop the writer before using offline commands. Check both cursors with `metis-executor status --db INDEX`.

Use `metis-executor index message --db INDEX --message-id ID` to look up the source envelope, domain, nonce and receipt. Supply the 32-byte ID from the source event. Match the receipt’s block hash, transaction hash and block-wide log index to identify the exact append if one transaction sent several messages. FeeVersion and FeeAmount record the source service charge in native base units. The fee is separate from both the envelope and the delivery transaction’s network fees. A missing entry requires checking source coverage and restoring the verified history before retrying.

Run `metis-executor proof applied --db INDEX` to list unresolved first-proof digests. Direct calls retain their proof bytes automatically. For a nested transaction, extract the raw root proof from a verified trace and run `metis-executor proof applied --db INDEX --digest HASH --restore PROOF.bin`. A mismatched digest leaves the obligation open. Use the same command without `--restore` to read the retained hexadecimal bytes. Repeat the list command until the page is empty.

Use the Genesis Hub and Dispatcher addresses and proxy runtime code hashes for all historical blocks. After an authorized upgrade, compare the implementation and governance changes with the [deployment audit record](l1-deployment.md). Verify the prior checkpoint, counts, registrations and pending messages under the same proxy bindings before resuming. A changed proxy, mismatched code or inconsistent business storage requires investigation. Preserve the last verified cursor. The indexer and wallets accept compatible upgrades without changing Genesis. Upgrade governance is responsible for code, dependencies, permissions, historical storage and business compatibility.

Use `metis-da settlement verify-registration --work DEPLOYMENT --checkpoint-id CHECKPOINT_ID --accepted-id ACCEPTED_ID` to verify [native evidence](da-settlement.md#native-registration-evidence) for a specific record offline. Use `metis-executor proof open` to read a published static proof. For each historical height retain the record’s own `ProofConfigHash`. A newer proof path never supplies a value for an earlier record.

### Rehearse a compatible upgrade locally

With the [local L1 dependencies](l1-deployment.md) and the AWS CLI installed, run `make bootstrap-nextest contracts-build`, then `bash tools/da/settlement-live.sh bridge`. The script checks that a stable cargo-nextest release is available before preparing the local network. If the check fails, rerun `make bootstrap-nextest` and verify with `bash tools/nextest.sh --check`. Use the printed `build/settlement.*` directory. This isolated test uses development keys and the development verifier.

The local bridge steps, receiver activation, compatible upgrades, origin eviction and static wallet deliveries submit on `el0` and read independently from `el1`. Before a dependent transaction, the scripts wait up to 180 seconds for both clients to report success for the submitted hash in the same block. They then read both receipts again in parallel to catch a reorg during the wait.

If a receipt disappears, execution fails or the clients disagree, the script stops and reports the transaction hash and the affected client or conflicting blocks. Compare `eth_getTransactionReceipt` on the two endpoints in `sources.json` and check their sync status before retrying. Settlement and finality still require their own proofs.

If activation stopped after inclusion, leave the original network running and set `WORK` to its retained `build/settlement.*` directory. Check that `sources.json` still points to that network and keep `first.accepted.json` unchanged. From the repository root, rerun only the activation step.

```sh
node tools/bridge/enable-l1-receive.mjs "$WORK" first
```

The command finds the mined `GenericPrepared` event on `el0`, checks both receipts against its transaction and block, and verifies the signer and calldata before saving `l1-receive.json`. A lagging `el1` alone never triggers another activation transaction. Running `settlement-live.sh bridge` again creates a new network.

1. Compare `settlement-deployment/addresses.json` and `bridge-deployment/addresses.json` with `source/manifest.json`. The deployment records include implementation and ProxyAdmin details. Genesis binds the proxy addresses and runtime hashes.
2. Review `upgrade-HistoryRegistry.json`, `upgrade-Settlement.json`, `upgrade-Dispatcher.json` and `upgrade-Hub.json`. Each upgrade replays the approved initialization code at a fresh implementation address. The business owner’s simulation must fail. The governance transaction must preserve the proxy code hash and the recorded business state.
3. Check `proxy-upgrade-history.log` and `static-wallet-result.json`. The earlier record must authenticate after the upgrade, the uncached root must open on the first delivery, and a replay must leave the outcome and payout unchanged. Compare the Hub’s earlier root with `cache-vector.json` and the later applied origin.
4. Inspect `alternate-branches.json` under `schedule`. This separate Anvil fork appends two future versions on the same Settlement proxy and exercises first use of the V1 root after the V3 boundary. Run `bash tools/da/settlement-live.sh asset` for the corresponding principal check in `asset-return-branches.json`. Run `forge test --offline --root contracts --match-test testFirstP1ConsumptionAfterP2Acceptance` to rehearse V2 acceptance followed by the first use of a V1 root and a second, previously cached root. Verify both transfers occur exactly once in [the recorded results](../plans/m6.md#controlled-two-way-generic). Production upgrades require their own implementation and proof approvals.

<a id="verify-metis-backing-at-a-historical-checkpoint"></a>

### Verify bridge solvency at a historical checkpoint

For a controlled deployment use `make bootstrap-nextest contracts-build` and one of the local bridge scenarios in `bash tools/da/settlement-live.sh`. Set `WORK` to the resulting deployment directory. Before enabling the first send path the development run captures `native-backing.json`, `native-backing.openings.json` and `native-backing.receipts.json.gz`. Keep the matching Genesis, `bridge-deployment/addresses.json`, Accepted and registration inputs. At the opening block the tool checks six Ethereum proxy runtimes against Genesis. It authenticates each ERC-1967 implementation slot and implementation runtime against the approved deployment. Use `generic` for the first Generic checkpoint and `asset`, `eth` or `metis` for the corresponding asset bootstrap. Repeat offline with the same artifacts.

```sh
node tools/bridge/native-backing.mjs "$WORK" --offline metis
```

For ongoing accounting, set `ARCHIVE` to a stopped archive directory with an authenticated local history through H and the matching `metis-node` binary beside it. In the controlled scenario use `bridge-snapshot.*/archive` under the deployment directory. Set `L2_RPC` to a separate archive endpoint that retains the full block history and receipts. Ethereum's archive endpoint is `el1` in `sources.json`. The source checkout, Go toolchain, JS dependencies and matching contract artifacts are required. Choose an available range such as `asset-enabled`, `asset-minted`, `asset-return` or `asset-refunded`. Obtain `REGISTERED_CHECKPOINT_ID` independently from the approved HistoryRegistry for this cut.

```sh
RANGE=asset-return
node tools/bridge/metis-solvency.mjs "$WORK" "$L2_RPC" "$RANGE" "$ARCHIVE"
node tools/bridge/metis-solvency.mjs "$WORK" --offline "$RANGE" "$ARCHIVE" "$REGISTERED_CHECKPOINT_ID"
```

Keep `source/`, `bridge.json`, `route.json`, `accepted-finality/` and the range's `.accepted.json`, `.solvency.json`, `.solvency-ethereum.json.gz`, `.solvency-metis.json.gz` and `.solvency-openings.json` files. The offline check reopens the archived headers, block receipts and Ethereum proofs. It regenerates the [snapshot inventory](full-and-archive.md#start-a-node-from-a-finalized-snapshot) at the exact Accepted state. Check that the online and offline reports match. The earliest available authenticated Ethereum block covering this record must still have H as its latest Accepted height.

The built-in storage layouts apply only to the controlled development tokens and dedicated Escrow. For other deployments set `METIS_ASSET_LAYOUTS` to an independently approved JSON file for both runs. Its `L1Hash` must equal the finalized block hash. Under `Tokens`, use lowercase Ethereum addresses, with the zero address for ETH. Each entry needs an integer `Excluded` amount for balances unavailable to this bridge. For every ERC20, including METIS, supply the approved `CodeHash` and the exact 32-byte `EscrowBalanceSlot` key before trie hashing. A proxy runtime alone cannot establish a token's behavior. Approve its implementation, balance semantics, issuance and permissions separately. Unsupported layouts require independent evidence before use.

Inspect `assets` per underlying in smallest units. `B` uses attributable custody and, for ordinary ERC20, the smaller of custody and the locked book balance. `R` includes every distinct representation, including unapproved inherited tokens. Native METIS includes all EL balances outside Reserve plus consensus custody. Disabled messages and cancelled transfers awaiting a refund stay in `P_EM` or `P_ME` until actual payment. A `solvent` result requires every margin to be nonnegative. For Legacy, verify the frozen controller and approval tree against the installed network. Each registered inherited C must match its original approval, including the funding and settlement evidence. A later generation absent from the frozen set yields `unconfirmed` even when the original token is reserved. Preserve the original cut and obtain the protected upgrade and new admission evidence for a separate audit. Both registries must include each approved generation of an active underlying. Each chain’s receipts must show those registrations before the first route activation on that chain. A measured shortfall returns `deficit`. Incomplete evidence or inconsistent messages return `unconfirmed`. Both failures exit nonzero. Retain the last verified cut with its original identifiers and resolve the discrepancy before activation.

For a migration, compare `legacy.inherited` against every original contract, including zero supply and unapproved balances. The report verifies both Registry reservations, replays source closures in order and compares each final route word with authenticated storage. Inspect `deposits` and `withdrawals` per contract. Each entry gives the commitment, status (0 Disabled, 1 Enabled, 2 Closed, 3 Paused) and cutoff. An empty list has no registration on that source. A solvent balance can coexist with a paused or pending route. For [cutover acceptance](../legacy-cutover.md#continuity-by-asset), verify a matching Enabled route in each direction, global pause flags, receiver readiness and actual payments.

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

To enable E→M spending, initialize the working account once and append `--permission /config/permission.json` to the container command. Without permission the worker only observes the account. For [Prepared worker tasks](../../cmd/metis-executor/transactions.md), generate the execution call without `--gas-floor` or `--require-all`. Both options are available for self-funded delivery.

For automatic publication, point `Proof.EvidenceWork` at the shared working directory. Keep the [T21 collector](da-settlement.md#native-registration-evidence) running. The Executor reads the canonical CL/EL pair for live coverage and independently verifies the native evidence for the permanent queue. See the [publication guide](../../cmd/metis-executor/publication.md) for restart and repair.

When using a shared AWS profile, mount its files read-only and make them readable by the container user. Set `AWS_PROFILE` and point `AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE` to the mounted files inside the container. [Local image builds](../development.md#docker-images)

## Recover an E→M Reserve Incident

Set `ReserveDirectory` to the persistent incident directory shared across working-account rotations on the target deployment. When a native principal release reports insufficient reserve, list the affected mappings and amounts. After replenishing the reserve, supply the exact key printed by the list command.

```sh
go run ./cmd/metis-executor reserve list --config operator.json
go run ./cmd/metis-executor reserve recover "$INCIDENT_KEY" --config operator.json
```

Recovery checks the target chain, dispatcher, installed head, current statuses, mapping and available principal. A failed check leaves the incident open. After successful recovery the normal scheduler checks the same prerequisites again before authorizing delivery.

## Cancel and refund principal

Before retirement only the original destination recipient may cancel a pending asset. Connect that wallet and choose **Review cancellation**, then **Cancel transfer**. Verify the source refund address and amount. Delivery can win the race. After a proven retirement anyone can cancel an eligible earlier message. A successful cancellation emits `AssetCancelled`. When an authenticated anchor covers that result, anyone can choose **Refund principal** on the source chain. Only the original refund recipient receives the principal. Keep the source transaction and both destination and refund receipts.

For command-line operation, set `ROUTE` to the approved `wallet-route.json` with current RPC endpoints and contract identities. Use base units, the registered commitment and the source nonce from the selected log. These examples print unsigned transactions.

```sh
node tools/bridge/prepare-send.mjs "$ROUTE" e2m asset "$COMMITMENT" "$ACCOUNT" "$AMOUNT" "$RECIPIENT" "$REFUND_ADDRESS"
node tools/bridge/prepare-send.mjs "$ROUTE" m2e "$TARGET" "$DATA" "$TARGET_GAS"
node tools/bridge/prepare-execution.mjs "$ROUTE" e2m "$NONCE" "$ORIGIN_ID" --gas-floor "$GAS" --require-all
node tools/bridge/prepare-execution.mjs "$ROUTE" m2e "$NONCE" "$HEIGHT" "$ACCEPTED_ID" --cancel "$ACCOUNT"
```

Use either direction for both send forms. If an approval is returned, review and sign it first, wait for its receipt and rerun the quote. For execution or cancellation use an applied origin ID for deposits and an Accepted height and ID for withdrawals. For a cached root either direction may substitute `cached "$SOURCE_BLOCK_HASH"` for the anchor. Omit `--cancel` for delivery. Use `--require-all` when a skip must revert the whole delivery. Validate the returned root and count, then simulate the exact destination transaction with the paying account and final fee parameters.

`node tools/bridge/prepare-refund.mjs "$ROUTE" e2m "$MESSAGE_ID" "$HEIGHT" "$ACCEPTED_ID"` checks the Metis destination state against the specified Accepted record. For the reverse direction, use `m2e "$MESSAGE_ID" "$ORIGIN_ID"` to check Ethereum destination state. Both forms accept a verified refund index directory as the final argument. When eligible, the wallet returns a transaction that any account can submit. The contract pays the principal to the recipient fixed by the source message.

See the controlled deployment and message and asset reproduction steps in [M6](../plans/m6.md#acceptance-evidence) and [M7](../plans/m7.md#acceptance-evidence).
