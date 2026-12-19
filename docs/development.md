# Build and Development Checks

Run the commands on this page from the repository root. Install Git, Make, Go, rustup, Foundry, Node.js, and pnpm. See the [Makefile](../Makefile) and [CI workflow](../.github/workflows/check.yml) for toolchain selection and CI steps.

Run `go run ./cmd/metis-node --help` to list the standalone node, Genesis, replay, and maintenance commands. Run `go run ./cmd/metis-node run --help` for the standalone node startup options. The development member commands live under `go run ./tools/devnet/command --help`.

`internal/noderun` owns node process configuration, local identity, network and RPC startup, and history maintenance. `internal/devnet` provisions the development topology and supplies its role and bootstrap settings to the same node runtime.

```sh
make bootstrap && make check
```

Bootstrap needs network access to update Rust stable, including rustfmt and Clippy, install the latest golangci-lint with the current Go toolchain, and restore project dependencies from the lockfiles. The JavaScript and Devnet jobs select pnpm and Node.js from the root `package.json`. CI resolves the latest stable Go, Rust, and Foundry releases. The development DA audit tools use the latest stable Node.js. System contracts use Solidity 0.8.39, the Amsterdam EVM and the via-IR compiler pipeline. The default optimizer uses 200 runs. Both bridge dispatchers and the `DeployL1.s.sol` deployment script use one run.

Run `pnpm install --frozen-lockfile` from the repository root to restore dependencies. The TypeScript SDK, browser bridge, devnet integration tests, repository tools, and test vector scripts each declare their own dependencies and share the root lockfile.

| Command | Purpose |
| --- | --- |
| `make bootstrap` | Prepare local verification tools and locked dependencies |
| `make build` | Build Go and Rust code, and compile Solidity test fixtures that use OpenZeppelin and forge-std |
| `make lint` | Check Go, Rust, Solidity, and JavaScript formatting and run the Go linter, Clippy, and Oxlint |
| `pnpm run fmt` | Format JavaScript files with Oxfmt |
| `pnpm --filter @metisl2/sdk run typecheck` | Type-check the SDK and its unit tests |
| `make contracts-build && pnpm -r run test` | Run every pnpm workspace that defines `test`, including the SDK, repository tools, and seven devnet integration scenarios |
| `pnpm --filter @metisl2/sdk test` | Run SDK wallet and bridge proof vector tests |
| `make contracts-build && pnpm --filter @metisl2/tools test` | Build the contracts and run the tools' Outbox proof and checkpoint registration tests |
| `pnpm --filter @metisl2/integration test` | Run the devnet integration tests used by `make integration-check` |
| `make test` | Build the contracts and run pnpm workspace tests, the Chromium bridge tests, seven devnet scenarios, and Go, Rust, and Solidity tests |
| `make check` | Run the local build, lint, workspace, devnet, Blob, replay and CLI checks |
| `make check-cli` | Build the four production commands and verify their command trees, help and argument validation |
| `make check-docker` | Check release tag naming and build and test the Node, DA, and Executor container images locally with Docker and jq |
| `make check-blob` | Build contracts and run the Go, Rust, and Solidity Blob checks |
| `make check-replay` | Build contracts and run the Go and Rust Blob checks, cross-language claim proofs, six archive replays, interval Witness checks, and queue checks |
| `make -k recovery-check` | Run the operator rotation, network isolation, and targeted Go race checks |

## Verification Strategy

