# Genesis and Local Ethereum L1

Set `ProtocolVersion` to the numeric initial version (`1` for this release) in the fresh or migration manifest. The Genesis manifest requires `Economics.KeyRevealTimeout` in consensus heights and `KeyRevealDAFeeWei` as a hexadecimal Wei quantity. The development manifest uses 256 heights and `0x77000` Wei. Set the deployment price explicitly, including `"0x0"` if no DA fee is needed.

For a cold start set `"Sequencers": []` explicitly. Omission and null fail validation. Allocate the supply previously backing any removed initial members to the intended liquid recipient in the approved manifest. Check total supply before generating Genesis. Assign Sequencers permanent indices from zero in manifest order. The Validator has no member index. Set `BidBalanceGwei` for every Sequencer, including zero. Budget the sum of bidding balances separately from Bond, unpaid principal and the reward pool. Each Fresh initial Bond must meet `MinBondGwei`. Supply a positive `MaxBidGwei`. Set `Economics.SlashBPS` explicitly in both fresh and migration manifests. Use an integer from zero through 10,000. To disable the Bond deduction while preserving the Bid charge and restriction, write `"SlashBPS": 0`. Missing or null values prevent generation and restart. Set `MaxBondGwei` strictly above `MinBondGwei` and specify `MaxBondBoostBPS` in the range 0–2,000. The cap limits the auction boost. An eligible Sequencer with no bidding principal may bid zero.

