# Bidirectional Bridge and Executor

For a local transfer, [start the browser devnet](#use-the-bridge-in-a-browser) and track the source transaction in Activity. To investigate a deployment, [inspect the index](#index-and-inspect-a-deployment) before choosing [reserve recovery](#recover-an-em-reserve-incident) or [fee claims and refunds](#claim-execution-fees-and-refund-principal).

## Use the bridge in a browser

Run the local site and its two chains from the repository root. The first start builds the approved Genesis, funds the bridge and activates its routes. Allow the setup to finish before connecting a wallet. The signing nodes collect L1 finality in process. Route activation waits for both Sequencers to report the required applied L1 origin. For a fresh acceptance deployment alongside existing data, set `METIS_BRIDGE_WORK` to a new repository-relative directory and `COMPOSE_PROJECT_NAME` to a fresh lowercase Docker Compose project name. Use the same settings for subsequent commands that target that deployment.

```sh
make bootstrap-js bootstrap-contracts
make bridge-devnet-up
make bridge-devnet-status
make bridge-devnet-fund ADDRESS=0xYourWalletAddress
```

Open the site URL printed by the startup command. Connect an injected Ethereum wallet and select a deployment. The funding command transfers local Ethereum gas, Metis gas and development tokens to the specified address. The ETH and ERC20 deposits create their spendable representations on Metis. Stop the services with `make bridge-devnet-down`. Starting the same deployment again reuses its chain data, executor journals and proof stores.

- **Deposit.** Choose an asset, amount and destination recipient. For tokens, review the exact allowance for the L1 Escrow, wait for its receipt, then review the send. The configured worker normally delivers the message on Metis. Anyone with the envelope and proof may also submit to the L2 Dispatcher and pay the Metis transaction fees. Read `outcomes(messageID)` first. A nonzero value is terminal. If another transaction lands first, valid duplicate delivery succeeds and skips that message. The Fee Ledger Owner can claim the source fee once as L2ETH.
- **Withdraw.** Select Withdraw, switch to Metis and confirm the source transaction. Token allowances on this side go to the Outbox. Open the transaction under Activity. When a verified proof is available, switch to Ethereum. If prompted, authenticate finality, wait for its receipt, then execute. Keep ETH on Ethereum for both operations.
- **Contract messages.** Open Messages, choose a direction, and enter the target contract, calldata and gas limit. The ABI form accepts a pasted JSON ABI or the configured explorer's verified ABI for the target chain and address. Supply tuples and arrays as ordered JSON arrays and quote large integers inside JSON. Choose the target execution gas within the source Outbox maximum shown by the wallet. The displayed service fee uses the selected budget. Size the budget for the target’s first write with an empty state-gas reservoir. New controlled deployments permit up to 160,000 for standard ERC-20 callbacks. Check the actual token if it implements additional logic. Review the destination Caller and the zero call value. The target Dispatcher records either success or permanent call failure.
- **Generic delivery on Ethereum.** The wallet uses `executeGenericOrRevert` and simulates the final account, calldata, gas limit and fee terms. A waiting or failed call leaves this transaction unsigned. If execution conditions change after signing, an included revert costs Ethereum gas and leaves the message available unless someone else already consumed it. Activity retains the reverted transaction hash across reloads. Reopen the message to review a retry when it is eligible. Other submitters can use ordinary public delivery and commit a permanent target failure. The CALL success bit determines success, including when a token returns an ABI boolean of false.
- **Direct precompile targets.** Both source Outboxes accept these messages and charge the quoted service fee. On the current deployment a precompile with empty bytecode stays pending at the destination.
- **Recovery and refunds.** The app records the source transaction hash when the wallet submits it. Import that hash in Activity on any device using the same deployment and direction. Choose the individual message if the receipt contains more than one. For a retired asset route, the app checks for a refund entitlement against authenticated destination state. Once eligible, anyone can submit the source-chain refund, which pays the recipient fixed at send time. For assets sent by this app, that address is the original sender.

The review dialog separates principal, service fee, execution fee budget and the Metis DA estimate. Changing account, amount, recipient or deployment requires a fresh review. A successful source receipt means the bridge accepted the message. Message details use the destination Dispatcher outcome to report delivery and the source Dispatcher paid bit to report a refund.

### Track a submitted message

To locate an individual message, run `make bridge-devnet-status MESSAGE_ID=0x…` using its full ID from Activity. The output includes the source receipt, nonce, destination outcome and next stage. For deposits it checks the installed L1 origin and executor delivery. For withdrawals it compares the source execution block to the accepted settlement height and opens the published proof to distinguish authentication from execution. The command also recognizes a retired route's refund entitlement and payment.

The local Ethereum minimal preset uses 128-second sync committee periods. If the entire network is offline across several periods, validators may produce no signed committee updates for the gap. A signing node's L1 collector then reports `missing committee update` and cannot authenticate newer history from its stored checkpoint. Preserve that deployment and its wallet records. A fresh local deployment has its own Genesis and separate assets. Keeping the Ethereum validators online preserves continuity for longer interruptions of the bridge workers.

## Host the static site

```sh
pnpm install --frozen-lockfile
pnpm --filter @metisl2/bridge-spa build
node tools/bridge/site-config.mjs "$WORK" "$L1_RPC" "$L2_RPC" "$MIRROR" eth metis asset > build/bridge-spa/bridge-config.json
```

Serve the contents of `build/bridge-spa/` with a static HTTP server. The generator reads approved fresh deployment artifacts, checks both RPC genesis block hashes and emits only public configuration. List the asset kinds active on that deployment. To serve several deployments, concatenate their entries in the top-level `pairs` array. Each entry declares both chains and bridge instances, Outbox domains and epoch capacities, asset ID/version pairs, the approved settlement/finality route and the public proof origin. Use the generated file as the schema example; the executable schema is in [config.ts](../../bridge-spa/src/config.ts).

Set `BRIDGE_PUBLIC_L1_RPC`, `BRIDGE_PUBLIC_L2_RPC` and `BRIDGE_PUBLIC_MIRROR` to override the browser-facing endpoints independently of the RPCs used for generating the configuration. Use same-origin paths or endpoints that permit the site origin. Direct the Metis RPC to a node that supports transaction submission and `metis_estimateTransactionFees`. Optional `l1.explorerApi` and `l2.explorerApi` URLs accept a `contract/getabi` query. Deployments requiring a private API key can expose a same-origin relay that inserts the key on the server.

The configuration and the configured chain read endpoints are supplied by the site operator. The proof mirror supplies data for the SDK to verify against the approved route and on-chain commitments. Local development uses the controlled settlement verifier. Browser history is scoped to the deployment and the source direction.

## Execute M→E Messages from a Static Mirror

The wallet reads the Ethereum RPC endpoint, chain ID, Genesis execution block hash, Dispatcher, Finality, HistoryRegistry, and Settlement addresses, and the network, instance, and Settlement Profile identities from approved deployment configuration. The devnet saves this configuration as `static-wallet.json`. The tree identity is derived from the source domain, Outbox instance, commitment version, and Epoch capacity. For execution spanning instances, the wallet configuration must also include the approved predecessor and successor source domains and the execution height of the cutover.

```sh
node tools/bridge/static-wallet.mjs "$WALLET_ROUTE" "$STATIC_ORIGIN" "$TREE_ID" "$EPOCH" "$SOURCE_NONCE" "${WIDTH:-1}"
```

`STATIC_ORIGIN` points to an HTTP directory that serves `v1/` objects directly. For one range, `rootRef` identifies the historical root and evidence. For multiple ranges, use `rootRefs`. The `transactions` array lists the target address, calldata, and amount in dependency order. If the destination chain has yet to register finality for that Accepted record, first sign `authenticateAcceptedFinality` and wait for a successful receipt. Run the same command again to simulate and sign `execute`. A root that has already been authenticated can be used directly. For consecutive messages in one Epoch, specify WIDTH to build one `executeRange` transaction. For multiple ranges, pass `--ranges ranges.json` in place of the tree, Epoch, and nonce arguments. The JSON array lists each range's `tree`, `epoch`, `nonce`, and `width` in execution order and encodes integers as decimal strings. The user pays Ethereum gas. The SDK verifies the message leaf, root, historical MPT proof, and authentication materials. The Ethereum contracts validate finality, message authorization, and terminal state.

## Run the standalone Executor

Initialize the [working account](working-accounts.md) once before enabling execution. Start the standalone Executor with `go run ./cmd/metis-executor run --config run/service.json --permission run/permission.json`. Proof publication and E→M workers can run independently or in one deployment. Configure the E→M worker’s sender and signer locally. Stop signing or withdraw access to the signer when retiring a worker. Query runtime status and the durable ledger by direction. [Service Configuration and Recovery](../../cmd/metis-executor/publication.md) / [Transactions and Budgets](../../cmd/metis-executor/transactions.md) / [M7 Acceptance Matrix](../plans/m7.md#acceptance-evidence)

For E→M Generic calls to a target awaiting deployment, operators can set `Indexed.NoCodeWaitSeconds` in the worker configuration. The default keeps retrying. A local `NoExecutableTarget` entry identifies the message and the Metis block where retries stopped. [Waiting for a Generic target to deploy](../../cmd/metis-executor/transactions.md#waiting-for-a-generic-target-to-deploy)

The AWS SDK default credential chain supplies runtime credentials for both KMS worker accounts and S3 publication. It supports temporary credentials from the environment, shared AWS profiles, and deployment roles. To use the current identity, run the command above directly. To use a named profile, run `AWS_PROFILE=executor go run ./cmd/metis-executor run --config run/service.json --permission run/permission.json`. The transaction key's region comes from `KMSKeyARN`. Object storage uses the region, bucket, and endpoint in the publication configuration.

## Index and inspect a deployment

`metis-executor index metis --db INDEX --network NETWORK --rpc METIS_RPC` reads the installed Metis Outbox from a verified node. `metis-executor index ethereum --db INDEX --network NETWORK --beacon BEACON_API --execution EXECUTION_RPC --l1-through NUMBER` waits for the index to cover the selected Ethereum execution height under Beacon finality. Use the same closed index with `metis-executor status --db INDEX` or `metis-executor refund-candidate --db INDEX --message-id MESSAGE_ID`.

`metis-executor proof verify-registration --work DEPLOYMENT --checkpoint-id CHECKPOINT_ID` checks the registered storage value at a verified Beacon-finalized execution block. `proof open` reads an opening from the published static proof objects.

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

For automatic publication, point `Proof.EvidenceWork` at the shared writable evidence directory under `/data`. Run the independent T21 producer against that directory. The Executor verifies its notifications and stages RootRef jobs in `Proof.Inbox`.

When using a shared AWS profile, mount its files read-only and make them readable by the container user. Set `AWS_PROFILE` and point `AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE` to the mounted files inside the container. [Local image builds](../development.md#docker-images)

## Recover an E→M Reserve Incident

Set `ReserveDirectory` to the persistent incident directory shared across working-account rotations on the target deployment. When a native principal release reports insufficient reserve, list the affected mappings and amounts. After replenishing the reserve, supply the exact key printed by the list command.

```sh
go run ./cmd/metis-executor reserve list --config operator.json
go run ./cmd/metis-executor reserve recover "$INCIDENT_KEY" --config operator.json
```

Recovery checks the target chain, dispatcher, installed head, current outcomes, mapping and available principal. A failed check leaves the incident open. After successful recovery the normal scheduler checks the same prerequisites again before authorizing delivery.

## Claim Execution Fees and Refund Principal

`node tools/bridge/prepare-claim.mjs "$METIS_RPC" latest "$RECIPIENT" [AMOUNT_WEI]` reads the Owner and claimable amount directly from `L2FeeLedger` at the same execution block. It returns the transaction to sign and the block hash. Omit the amount to claim the entire balance. Public submissions continue to accrue fees when a worker changes or goes offline. Once ownership transfers, the new Owner can claim all pending fees.

`node tools/bridge/prepare-refund.mjs "$ROUTE" e2m "$MESSAGE_ID" "$HEIGHT" "$ACCEPTED_ID"` checks the Metis destination state against the specified Accepted record. For the reverse direction, use `m2e "$MESSAGE_ID" "$ORIGIN_ID"` to check Ethereum destination state. Both forms accept a verified refund index directory as the final argument. When eligible, the wallet returns a transaction that any account can submit. The contract pays the principal to the recipient fixed by the source message.

See the controlled deployment and message and asset reproduction steps in [M6](../plans/m6.md#acceptance-evidence) and [M7](../plans/m7.md#acceptance-evidence).

The L2 Dispatcher binds the Ethereum Hub implementation at Genesis. The repository upgrade command refuses online Hub replacement, including when sending is paused. Use the receiver upgrade exercise for L1 Dispatcher upgrades.