Follow the [mandatory verification requirements](../AGENTS.md#risk-driven-verification). Identify the property at risk, the failure a check can detect, and the evidence needed to distinguish correct behavior from that failure. Use the [command table](#build-and-development-checks) and [individual acceptance checks](#running-individual-acceptance-checks) to find relevant checks.

### Find a check for a change

| Change | Check and observable result | Evidence to consult |
| --- | --- | --- |
| Production CLI | `make check-cli` exercises command trees, help and argument rejection. Verify the operation itself separately. | [CLI acceptance](plans/cli.md#acceptance-evidence) |
| Blob encoding or Manifest | `make check-blob` runs Go and Rust Blob checks and the Solidity `BatchManifestTest`. Check the affected encoding and rejection cases in each implementation. | [Blob coverage](plans/m5.md#blob-coverage-development-acceptance) |
| Replay or Witness handling | `make check-replay` exercises archived histories, Witness RPC, queue and MinBond cases. Compare the affected commitments with the reference outputs. | [Signed archive replay](plans/m4.md#height-by-height-replay-of-chunked-signed-archives) |
| Operator rotation or network isolation | `make -k recovery-check` runs both scenarios and targeted Go race checks. Inspect each result even when another target fails. | [Role rotation](plans/m4.md#role-rotation-source-update-and-backup-relay) and [network isolation](plans/m1.md#execution-configuration-commitment-and-network-isolation) |

These checks provide development evidence. Use the owning task for its acceptance criteria and the [release gates](release.md#release-gates) for target-network requirements.

### Selecting Verification Methods

Choose methods based on the property and failure mode. No method has universal priority, including E2E testing.

| Verification Target | Methods to Consider First |
| --- | --- |
| Local logic and algorithms | Unit Testing |
| Protocol invariants and conservation of funds | Property-based Testing, Invariant Testing |
| Protocol specifications and state transitions | Specification-based Testing |
| EVM compatibility and cross-client consistency | Differential Testing |
| Consensus safety and liveness | Model Checking, Formal Verification |
| Cryptographic algorithms | Test Vectors, Differential Testing, Formal Verification |
| Untrusted inputs and exceptional cases | Fuzz Testing |
| Distributed system fault tolerance | Fault Injection, Network Simulation |
| Cross-component and cross-chain interactions | Integration Testing, E2E Testing |
| ZK circuit correctness | Constraint Analysis, Soundness Analysis |
| Effectiveness of the verification suite | Mutation Testing |

### Independent Expectations and Shared Vectors

For behavior shared by Go and Rust, use [shared vectors](../spec/testvectors) with expectations derived independently of the code under test. Check both implementations against the expected result. For rejected inputs, verify the intended failure. Agreement between implementations alone can hide a shared error.

### Integration and End-to-End Verification

Add the necessary integration and E2E tests for work spanning components, trust boundaries, or the full protocol lifecycle. Verify critical properties directly as well. For example, [joint installation](plans/m2.md#consensus-conversion-and-node-installation) needs evidence of what becomes visible after an interruption between commits. A successful uninterrupted devnet run leaves that recovery behavior untested.

## Test Maintenance

- Use the smallest maintainable test suite that prevents regressions. Choose tests for the properties they verify, regardless of test counts, assertion counts, or coverage percentages. Honor any additional verification explicitly requested by the user.
- Assert observable behavior or the target property. Use stable inputs and avoid fixed sleeps. For randomized checks and fault injection, keep the inputs, seed, or event sequence needed to reproduce failures.
- In Node.js and TypeScript, test the module's contract with its callers. When mocking, preserve the interaction being verified. Snapshots should distinguish contract violations from incidental output changes.
- In Go, use table-driven tests for behavioral examples with shared assertions. When fuzzing reveals an input that needs ongoing coverage, retain it in the regression corpus.
- In Solidity, cover precision and rounding boundaries that affect funds in accounting tests. Check state properties spanning multiple calls over the relevant operation sequences.

## GitHub Actions

The [Check workflow](../.github/workflows/check.yml) runs on pushes to `main`, tag pushes, pull requests, merge groups, and manual requests. Updates to a pull request from a feature branch trigger one run via `pull_request`. Feature branches without a pull request can use a manual run. Solidity, Go, Rust, JavaScript, Replay, Devnet, and each Docker image job report their own results. A new run for the same pull request cancels the previous run.

Solidity compiles and tests the contracts and uploads `contracts/out` as `contracts-out`. The Go, JavaScript, Replay, and Devnet jobs download the artifact from that run. They use `make --assume-old=contracts-build` to reuse it. Rust starts independently.

Go checks `go.mod` and `go.sum` with `go mod tidy -diff` before building. The `make test-go` target requires Docker and starts Rustack for the KMS, STS, and S3 tests. It gives each Go test package 45 minutes because the full node suite reopens PathDB and waits for historical state indexing across multiple crash-recovery cases. The Genesis tests check the fixed system addresses across Go, Solidity, and the public profile. Rust and JavaScript use Cargo `--locked` and pnpm `--frozen-lockfile` in their Make targets. Solidity, Recovery and Settlement require a committed `contracts/soldeer.lock` and check that Soldeer leaves it unchanged during installation.

Reproduce the Solidity dependency installation from the checkout with:

```sh
git cat-file -e HEAD:contracts/soldeer.lock &&
  make bootstrap-contracts &&
  git diff --exit-code HEAD -- contracts/soldeer.lock
```

Then run `make bootstrap-go bootstrap-rust bootstrap-js && go mod tidy -diff && make check && make check-docker` to reproduce the workflow checks locally. After the dependency checks above, use the commands below to reproduce an individual job. The local commands build the contracts where required.

| Job | Local command |
| --- | --- |
| Solidity | `make contracts-build lint-contracts test-contracts check-blob-solidity` |
| Go | `go mod tidy -diff && make build-go lint-go test-go` |
| Rust | `make build-rust lint-rust test-rust` |
| JavaScript | `make lint-js test-js test-bridge-browser` (on Linux, install browser system dependencies with `pnpm --dir bridge-spa exec playwright install-deps chromium`) |
| Replay | `make check-replay` |
| Devnet | `make check-cli integration-check` |
| Docker | `make check-docker` |

Rerun failed jobs to reuse an available Solidity artifact. If the artifact has expired, rerun the entire workflow.

Devnet runs `node-recovery.mjs` as part of `make integration-check`. It verifies a standalone Full restart with the same identity, history source failover, the Common Head and pruning boundary after interruption, and independent Go and Rust replay.

The [Recovery Regression workflow](../.github/workflows/recovery.yml) runs on pull requests and daily at 20:17 UTC on the default branch and supports manual runs. It checks on-chain Sequencer key rotation and backup relay recovery, independent network instances sharing a ChainID, and Go signing, installation, history source, and RPC tests with the race detector. Reproduce it by running the Solidity dependency installation above, then `make bootstrap-rust bootstrap-js && make -k recovery-check`. The individual targets are `check-operator-rotation`, `check-network-isolation`, and `test-go-recovery-race`.

The [Settlement Regression workflow](../.github/workflows/settlement.yml) runs on pull requests and daily at 21:43 UTC on the default branch. To run both scenarios manually, select **Actions → Settlement Regression → Run workflow**. Each scenario starts a separate minimal-preset Ethereum network. The jobs run independently, even if one fails.

After installing the locked dependencies above, start Docker with Compose v2 or later and install jq and ripgrep. For Bridge, also install the AWS CLI (`aws`). It configures two local S3 stores with test credentials. No AWS account is required. Run these commands from the repository root. Each scenario must finish successfully and report the listed Rust tests as passed.

| Scenario | Local command | Required Rust tests |
| --- | --- | --- |
| Bridge | `make contracts-build && bash tools/da/settlement-live.sh bridge` | `bridge_ranges` |
| Snapshot | `make contracts-build && bash tools/da/settlement-live.sh snapshot` | `finalized_snapshot_interval`, `snapshot::finalized_snapshot_normal` |

## Dependency Updates

[Dependabot](../.github/dependabot.yml) checks Go modules, the Cargo and pnpm workspaces, GitHub Actions, the root Dockerfile, and both Layer 1 Compose files for version updates weekly. Related packages share a pull request according to the package-name rules in the configuration. For example, OpenTelemetry modules update together, and AWS SDK modules and Smithy form their own group. Dependencies outside the configured groups receive individual pull requests.

Review these pull requests with the corresponding [Check jobs](#github-actions). When changing a Layer 1 client image, also review the tags in the [Prysm images](../tools/l1/prysm-images.sh) and [reorg helper](../tools/da/reorg-range.sh) where applicable. Update Soldeer dependencies through `contracts/foundry.toml` and commit the resulting `contracts/soldeer.lock`.

## Docker Images

Build and load a single target on the local Docker platform from a Git checkout with its own `.git` directory. The available targets are `metis-node`, `metis-da`, and `metis-executor`.

```sh
docker build --load --target metis-node --tag metis-node:local .
docker run --rm metis-node:local version
bash tools/docker/check.sh metis-node metis-node:local
```

The Go binaries are built with CGO and Git metadata. The node reports the Go module version and full Git commit, with `+dirty` on builds from modified sources. The images use distroless Debian 13. All images run as UID 10001. Keep persistent data in a named volume mounted at `/data`, or grant that UID write access to the data bind mount. Provide the approved network directory, deployment configuration, and any required credentials at runtime. The images include the matching contract artifacts under `/opt/metis/contracts/out`.

Use the node image for offline replay and the DA image for `settlement checkpoint` operations. `make build-go` also builds the local `metis-key` tool. Run the independent T21 registration, deployment, and DA audit tools from the development workspace.

Check builds each target for `linux/amd64` and tests it on the runner's Docker engine. The separate [Publish Docker images workflow](../.github/workflows/docker.yml) runs on Git tag pushes and manual dispatch. It tests the published digests on native `linux/amd64` and `linux/arm64` runners before assigning image tags. The two workflows use independent BuildKit cache scopes per image and architecture.

Manual runs publish `main` as `:main` and other branches as `:branch-<name>`. Git tags, including tags selected for a manual run, publish the corresponding image tag. Stable versions such as `v1.2.3` also update `:latest`. Names that need escaping or begin with `_git-` use the `_git-` prefix and hexadecimal byte escapes. For example, `feature/docker` publishes as `:branch-_git-feature_2fdocker`. The tags `main`, `latest`, and the `branch-` prefix are reserved. The resulting tag must fit Docker's 128-character limit.

Set `METIS_IMAGE_TAG` to the published tag and select the image for the service.

```sh
docker pull "ghcr.io/metisl2/metis/metis-node:$METIS_IMAGE_TAG"
```

See the runtime examples for [nodes](guides/full-and-archive.md#run-a-node-in-docker), [Replay DA](guides/da-settlement.md#run-da-in-docker), and the [Executor](guides/bridge-executor.md#run-the-executor-in-docker).

## Running Individual Acceptance Checks

Run these commands from the repository root. Run `go test ./genesis -run TestFixedSystemAddresses` to check the system address bindings. The node build produces `build/metis-node` and the fixture build also produces `build/metis-devnet` and `build/metis-auction-peer`. Checks run together can share a build. Set `METIS_AUCTION_BASE_PORT` to the start of an unused port range when another local devnet occupies the auction fixture's default range.

```sh
make contracts-build && bash tools/replay/archive.sh normal
make devnet-fixture-build && node integration/devnet/public-check.mjs
make devnet-fixture-build && node integration/devnet/auction-check.mjs
```

Run `make contracts-build && bash tools/executor/kms.sh` for Rustack-backed KMS signing, `bash tools/executor/disk.sh` for disk pressure, and `bash tools/executor/storage.sh` for object storage. For on-site settlement and bridge acceptance, run `make contracts-build` first, then run the on-site script in the mode specified by the milestone document.

After changing the Hub, Escrow or OperationsVault runtimes, run `make contracts-build` and `node tools/genesis/refresh-profile.mjs` to derive the runtime hashes, Profile IDs and signature policy from compiled artifacts. Refresh the shared signature vector with `node spec/testvectors/scripts/native-signatures.mjs > spec/testvectors/native-signatures.json`.

Work in an isolated checkout before replacing approved fixtures. `node tools/genesis/refresh-history.js --offline` uses archived L1 inputs and rewrites the development Genesis outputs, signed histories, MinBond and combined origin/queue/qualification samples. It also exports the source history’s L1Origin intervals and both full-block and state-block intervals, their over-budget transactions, public values and NORMAL inputs. Compare the regenerated outputs against the approved inputs before publishing. Rebuild the KeyReveal sidecar after refreshing the signature vector with `node spec/testvectors/scripts/key-reveal-commitment.mjs > spec/testvectors/requests/key-reveal-commitment.json`. Rebuild the independent auction cases with `node spec/testvectors/scripts/weighted-bids.mjs`. After refreshing signed histories, run `bash tools/genesis/refresh-da.sh` to rebuild the dependent single-Blob and two-Blob carriers, the three single-Profile backlog publications, and the signature journal and transport fixture. Refresh the execution-configuration and additional fresh Genesis references with `METIS_REFRESH_EXECUTION_CONFIG_VECTOR=1 METIS_REFRESH_FRESH_GENESIS_REFERENCE=1 go test -count=1 ./genesis -run '^Test(ExecutionConfigurationCommitment|FreshGenesisReference)$'`. Recompute the public network identity with `node spec/testvectors/scripts/public-wire.mjs > spec/testvectors/public-wire.json`. Rebuild the Hub prefix vector with `node spec/testvectors/scripts/hub-prefix.mjs`. The historical Fulu publication vector is the original accepted L1 record. [Signed history regeneration](../tools/genesis/refresh-history.js) · [Historical Fulu publication](plans/m5.md#unsigned-publication-and-detached-witnesses)

Use the scenario-specific producers when refreshing the live archives for the wallet, five-process network, operating funds and L1 settlement. [Wallet](plans/m0.md#m05-wallet-transaction-interval-vector) · [Five-process network](plans/m4.md#development-of-the-five-process-core-network) · [Operating funds](plans/m4.md#cost-reconciliation-and-operating-funds) · [L1 capacity settlement](plans/m5.md#single-transaction-settlement-and-resource-bounds) · [L1 maximum recovery settlement](plans/m5.md#independent-publication-and-settlement-of-a-maximum-recovery-round-penalty-block)

Use the [development plan](plans.md) to find milestone acceptance evidence for a height, network identity, or protocol behavior. To set up a devnet for ongoing use, see the [devnet guide](guides/devnet.md).