For a new network, [reproduce the Genesis package](#build-fresh-genesis-offline) before distributing it to [node operators](full-and-archive.md#startup-and-synchronization). For a nonzero-height legacy import, follow [migration publication and installation](#publish-and-install-a-legacy-migration) and the [cutover gates](../legacy-cutover.md). For a development Ethereum source, [start local L1](#start-local-ethereum-l1) and then [synchronize the source](#l1-source-synchronization-and-the-public-publication-plan).

## Build Fresh Genesis Offline

A fresh network package contains `manifest.json`, `authority.json`, `evidence.json`, `execution.l2state`, and the approved `commitments.json`. The Hub runtime comes from the execution dump. An obsolete activation field fails manifest decoding. Distribute these files together.

Use the node binary and Solidity sources from the same approved revision. V1 rules are compiled into the client. When preparing a release, [check the exported rules and compiled runtime hashes](../development.md#export-and-verify-v1-rules) before distributing the artifacts. Build the Solidity artifacts with the locked dependencies. Copy the compiler output to the Genesis producer. The producer can run the node binary in a directory containing only the precompiled artifacts and the network inputs. From the repository root, reproduce the approved development package in a separate directory.

```sh
make contracts-build
mkdir -p build
work=$(mktemp -d build/genesis-producer.XXXXXX)
go build -o "$work/metis-node" ./cmd/metis-node
cp -R contracts/out "$work/artifacts"
mkdir "$work/network" "$work/empty-path"
cp spec/genesis/manifest.json spec/genesis/authority.json spec/genesis/evidence.json "$work/network/"
(
  cd "$work"
  PATH="$PWD/empty-path" ./metis-node genesis generate --network network --artifacts artifacts > candidate.json
  ./metis-node genesis build --network network > reconstructed.json
  cmp candidate.json reconstructed.json
)
cmp "$work/network/execution.l2state" spec/genesis/execution.l2state
jq -e --slurpfile candidate "$work/candidate.json" '. == $candidate[0]' spec/genesis/commitments.json
```

For this repository fixture, both `cmp` commands should exit successfully and the final `jq` comparison should print `true`. The generated `candidate.json` is the producer's output. Keep the independently approved commitments with the network package that operators use as `SOURCE`.

`generate` authenticates the L1 anchor, executes precompiled constructors in the embedded EVM and checks their runtimes. It publishes the verified execution state and prints candidate commitments. For a new network, independently review the manifest, L1 evidence and reproduced commitments before publishing the approved values as `commitments.json`. The development fixture derives role addresses and signing identities from local development scalars 1–9.

Operators can use the node binary and a copy of the approved package in a clean directory. `build` recomputes the four candidate commitments. `init` verifies approval and installs the databases atomically under a new data directory. Standalone Full and Archive startup can install fresh Genesis directly from the approved package. `db verify` checks the installed initial state. Use `genesis inspect records` to export CL SSZ preimages, keys, object roots and membership proofs. [Genesis Build and Startup Specification](../design/protocol/governance.md#551-independent-genesis-and-initial-roles)

```sh
metis-node genesis build --network NETWORK
metis-node init --network NETWORK --datadir DATA
metis-node db verify --network NETWORK --datadir DATA
```

### Check the protocol schedule

Before deployment or restart, inspect the schedule in the exact client binary that will run. Set `SOURCE` to the approved network directory.

```sh
metis-node genesis inspect protocol-schedule --network "$SOURCE"
```

The development package prints `{"initialProtocolVersion":1,"upgrades":[]}`. Each approved upgrade has a `timestamp` in Unix seconds as a decimal string and a numeric `version`. The new version applies at that timestamp, including an Open signed one second earlier whose execution time reaches the boundary. The client selects its built-in schedule after verifying the network instance and GenesisBlockID. Keep the original Genesis commitments and execution configuration unchanged.

For a target release, set `PREVIOUS` to the independently approved `upgrades.json` for this Genesis and `RELEASE_TIME` to the release timestamp in Unix seconds. For first registration use the approved initial identity with an explicit empty `Upgrades` array. Run both checks together.

```sh
metis-node genesis inspect protocol-schedule --network "$SOURCE" \
  --previous-registration "$PREVIOUS" --release-time "$RELEASE_TIME"
```

This prints the built-in schedule only after checking the registered Genesis, exact prior prefix and future activation of every addition. It fails for an unregistered development network. Neither argument changes the running schedule.

Compare the complete output with the approved release. A new schedule must retain the entire previous list in order, including pending activations. Only future entries can be appended. For a target network confirm the registered identity and the [deployed Settlement configuration](l1-deployment.md). Coordinate the client, execution, proof and L1 updates before a prebuilt Open can reach activation. An older binary may lack the new schedule entirely. If signed or installed history conflicts with the new schedule, preserve the databases, signing intents, original signatures and locks. Stop affected work and reconcile the exact height, Attempt, execution time and versions before restarting.

### Capture Ethereum Genesis evidence

To recapture evidence, run a local Gloas/Amsterdam PoS network with a Beacon node serving the light client API and a reference CL/EL pair that verifies finality and execution independently. Choose an independent trusted checkpoint for the new instance. Record the actual execution Genesis hash, chain configuration, Beacon Genesis and preset in the source authority file. Both reference chains must use Gloas from epoch 0 and Amsterdam from execution block 0. Local chains with a delayed fork are unsupported. The [Hoodi field procedure](../release.md#hoodi-on-site-acceptance) has its own pinned network and trusted checkpoint requirements. Start with a new data directory and Compose project. Keep previous volumes separate and regenerate the source evidence, commitments and signed records together. The capture tool verifies the network of both pairs, checks the same finalized Beacon header’s non-optimistic status and verifies its execution block on the reference nodes, and writes the output file after offline verification succeeds. Each capture may produce a new valid Anchor.

```sh
node tools/genesis/capture.mjs "$NETWORK/authority.json" "$BEACON" "$EXECUTION" \
  "$REFERENCE_BEACON" "$REFERENCE_EXECUTION" "$NETWORK/evidence.json"
go run ./cmd/metis-node genesis authenticate --network "$NETWORK"
```

### Initialize native signing roles

Each Genesis operator prepares an ML-DSA-65 key and a proof for the exact network instance, role, owner and beneficiary. Copy the generated `Algorithm` and `PublicKey` into the role’s `Algorithm` and `Key` fields in the manifest. Set that role's `ProofOfPossession` to the proof. Use `--role validator` without `--index` or `--owner`. For each Sequencer use `--role sequencer` with its nonzero Owner and explicit permanent index. Indices start at zero in manifest order.

```sh
make metis-key-build
build/metis-key generate --algorithm ml-dsa-65 --key-file operator.key --password-file "$password_file"
build/metis-key native public --instance "$instance" --key-file operator.key --password-file "$password_file" > operator-public.json
build/metis-key native genesis-proof --role validator --instance "$instance" --key-file operator.key --password-file "$password_file" --beneficiary "$validator_beneficiary"
build/metis-key native genesis-proof --role sequencer --instance "$instance" --key-file sequencer.key --password-file "$sequencer_password_file" --index 0 --owner "$owner" --beneficiary "$sequencer_beneficiary"
```

The standalone generator defaults to Standard and accepts `--light` for the explicit lower-cost profile. Its KeyID identifies a V1 file's key. Read the network-scoped consensus KeyID with `metis-key native public`. For a separately provisioned AWS KMS key of type `ML_DSA_65`, supply `--kms-key-arn "$key_arn"` to `public`, `genesis-proof` and `reveal` in place of the file and password flags. The application needs `kms:GetPublicKey` for identity checks and `kms:Sign` for proofs. Reuse an existing V1 file directly. For a role with a pre-V1 key, prepare a V1 file for the same key using the V1 library, or follow the role rotation procedure to register a new key. Preserve the signing journal. [Metis Keystore V1](../design/keystore-v1.md)

After Genesis, creation, appointment and rotation use the pending RequestHub sequence and its dedicated proof. [Role rotation procedure](devnet.md#validator-and-sequencer-signing-keys)

## Publish and install a legacy migration

Check the four [funding classes](../design/protocol/legacy.md) against the approved source debits. Supply an explicit permanent index even for member 0. Each positive BidBalance needs its own allocation. Keep unpaid principal IDs, recipients and maturity times. Exclude historical reward claims and account for every Wei.

After offline finalize, place the frozen `source.l2state`, indexed `baseline.l2state`, sealed `target-state/`, and approved manifest, delta, L1 evidence and commitments in the candidate directory. The network producer runs the first command. Node operators run the remaining commands against the published directory.

```sh
metis-node genesis publish-migration --network CANDIDATE --output NETWORK --artifacts contracts/out
metis-node init --network NETWORK --datadir DATA --artifacts contracts/out
metis-node db verify --network NETWORK --datadir DATA --artifacts contracts/out
```

Publication checks both streams against the approved frozen block and historical state root, verifies the baseline final root, and checks the sealed target against the approved changes and Genesis commitments. Installation uses the published target state. After verifying the installed databases, point `metis-node run` at that data directory and the approved network directory. [Offline migration delivery format](../design/protocol/legacy.md#offline-migration-delivery-format)

## Start Local Ethereum L1

Install Docker Compose, Go, Bash, curl, jq, OpenSSL, Node.js and pnpm. Run `make bootstrap-js` before starting L1. Startup derives the local fee recipient before importing validator keys or starting services. Live contract tests also need Foundry and the contract dependencies installed by `make bootstrap`.

All local networks use `minimal` with Amsterdam and Gloas active at genesis. The [Compose configuration](../../tools/l1/compose.yaml) connects two execution peers and two Beacon peers. Each Beacon node uses its own execution engine. Both pairs sign and propose on one chain.

| Loopback endpoints in `sources.json` | Execution | Beacon and validator | Validator service | Regular keys |
| --- | --- | --- | --- | ---: |
| `el0` and `bn0` | Geth v1.17.12 | Prysm v7.5.0 | `prysm-validator` | 64 |
| `el1` and `bn1` | [Reth v2.12.1](https://blog.ethereum.org/2026/12/01/glamsterdam-hoodi-reschedule#client-releases) | [Lighthouse v9.0.0](https://github.com/sigp/lighthouse/releases/tag/v9.0.0) | `lighthouse-validator` | 64 |

Use the ethPandaOps `prysm-beacon-chain` and `prysm-validator` images tagged `develop-minimal-5363985`. Both embed the [Prysm release commit](https://github.com/OffchainLabs/prysm/releases/tag/v7.5.0). These minimal builds report `v7.5.0-rc.1` in `--version`. Verify the embedded commit `536398569e03cf34f2cfd6d171ff0c47690d3e18` on both binaries. Compose uses the same Lighthouse image for `bn1`, `lighthouse-validator` and the initial Lighthouse key import.

All local L1 fixtures use [ethgen v0.0.5](https://github.com/islishude/eth-genesis-generator/tree/v0.0.5) from `.local/bin/ethgen-v0.0.5/ethgen`. Set `ETHGEN` to select an explicit binary. The [shared installer](../../tools/l1/ethgen.sh) runs only for new networks. `tools/l1/up.sh` creates a 128-validator chain with three-second slots. The checkpoint, DA, settlement and bridge fixtures supply their own 64-validator genesis, normally split 32/32. The partition test gives 16 keys to Prysm and 48 to Lighthouse.

The standalone `bash tools/l1/checkpoint-live.sh` and `bash tools/l1/window/run.sh` fixtures preallocate 1 test ETH to the [registrar](l1-deployment.md#local-ethereum-roles) at Genesis. Account 0 deploys the HistoryRegistry implementation and proxy. Account 2 pays for registration from its opening balance. The standalone check verifies the balance at block zero and exactly two deployer transactions.

Standalone Registry deployment saves `window/registry-<Ethereum genesis hash>.json` only after both creation receipts arrive. If interrupted after either creation and before this file is saved, a retry on the same chain can repeat creation. Start a fresh standalone fixture in that case. Once saved, keep the record with its chain for reuse. The Settlement and Bridge Foundry journals cover separate deployments.

For the first run choose a new data directory and a unique lowercase Compose project. Keep the previous project and wallet separate. A legacy wallet may already contain every validator key. Startup rejects that wallet, missing signing histories and reuse with a different project. Never copy keys from an existing network into a second running validator.

```sh
export METIS_L1_DATA="$PWD/build/l1-dual"
export COMPOSE_PROJECT_NAME=metis-l1-dual
make bootstrap-js contracts-build
docker compose -f tools/l1/compose.yaml pull
bash tools/l1/up.sh
bash tools/l1/capture.sh
bash tools/l1/normal-live.sh
node tools/l1/check-duties.mjs "$METIS_L1_DATA"
docker compose -f tools/l1/compose.yaml down
```

Before the first key import, `tools/l1/start.sh` removes seven inactive Heze settings that Prysm cannot parse from the shared configuration. If `HEZE_FORK_VERSION` is absent, startup adds `0x08000038`, including on restart. Verify that both `/eth/v1/config/spec` responses report this version and `HEZE_FORK_EPOCH=18446744073709551615`. Heze remains inactive.

After `bn0` serves Beacon genesis, startup waits for `el0` to return its enode through `/geth/geth.ipc` before starting `el1` and `bn1`. Each `geth attach` gets at most five seconds or the remaining part of the 120-second window, whichever is shorter. An enode returned at or after the deadline leaves the second pair and both validators stopped. If startup reports `Geth enode unavailable`, inspect `docker compose -f tools/l1/compose.yaml logs el0` for initialization or storage errors. Keep the original project and data when retrying.

Startup compares the disjoint public keys in `validator-keys.json` with the genesis registry before enabling the validators. The wallets and their signing histories belong to separate clients. Preserve the data directory and the project volumes together. `capture.sh` waits for finality and verifies the same finalized Beacon root and executed parent on both pairs. It writes the authority, evidence and Metis commitments under `$METIS_L1_DATA/source`. `normal-live.sh` signs, exports and independently replays 100 NORMAL blocks. The duty check reports a common finalized root and positive proposal and rewarded vote counts for each group. The check excludes genesis and waits up to four epochs for both groups to have a finalized proposal and positive source and target rewards. The earliest sample ends at finalized slot 24.

Before signing, both Beacon nodes must report the [minimal Gloas limits](https://github.com/ethereum/consensus-specs/blob/v1.7.0/configs/minimal.yaml#L148-L152) at `/eth/v1/config/spec`. A missing or different value stops startup. Check `network/consensus/config.yaml` in the L1 data directory. New networks already include these values.

```yaml
CHURN_LIMIT_QUOTIENT_GLOAS: 16
CONSOLIDATION_CHURN_LIMIT_QUOTIENT: 32
MAX_PER_EPOCH_ACTIVATION_CHURN_LIMIT_GLOAS: 128000000000
```

Older files can omit these limits. After stopping the old services, add only missing entries on a fixed-validator development chain with no activations, exits or consolidations since genesis. Restart both Beacon clients with the same file. If the stored history depended on different limits or its compatibility is unknown, preserve the original network and use a new directory and project. Startup never replaces existing churn settings or regenerates a saved genesis.

### Upgrade an existing dual-client L1

Keep the original project, data directory, wallets and signing protection volumes. Check the Gloas limits and chain history above before scheduling the stop. Pull the target images with `docker compose -f tools/l1/compose.yaml pull` from the target revision while the old validators are still signing. Only one service may sign with each set of keys.

For a standalone L1, run `docker compose -f tools/l1/compose.yaml down` from the old revision. Retain the volumes. Apply any required missing limits while stopped. Run `bash tools/l1/up.sh` from the target revision with the same `COMPOSE_PROJECT_NAME` and `METIS_L1_DATA`.

For a running bridge devnet, keep the same repository-relative `METIS_BRIDGE_WORK` and the project named in its `compose-project` file. A full unsigned sync committee period can break the path from the trusted checkpoint. Minimize the pause as follows.

1. Record the running revision. In the same clean working directory, switch to the target revision for the pull and `make bridge-devnet-build`. Leave the old validators running throughout the build. Return to the recorded revision, keeping the build outputs.
2. Run `make bridge-devnet-down` from that old revision so it captures the signed tip and stops `validator` and `validator-right`. Require a successful stop, a saved `beacon-resume.json` and both old validators stopped. If any check fails, inspect the [shutdown logs and recovery procedure](bridge-executor.md#use-the-bridge-in-a-browser) before proceeding.
3. Switch back to the exact prebuilt revision. Apply only the missing limits identified above. Immediately run `bash tools/devnet/bridge.sh up`. The `make bridge-devnet-up` target would rebuild during the pause. Leave the old services stopped when `prysm-validator` and `lighthouse-validator` take over their respective volumes.
4. Verify `beacon-restored.json` and check `restored.committee.log` for authenticated finality beyond the saved tip. Preserve the original checkpoint if recovery fails.

On restart Prysm waits for Lighthouse to replay any blocks above its finalized state. Wait for both `/eth/v1/node/syncing` endpoints to report `is_syncing=false` and `is_optimistic=false`. To reverify exported records after stopping L1, use the history directory printed by the live test and a new database directory.

```sh
go run ./cmd/metis-node replay signed --network "$METIS_L1_DATA/source" --records "$HISTORY_DIR" --datadir build/live-replay --through "$(jq -er .H "$HISTORY_DIR/head.json")" --expected-head "$HISTORY_DIR/head.json"
```

## L1 Source Synchronization and the Public Publication Plan

The [M4 source checks](../plans/m4.md#gloas-source-publication-and-parent-projection) cover genesis, independent confirmation before signing and offline replay. Expect the executed parent of the finalized bid. A new Beacon head can keep the same execution anchor.

Configure `L1References` in each node's `network.json` with the two-pair sources file produced by `bash tools/l1/up.sh`. Standalone nodes can set it with `--l1-references`. Each configured node runs its own L1 collector. The Validator independently confirms through pair zero and the Sequencers through pair one. On an empty database each collector starts at the latest finalized endpoint it can authenticate and cross-confirm. Evidence connecting the installed Metis parent to that endpoint is assembled separately. On restart it resumes from the last committed collection checkpoint. Signers with the archived fixture use that evidence in the offline devnet.

Set the following positive durations in the Validator’s `operator.json` and restart the Validator to apply changes. Omit either field to use its default. Empty strings and `null` are invalid. Sequencers reject both settings.

| Field | Default | Effect |
| --- | --- | --- |
| `L1AnchorMaturity` | `"60s"` | Wait this long after a candidate’s first verified local write. |
| `L1AnchorMinPublishInterval` | `"15m"` | Wait this long after the L2 consensus time of the last installed NORMAL that published a new Anchor. |

At startup the Validator checks the configured interval against 512 slots of the selected L1 network. The maximum is `"17m4s"` for two-second slots, `"25m36s"` for three-second slots and `"1h42m24s"` for twelve-second slots. A larger value prevents startup even if pruning is disabled. The [sizing policy](../design/protocol/architecture.md#166-public-release-plan-and-independent-operation-strategy) leaves room for finality evidence and variations in L1 progress. The wire limit remains 4 MiB per witness.

The waits run concurrently. The first UPDATE after Genesis needs only a mature candidate. After an UPDATE at 12:00:00, the default policy can select another at 12:15:00 if a candidate has matured by then. The Validator chooses the highest eligible Beacon slot and otherwise inherits the parent. Restarting preserves the last publication time. Collection continues while waiting. Longer intervals delay new L1 inputs for bridge proofs and DA pricing. Finality, the auction and the next NORMAL projection can add further delay. Before production use, measure finalized-to-applied bridge latency (P50, P95 and P99), Anchor lag, actual UPDATE spacing and witness bytes. Compare DA fees with publication costs.

The `L1 UPDATE selected` log reports the execution number, candidate age, maturity and minimum interval in seconds. Sequencers can fetch missing evidence over Core relay. Check `metis_l1_publications_total{mode="update"}` for installed UPDATEs and query `metis_getAppliedOrigin` on a Sequencer after the next NORMAL to verify the EVM projection.

`L1HistoryRetention` in `operator.json` defaults to `"336h"`. Use `"0"` to disable automatic deletion. A positive retention duration must exceed the configured maturity on the Validator and 60 seconds on a Sequencer. A signer retains the first reachable candidate and the history needed for later steps even when they exceed this window. A long publication outage can increase disk use. Check the `L1 rolling archive measured` and `L1 publication witness prepared` logs for byte counts. A later successful UPDATE allows pruning to reclaim consumed history. Use `metis-node history l1` to verify and export a stopped node's rolling L1 store without Ethereum RPC access.

```sh
go run ./cmd/metis-node history l1 export --network build/bridge-devnet/source \
  --l1-history-dir build/bridge-devnet/validator/genesis/cl --output build/l1-history-export
```

An export contains its Authority, starting evidence and numbered intervals. Go and Rust read the exported `authority.json` directly. Keep the file intact. The [export](../../spec/testvectors/l1-authority/development.json) capitalizes `Chain`, `Genesis`, `BeaconGenesis`, `SlotSeconds` and `LightClient`. The [network file](../../spec/genesis/authority.json) uses camelCase. Use each field once with the spelling shown in either file. Duplicate names and conflicting aliases fail validation. The `preset` key and all nested field names are case-sensitive. Only an omitted `preset` on older development archives defaults to `mainnet`. Explicit `null` is invalid. Write execution fork heights, timestamps, terminal total difficulty and Blob parameters as unsigned decimal integers. Use `0` for zero. A generated `-0` fails validation.

If collection pauses on an authenticated sample inside a pruned interval, stop the affected signing process. Run `metis-node history l1 repair --input DIRECTORY` with a verified export spanning both the sample and its retained floor. The command verifies the overlap before clearing the pause or recording a conflict. If pruning has already removed a needed checkpoint, changing the interval cannot restore it. If the direct interval exceeds the wire budget, use `metis-node history l1 offer FILE` to retain a bounded candidate Witness without advancing the authenticated Tip. The Validator still applies its eligibility and independent confirmation rules.

Use `metis-node history l1 import FILE...` to append History JSON files in the supplied order. Set `--seed-source-anchor` when initializing an empty archive from the approved network. Both import and `verify` print the authenticated Tip. Every operation takes `--network` and `--l1-history-dir`.

Test capture with `go run ./tools/devnet/l1-history` requires a positive `--count` and stops when the archive reaches that many intervals. Run `make bootstrap-nextest` from the repository root to install the latest stable cargo-nextest release. `bash tools/l1/source-history.sh` seeds the capture tool with the supplied Genesis Anchor to produce two reproducible proof intervals. Capture checks the nextest version before collecting observations and runs that binary directly without changing `PATH`. The script publishes the capture directory after signed Go replay through H5 and the exact Rust `publication_history` test both pass. An empty selection fails the capture. Pass a nonexistent output path as the second argument to specify the destination. Run `make contracts-build && bash tools/replay/source.sh` offline to reverify the bundled signed history, source replacement and installation recovery. [M4 acceptance evidence](../plans/m4.md#embedded-l1-synchronization)

### Recover history from a registered checkpoint

Use `metis-da settlement checkpoint` with an independently authenticated ID and its nonzero `checkpointVersions[id]` from the approved HistoryRegistry proxy. Set `ETHEREUM_GENESIS_HASH` from the approved Ethereum network. Look up `PRESET` in the archived rules for that network and history version. Use the historical entry even after the Registry changes. Keep the seven registration fields `Network, Instance, HistoryVersion, Epoch, Slot, BlockRoot, StateRoot` in `registration.json`. A successful opening prints the authenticated execution block number and hash. The offline command relies on these operator-approved inputs. The proof Guest independently enforces rules bound to its program and verification key.

```sh
metis-da settlement checkpoint verify --checkpoint-id "$CHECKPOINT_ID" \
  --ethereum-genesis-hash "$ETHEREUM_GENESIS_HASH" --history-version "$HISTORY_VERSION" \
  --registration registration.json --preset "$PRESET" opening.json
```

Use `build` to generate the opening from archived Beacon state, block and execution header data. Use `verify-block` to match the registered block to an independently authenticated execution hash. Supply an execution header opening when verifying the parent’s fork and slot. For `verify-accepted --route ROUTE --accepted-id ACCEPTED_ID --accepted-evidence EVIDENCE`, supply the locally approved L1Settlement route and the independently selected AcceptedID. Pass `--accounts` when additional L1 and L2 account openings are required. [Checkpoint fixtures and expected outputs](../plans/m0.md#registered-checkpoints-historical-execution-header-recovery)
