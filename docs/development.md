# Build and Development Checks

Run the commands on this page from the repository root. Install Git, Make, Go, rustup, Foundry, Node.js and pnpm. For `make check`, also start Docker and install the AWS CLI (`aws`) for the local S3 fixtures. See the [Makefile](../Makefile) and [CI workflow](../.github/workflows/check.yml) for toolchain selection and CI steps.

Run `go run ./cmd/metis-node --help` to list the standalone node, Genesis, replay, and maintenance commands. Run `go run ./cmd/metis-node run --help` for the standalone node startup options. The development member commands live under `go run ./tools/devnet/command --help`.

`internal/noderun` owns node process configuration, local identity, network and RPC startup, and history maintenance. `internal/devnet` provisions the development topology and supplies its role and bootstrap settings to the same node runtime.

```sh
make bootstrap && make check
```

Bootstrap needs network access to update Rust stable, including rustfmt and Clippy, install the latest golangci-lint with the current Go toolchain, and restore project dependencies from the lockfiles. The JavaScript and Devnet jobs select pnpm and Node.js from the root `package.json`. CI resolves the latest stable Go, Rust, and Foundry releases. The development DA audit tools use the latest stable Node.js. System contracts use Solidity 0.8.39, the Amsterdam EVM and the via-IR compiler pipeline. The default optimizer uses 200 runs. Both bridge dispatchers and the `DeployL1.s.sol` deployment script use one run.

`make bootstrap` includes `make bootstrap-nextest`, which installs cargo-nextest 0.9.154 in `.local/bin`. Replay and Settlement use the same version in CI for all scenarios that run Rust tests. `make check-replay`, `tools/da/settlement-live.sh` and `tools/l1/source-history.sh` find the local installation automatically. This also covers source capture from `tools/da/indexed-live.sh`. Before running individual scripts under `tools/replay/` that invoke nextest directly, run `export PATH="$PWD/.local/bin:$PATH"` in the repository root.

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
| `make check` | Run the local build, lint, workspace, devnet, Go fixture, Blob, replay and CLI checks |
| `make check-cli` | Build the four production commands and verify their command trees, help and argument validation |
| `make check-docker` | Check release tag naming and build and test the Node, DA, and Executor container images locally with Docker and jq |
| `make check-go-fixtures` | Check bid journal capacity, disk-full recovery and S3 publication with Docker and the AWS CLI |
| `make check-blob` | Build contracts and run the Go, Rust, and Solidity Blob checks |
| `make check-replay` | Build contracts and run the Go and Rust Blob checks, cross-language claim proofs, large admission replay, six archive replays, interval Witness checks, and queue checks |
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

Go checks `go.mod` and `go.sum` with `go mod tidy -diff` before building. The `make test-go` target requires Docker and starts Rustack for the KMS, STS, and S3 tests. Each Go test package has a 45-minute timeout. The recovery tests reopen PathDB using the [pinned Metis fork of geth](../go.mod) and wait for both [history readers](../storage/README.md#node-databases-and-geth-reuse) on startup. The Genesis tests check the fixed system addresses across Go, Solidity, and the published V1 rules. Rust and JavaScript use Cargo `--locked` and pnpm `--frozen-lockfile` in their Make targets. Solidity, Recovery and Settlement require a committed `contracts/soldeer.lock` and check that Soldeer leaves it unchanged during installation.

The Go job also runs `make check-go-fixtures`. The [fixture script](../tools/go-fixtures.sh) runs `TestBidUpdateCapacity` with an injected clock, `TestPressureRecovery` on a dedicated 32 MiB tmpfs, and four discovery and rewind tests in a fresh local Rustack bucket. It supplies test credentials. The live relay pressure and incremental publication load tests remain on demand.

Replay runs [the admission check](../tools/replay/admission.sh) as part of `make check-replay`. Go exports a fresh 8 MiB candidate with `TestAdmissionStateShardResources`. Rust consumes that export in `admission_state_shard_resources`.

The Go fixture, Replay and Settlement scripts enforce the same checks locally and in CI. The [Go test runner](../tools/run-go-tests.mjs) selects exact names with `go test -json -count=1` or converts a precompiled binary's events with `go tool test2json`. Each invocation requires a run and pass event for every selected test, a complete package result and a successful exit. Skips, missing results and incomplete streams fail the command. Run `node --test tools/run-go-tests.test.mjs tools/da/custody.test.mjs` to check the event reader and the custody script, including partial Go results and an empty Rust selection.

Each required Rust replay runs separately with `cargo nextest run --locked`, `--no-tests=fail` and `-- --exact NAME`. Replays marked `#[ignore]` also use `--run-ignored=only`. The ordinary Rust workspace suite still runs with `cargo test --workspace --locked`.

Reproduce the Solidity dependency installation from the checkout using these commands.

```sh
git cat-file -e HEAD:contracts/soldeer.lock &&
  make bootstrap-contracts &&
  git diff --exit-code HEAD -- contracts/soldeer.lock
```

Then run the following commands to reproduce the workflow checks locally, including compilation of both Codec 1 measurement adapters.

```sh
make bootstrap-go bootstrap-rust bootstrap-nextest bootstrap-js &&
  go mod tidy -diff &&
  make check &&
  node tools/da/benchcodec/run.mjs --check go &&
  node tools/da/benchcodec/run.mjs --check rust &&
  make check-docker
```

After the dependency checks above, use the commands below to reproduce an individual job. The local commands build the contracts where required.

| Job | Local command |
| --- | --- |
| Solidity | `make contracts-build lint-contracts test-contracts check-blob-solidity` |
| Go | `go mod tidy -diff && make build-go lint-go test-go check-go-fixtures && node tools/da/benchcodec/run.mjs --check go` |
| Rust | `make build-rust lint-rust test-rust && node tools/da/benchcodec/run.mjs --check rust` |
| JavaScript | `make lint-js test-js test-bridge-browser` (on Linux, install browser system dependencies with `pnpm --dir bridge-spa exec playwright install-deps chromium`) |
| Replay | `make check-replay` |
| Devnet | `make check-cli integration-check` |
| Docker | `make check-docker` |

Rerun failed jobs to reuse an available Solidity artifact. If the artifact has expired, rerun the entire workflow.

Devnet runs `node-recovery.mjs` as part of `make integration-check`. It verifies a standalone Full restart with the same identity, history source failover, the Common Head and pruning boundary after interruption, and independent Go and Rust replay.

The [Recovery Regression workflow](../.github/workflows/recovery.yml) runs on pull requests and daily at 20:17 UTC on the default branch and supports manual runs. It checks on-chain Sequencer key rotation and backup relay recovery, independent network instances sharing a ChainID, and Go signing, installation, history source, and RPC tests with the race detector. Reproduce it by running the Solidity dependency installation above, then `make bootstrap-rust bootstrap-js && make -k recovery-check`. The individual targets are `check-operator-rotation`, `check-network-isolation`, and `test-go-recovery-race`.

The [Settlement Regression workflow](../.github/workflows/settlement.yml) runs Bridge, Snapshot, Safe, DA finalized and Penalty programs on pull requests, pushes to `main` and tags. Daily runs at 21:43 UTC on the default branch also cover History programs and Custody. To run all seven scenarios manually, select **Actions → Settlement Regression → Run workflow**. Each scenario starts a separate minimal-preset Ethereum network. The jobs run independently, even if one fails.

After installing the locked dependencies above, start Docker with Compose v2 or later and install jq and ripgrep. Bridge and the [offline Indexed check](plans/m5.md#archive-replay-and-settlement-tags) also require the AWS CLI (`aws`). They use local S3 buckets with test credentials. No AWS account is required. The workflow uses the exit status of the same scenario commands shown below. Each script checks its results before exiting.

| Scenario | Local command | Required checks |
| --- | --- | --- |
| Bridge | `make contracts-build && bash tools/da/settlement-live.sh bridge` | `bridge_ranges`, `TestS3LiveRewindRestore` |
| Snapshot | `make contracts-build && bash tools/da/settlement-live.sh snapshot` | `TestTentativeFinalityConflict`, `TestTentativeCandidateConflict`, `TestReplayCheckpointAcceptedOutput`, `TestDAFinalizedColdPrefix`, `TestDAFinalizedSnapshot`, `exported_snapshot_batches`, `finalized_snapshot_interval`, `snapshot::finalized_snapshot_normal` |
| Safe replay | `make contracts-build && bash tools/da/settlement-live.sh safe` | `safe.test` and `unapproved.test` must each pass `TestSafeDAReplayOnEthereum` before the finalized recovery and fault checks |
| DA finalized | `make contracts-build && bash tools/da/settlement-live.sh da-finalized` | Verify stages 1–6 in the [publication check](../tools/da/live-check.sh), then complete the independent Safe replay |
| Penalty programs | `make contracts-build && bash tools/da/settlement-live.sh penalty-programs` | `TestHistoricalPenaltyApproval`, `TestDomainLocalPenalty`, `TestPenaltyRetirement`, `TestPublicPenaltyRangeRestart` |
| History programs | `make contracts-build && bash tools/da/settlement-live.sh history-programs` | `TestHistoricalProgramRetention` |
| Custody | `make contracts-build && bash tools/da/settlement-live.sh custody` | `TestInvalidCandidateWindow`, `custody_batches`, `TestCrossAcceptedComparison`, `TestInvalidCandidateExport`, `TestInvalidCandidateReleaseWindow`, `TestInvalidCandidateNativeWitness` |

Custody creates two Accepted endpoints and drives the local head through H1224 for the H98–102 cross-range release with the default 1,024-height window. The DA job uses no Prover or acceptance. Check `build/replay-da.*/da-stage-{1..6}.json` for the raw settlement results, authenticated scans and masks. Expect null, H2, H2, H2, H5 and H5 including the first offline read. The Snapshot job publishes H3–5 before accepting H2. Compare `authenticate` and `restart` in `da-prefix.json`. Both must show Finalized H2, DA H5 and complete bitmaps at their respective authenticated execution hashes. The restart retains authenticated H2 and clears only the DA index. The imported Snapshot test checks two distinct ways to close the H3 gap, a separate publication and a higher locally matched Finalized endpoint. See [M5](plans/m5.md#finalized-publication-progress).

## Dependency Updates

[Dependabot](../.github/dependabot.yml) checks Go modules, the Cargo and pnpm workspaces, GitHub Actions, the root Dockerfile, and the shared Layer 1 Compose file for version updates weekly. Related packages share a pull request according to the package-name rules in the configuration. For example, OpenTelemetry modules update together, and AWS SDK modules and Smithy form their own group. Dependencies outside the configured groups receive individual pull requests.

Review these pull requests with the corresponding [Check jobs](#github-actions). When changing a Layer 1 client image, check the [shared client pins](../tools/l1/compose.yaml) and verify that both ethPandaOps Prysm minimal images use the same release commit. All Settlement scenarios use this Compose file. Update Soldeer dependencies through `contracts/foundry.toml` and commit the resulting `contracts/soldeer.lock`.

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

### Export and verify V1 rules

Update the approved values in [Go protocol rules](../protocol/schedule.go), [Genesis](../genesis/native.go) and [Rust protocol rules](../crates/protocol/src/schedule.rs) as applicable. Keep the fixed addresses aligned across [Go](../genesis/addresses.go), [Rust](../crates/protocol/src/addresses.rs) and Solidity. Go generates [v1.json](../spec/protocol/v1.json) for deployment tools and cross-language checks. Editing it cannot change the client rules.

After an approved change, run the export command from the repository root and review the diff. For verification alone, skip the export and run the remaining commands. A stale file, a different Rust binding, a Solidity address mismatch or an unapproved runtime hash must fail the corresponding check.

```sh
METIS_EXPORT_PROTOCOL_V1=1 go test -count=1 ./genesis -run '^TestProtocolV1Spec$'
go test -count=1 ./genesis -run '^Test(ProtocolV1Spec|FixedSystemAddresses|ExecutionConfigurationCommitment)$'
cargo test --locked -p metis-protocol --lib -- protocol_v1_spec execution_configuration_commitment
make contracts-build
node tools/genesis/runtime-hashes.mjs
```

The runtime check compares compiled Hub, DepositEscrow and OperationsVault bytecode with the exported hashes and never writes the approved values. Review any difference before updating the native bindings and rebuilding dependent histories.

### Signature and history fixtures

Use two-space indentation for plain JSON in [spec/testvectors](../spec/testvectors). End new files with a newline. Preserve the exact bytes of existing migration inputs such as `state-delta.json`, whose digest is recorded in the manifest. Eight JSON fixtures use gzip:

- [Maximum transaction count penalty](../spec/testvectors/requests/TestMaximumCountPenalty.json.gz)
- [Oversized block](../spec/testvectors/execution-parameters/oversized.json.gz)
- [Oversized block with an incorrect hash](../spec/testvectors/execution-parameters/oversized-wrong-hash.json.gz)
- [Stale Open budgets](../spec/testvectors/execution-parameters/stale-open.json.gz)
- [Admission at transaction 0](../spec/testvectors/execution-parameters/admission-0.json.gz) and [transaction 64](../spec/testvectors/execution-parameters/admission-64.json.gz)
- [Penalty transitions](../spec/testvectors/execution-parameters/penalty-transitions.json.gz)
- [Scheduled backlog](../spec/testvectors/execution-parameters/scheduled-backlog.json.gz)

The refresh script selects signed request histories by Go test name (`requests/Test*.json` and `requests/Test*.json.gz`). The [KeyReveal commitment](../spec/testvectors/requests/key-reveal-commitment.json) has its own generator. Go compares formatted JSON bytes for plain histories and decompressed bytes for gzip histories. To check both formats against the development Genesis after building the contracts, run the following with the export variables unset.

```sh
go test -count=1 ./node -run '^Test(NativePayments|MaximumCountPenalty|ExecutionBlockSize|ExecutionHashArchive|SignedOpenParentBudget)$'
cargo test --locked -p metis-protocol --test consensus requests::request_histories -- --exact
cargo test --locked -p metis-execution-stf --test normal request_histories -- --exact
```

Use `node spec/testvectors/scripts/invalid-transaction.mjs` to reproduce the independently signed fee-width cases. Compare the sender, signing digests and raw envelopes with `spec/testvectors/invalid-transaction.json`. Run `go test -count=1 ./node -run '^TestInvalidTransaction'` and both Rust request history tests. Check the failure witness and subsequent NORMAL state against each signed history. Candidate bytes stay in the native audit inputs and private State export. Never copy them into the public Blob directory. For current settlement archives run `bash tools/da/settlement-live.sh maximum-recovery` on a fresh development chain. The single H6 Blob and the separate nine-Blob NORMAL publication exercise different properties. Run `bash tools/da/settlement-live.sh penalty-programs` for independent historical penalty approval and revocation.

Both Rust tests replay the request and production histories by default. Set `METIS_REQUEST_HISTORY_DIR` for the execution STF test to replay only the histories in a selected directory.

The offline refresh includes the [mixed production histories](../spec/testvectors/production). To rebuild just those fixtures, run the following after building the contracts. Check the authenticated parent, per-height signature counts and final roots in both implementations before accepting them.

```sh
METIS_REENTRY_EXPORT="$PWD/spec/testvectors/da" METIS_PRODUCTION_EXPORT="$PWD/spec/testvectors/production" go test -count=1 ./node -run '^Test(MixedProduction|ValidatorColdStart|ValidatorReentry|ConcentratedKeySettlement|KeyExpiryWithWithdrawals)$'
cargo test --locked -p metis-da-blob --test manifest
cargo test --locked -p metis-protocol --test consensus requests::request_histories -- --exact
METIS_REQUEST_HISTORY_DIR="$PWD/spec/testvectors/production" cargo test --locked -p metis-execution-stf --test normal request_histories -- --exact
```

The offline refresh also exports two empty-roster proofs and one index exhaustion step to [origin-queue-minbond](../spec/testvectors/origin-queue-minbond). To verify regeneration in isolation, compare the generated bytes and run the Rust checks below. The exhaustion step uses a synthetic last-index leaf at the maximum uint64 value. The following H2 transaction, Hub prefix, disposition and native witness come from normal execution.

```sh
vectors=$(mktemp -d)
METIS_COMBINED_EXPORT="$vectors" go test -count=1 ./node -run '^Test(ValidatorColdStart|EmptyRegistration|ValidatorIndexExhaustion)$'
for name in fresh.qualification.json empty.qualification.json index-exhausted.json
do
  cmp "$vectors/$name" "spec/testvectors/origin-queue-minbond/$name"
done
cargo test --locked -p metis-native-state qualification
cargo test --locked -p metis-protocol --lib eligible_sequencer_precludes_validator_production
cargo test --locked -p metis-protocol --test consensus requests::exhausted_sequencer_index -- --exact
```

To measure the two H260 histories independently, run each subtest in a separate process. The verbose output includes the final roots, system gas and witness sizes. The example uses the BSD `time` option for maximum resident bytes. With GNU `time`, use `-v` and convert the reported KiB to bytes. Keep the wall time for the entire test separate from single-height execution and proof generation.

```sh
mkdir -p build
go test -c -o build/expiry.test ./node
(
  cd node
  for production in self auction
  do
    METIS_FULL_KEY_EXPIRY=1 /usr/bin/time -l ../build/expiry.test -test.count=1 -test.timeout=45m -test.v -test.run "^TestConcentratedKeySettlement$/^${production}$"
  done
)
```

To refresh the process archives, choose unused output directories and run each network separately. The distributed export fixes the end at H15. The funds run ends after both withdrawals and can vary in height. Record the actual heads and BlockIDs from the exports in [M4](plans/m4.md#acceptance-evidence). Run the independent replays on the packed files.

```sh
make devnet-fixture-build
node integration/devnet/check.mjs --dir build/distributed
bash tools/replay/pack.sh build/distributed/export spec/testvectors/distributed-history.tar.gz
bash tools/replay/archive.sh distributed
node integration/devnet/node-recovery.mjs
node integration/devnet/funds-check.mjs --archive build/funds
bash tools/replay/pack.sh build/funds spec/testvectors/funds-history.tar.gz
bash tools/replay/archive.sh funds
```

Refresh the shared signature vector with `node spec/testvectors/scripts/native-signatures.mjs > spec/testvectors/native-signatures.json`.

After an approved signature change, update the native algorithm bindings and version policies in Go and Rust. Export the [signature specification](../spec/protocol/signatures.json) from Go and review its diff. The clients do not read this file at runtime. The final command checks the independent vector, which measures the proof length from the Genesis proof itself.

```sh
METIS_EXPORT_SIGNATURE_SPEC=1 go test -count=1 ./protocol -run '^TestNativeSignatureSpec$'
go test -count=1 ./protocol -run '^TestNativeSignature(Spec|PolicyVector)$'
cargo test --locked -p metis-protocol --lib signature::tests
node spec/testvectors/scripts/native-signatures.mjs | cmp - spec/testvectors/native-signatures.json
```

#### Refresh Ethereum development evidence

Use separate empty directories and Compose projects for the two independent `minimal` sources. Both client pairs must activate Amsterdam and Gloas at genesis. [Hoodi on-site acceptance](release.md#hoodi-on-site-acceptance) runs separately on request. Run `make contracts-build` once. For a fresh two-pair network use `bash tools/l1/up.sh` followed by `bash tools/l1/capture.sh "$L1"` with `METIS_L1_DATA` set to `$L1`. A running [historical window](plans/m0.md#prysm-devnet-regression) also exposes the required `source/` and `sources.json`. Keep both pairs running until the independent observations have been exported.

For the development Genesis source, copy the approved `authority.json` and `evidence.json` from `$L1/source` into `spec/genesis`. Keep the approved Metis manifest and state. Check that both observations confirm the authenticated finalized Beacon root and the same executed parent hash.

```sh
node tools/genesis/export-references.mjs spec/genesis "$L1/sources.json" > spec/testvectors/l1-reference.json
go run ./cmd/metis-node genesis generate --network spec/genesis > spec/genesis/commitments.json
go run ./cmd/metis-node genesis build --network spec/genesis
```

Set `KIND=source` for the development Genesis and `KIND=gloas` for the independent Gloas fixture. Run once for each corresponding live `$L1` with an unused output directory. The two archives must each include two successive execution observations, an alternate witness for the first update and the authenticated bid. When replacing the development source run `node spec/testvectors/scripts/committee-transition.mjs`. It writes `committee-transition.json`, `gloas-inherit.json` and `hoodi-boundary.json` under `spec/testvectors`. After updating the signed DA and state shard inputs regenerate `spec/testvectors/da/statements.json` with `node spec/testvectors/scripts/statements.mjs` and compare the statement digests in Go and Rust.

```sh
bash tools/l1/source-history.sh "$L1" "build/$KIND-history"
bash tools/replay/pack.sh "build/$KIND-history" "spec/testvectors/$KIND-history.tar.gz"
```

Work in an isolated checkout before replacing approved fixtures. `node tools/genesis/refresh-history.js --offline` uses archived L1 inputs and rewrites the development Genesis outputs, signed histories, MinBond and combined origin/queue/qualification samples. It also exports the source history’s L1Origin intervals and both full-block and state-block intervals, their over-budget transactions, public values and NORMAL inputs. Compare the regenerated outputs against the approved inputs before publishing. Rebuild the KeyReveal sidecar after refreshing the signature vector with `node spec/testvectors/scripts/key-reveal-commitment.mjs > spec/testvectors/requests/key-reveal-commitment.json`. Rebuild the independent auction cases with `node spec/testvectors/scripts/weighted-bids.mjs`. After refreshing signed histories, run `bash tools/genesis/refresh-da.sh` to rebuild the dependent single-Blob and two-Blob carriers, the three single-version backlog publications, and the signature journal and transport fixture. Refresh the execution-configuration and additional fresh Genesis references with `METIS_REFRESH_EXECUTION_CONFIG_VECTOR=1 METIS_REFRESH_FRESH_GENESIS_REFERENCE=1 go test -count=1 ./genesis -run '^Test(ExecutionConfigurationCommitment|FreshGenesisReference)$'`. Recompute the public network identity with `node spec/testvectors/scripts/public-wire.mjs > spec/testvectors/public-wire.json`. Rebuild the Hub prefix vector with `node spec/testvectors/scripts/hub-prefix.mjs`. See [signed history regeneration](../tools/genesis/refresh-history.js).

Regenerate the signed [schedule history](../spec/testvectors/schedule-history.json) after changes to Genesis or the auction encoding. The export uses the same installed V1 directory across the test activation. Compare the two signed records and replay the resulting archive in Rust.

```sh
METIS_SCHEDULE_HISTORY_EXPORT="$PWD/spec/testvectors" go test -count=1 ./node -run '^TestInstalledScheduleExtension$'
cargo test --locked -p metis-protocol -p metis-execution-stf --lib installed_schedule_history
```

<a id="predeploy-upgrade-history"></a>

**L2 predeploy upgrade history.** Build the [test contracts](../contracts/test/fixtures/HubFork.sol) with the pinned Foundry settings. The Go and Rust tests independently pin all three test runtime hashes. Keep replacement bytes, migration selectors and the Escrow-before-Hub dependency in the [Go](../node/predeploy_fork_test.go) and [Rust](../crates/execution-stf/src/normal/intervals.rs) fixtures. Release version rules carry only the approved hashes for these contracts.

The [Go execution release](../execution/upgrade.go) keeps the network schedule and compiled predeploy logic together across node startup, replay and estimation. Genesis files and Witnesses contain no executable upgrade instructions. Both Go and [Rust](../crates/execution-stf/src/normal.rs) check all due transitions without candidate access, then apply the selected steps in order. A step can replace code and issue SYSTEM calls independently through `PredeployState`. Each step must leave the approved code at both addresses.

After a deliberate fixture change, inspect the compiled layout and deployed bytecode before updating either expectation. Keep production V1 unchanged. Regenerate the [signed H1–H5 archive](../spec/testvectors/predeploy-fork.json) from Fresh Genesis, then check it without the export variable and replay it in Rust.

```sh
make contracts-build
go test -count=1 ./genesis -run '^Test(Hub|Escrow)ForkLayout$'
METIS_PREDEPLOY_FORK_EXPORT="$PWD/spec/testvectors" go test -count=1 ./node -run '^TestPredeployForkHistory$'
go test -count=1 ./node -run '^Test(PredeployForkRelease|PredeployForkHistory|ScheduledExecutionIntervals)$'
cargo test --locked -p metis-protocol -p metis-execution-stf --lib predeploy_fork_history
```

The archive contains the test timestamps, two Hub runtimes and one Escrow runtime, signed records, Witnesses, RLP execution headers, requests and NORMAL access lists. CL-only entries reference the last installed execution block. They create no new requests. Check [execution and custody](plans/m3.md#l2-predeploy-upgrade-mechanism) and [replay roots](plans/m5.md#l2-predeploy-replay-mechanism) before accepting refreshed inputs.

Rebuild the checkpoint ID and the protocol and history version combinations with `node spec/testvectors/scripts/history-checkpoint.mjs | cmp - spec/testvectors/da/history-checkpoint.json` and `node spec/testvectors/scripts/settlement-config.mjs | cmp - spec/testvectors/da/settlement-config.json`. The generators use explicit big-endian ABI words. The H2 examples isolate the version change with the same program. They do not approve a production H2 program.

### DA packing and settlement fixtures

Codec 1 projects the installed signed record to [compact bytes](design/da-settlement/publication.md#34-compactrecord-da-codec-1) within each Segment. Compare the recovered canonical SSZ to the signed source before comparing identities. Preserve the native history, signature vectors, fee inputs and protocol commitments for fixed endpoints. Use a separate checkout and output directory for candidates. Review the seven production JSON files for changes outside `Batch`, check `reentry.blob.gz` against that same source, and inspect the output paths in [refresh-da.sh](../tools/genesis/refresh-da.sh) before running it. Regenerate derived physical identities only after verifying the input history. Keep the live `accepted-range.json` independent of the local `current-range.json`.

Start with `make contracts-build` and `mkdir -p build`. Generate the reference bytes with `node spec/testvectors/scripts/compact.mjs > build/compact.json`. The generator uses native SSZ offsets, typed tree roots and the signed schedule history. It checks all 15 prefix lengths, 768 and 942 bytes for the two NONE layouts and the three scheduled streams. Check `da/compact.json` before updating `segment/`, `pair/`, `proven-stream.json`, the current and backlog ranges and `scheduled.json`. In `proven-stream.json`, `encodedBytes`, `compactExpandedBytes` and `expandedBytes` are L, Q and R respectively.

Replay a real UPDATE history with `node spec/testvectors/scripts/anchor.mjs | cmp - spec/testvectors/da/anchor.json`. The reference extracts the signed SSZ and calculates all 81 choices of same Segment, new Segment or new Batch. It also emits five invalid NONE streams with consistent frame lengths. Go and Rust must reject them before the first callback. For the unsigned H101–H106 codec example, compare the three `retryStreams` against the six independent SSZ inputs in `retries`. Run `go test -count=1 ./da -run ^TestCompactAnchorRetryBatches$` and `cargo test --locked -p metis-da-blob --lib compact::tests::cross_batch_publication_retries -- --exact`. H103 starts a Batch and carries the same full UPDATE as H101 and H102. H106 starts another Batch with no additional Anchor bytes. The source and Gloas signed archives include separate H2, H3 and H4 copies of the authenticated A → B retry. Inspect each height when replacing the archives. Run `go test -count=1 ./node -run '^TestPublishedOpenings$'` to check each original parent against the full native tree. For a candidate export set `METIS_OPENINGS_EXPORT="$PWD/build/openings"`. The [accepted Genesis](../spec/testvectors/da/accepted-genesis.tar.gz) is the public source package from the deployment that produced the checked Accepted vector. Preserve that association when regenerating the live input. Opening proofs are private inputs to the verifier. Keep their order aligned with `Prepared` when packing settlement fixtures.

Run `go test -count=1 ./storage ./node -run '^Test(ReplayEndpointOverlap|ReplaySourceReferenceWindow|OverlappingRetryCoverage)$'` for out-of-order UPDATEs. The [three-interval fixture](../node/testdata/overlapping-history.tar.gz) contains the public Genesis inputs and three authenticated successors at slots 48, 56 and 64. The test constructs a CL-only interval to slot 64 before publishing slot 48, then retries to slot 56. After releasing all references, only the first proof is restored. It must authenticate an interior observation without creating a published-slot entry. A truncated or incorrectly advanced lookup bound must produce a local error.

For a new capture, select a fresh Gloas network directory as `L1` while both reference pairs are running. Use a new directory for the collector and export. Keep the original fixture to reproduce its exact slots.

```sh
run=$(mktemp -d build/intervals.XXXXXX)
go run ./tools/devnet/l1-history --network "$L1/source" --l1-references "$L1/sources.json" \
  --seed-source-anchor --l1-history-dir "$run/storage" --count 3 --output "$run/export"
cp "$L1/source"/{authority.json,commitments.json,evidence.json,execution.l2state,manifest.json} "$run/export/"
```

The development settlement and indexed gates pin a deployment-specific program independently before publishing. Only the isolated binaries compiled with `-tags metis_dev_recovery` read `METIS_RECOVERY_APPROVAL`. The tests recheck the native source history and verify the actual KZG carrier, private openings and state. Omit the tag for ordinary builds. Keep the original native archive for signed and Safe controls.

#### Scheduled replay in both builds

Generate a candidate with `METIS_COMPACT_EXPORT="$PWD/build" go test -count=1 ./node -run '^TestScheduledHubBacklog$'`. Compare `build/scheduled.json` with the three independent streams in `build/compact.json` and check the Manifests, BatchIDs, versioned hashes and prefixes. After review, run the ordinary Go test without the export variable. Run each Rust filter once per build. Require one executed test each time. The default build verifies V1 and observes rejection of unsupported V2. Only the isolated debug build can process all five heights with the synthetic V2/V3 rules.

```sh
go test -count=1 ./node -run '^TestScheduledHubBacklog$'
cargo test --locked -p metis-execution-stf --test normal scheduled_hub_backlog -- --exact
cargo test --locked -p metis-da-blob --test segment scheduled_compact_replay -- --exact
(
  export RUSTFLAGS='--cfg metis_test_versions' CARGO_TARGET_DIR="$PWD/build/test-versions"
  cargo test --locked -p metis-execution-stf --test normal scheduled_hub_backlog -- --exact
  cargo test --locked -p metis-da-blob --test segment scheduled_compact_replay -- --exact
  cargo test --locked -p metis-da-blob --test aggregation
)
```

#### Packing and commitments

Check [V1 packing](design/da-settlement/publication.md#41-254-bit-blob-packing) against the [shared group](../spec/testvectors/da/blob-packing.json). In a separate checkout of [OP Stack v1.13.2](https://github.com/ethereum-optimism/optimism/blob/v1.13.2/op-service/eth/blob.go), call `eth.Blob.FromData` with 123 zero bytes followed by the 127 decoded `input` bytes. OP adds four header bytes. Compare raw bytes `[128,256)` to `packed` and to the first 128 bytes of Metis `da.Pack(input)`. For a full-Blob differential check, repeat the input and truncate to N bytes. Compare OP's encoding with Metis packing of `0x00 || BE24(N) || data` for N = 1, 27, 28, 59, 60, 91, 92, 123, 124, 126, 127, 128, 130043 and 130044. Only this comparison adds the OP header.

The [State shard generator](../spec/testvectors/scripts/state-shards.mjs) pins the ordered root of the six-record recovery history. When the carrier changes, rebuild the stream from the generator's unsigned records, with one NONE Segment per record and an empty dictionary. To obtain each headerless 130,048-byte payload's encoding independently, zero-extend the last payload and split it after 1,023 groups. Encode each part with OP after 123 zero bytes. Discard the first raw group from both results. Join the next 1,023 groups from the first result and the next group from the second. Compute each full KZG versioned hash and pass the ordered hashes to `blobHashRoot` in [blob-coverage.mjs](../tools/da/blob-coverage.mjs). Update the pinned root, regenerate `state-shards.json` with `node spec/testvectors/scripts/state-shards.mjs` and check it against the signed history with `go test -count=1 ./prover -run '^TestStateShardConnection$'`.

For tree changes run `make contracts-build` and create `build/`. Generate `node spec/testvectors/scripts/merkle-group.mjs > build/merkle-group.json` first. Check the ordered inputs, roots and proof order before copying the file into `spec/testvectors/da/`. Repeat with `manifest-abi.mjs` and `manifest-abi.json` after installing the tree vector. Regenerate the maximum record commitments with `METIS_MAX_RECORD_BLOBS="$PWD/build/maximum-record-blobs.json" go test -count=1 ./node -run '^TestMaximumEvidenceRecord$'`. Check the two single-Blob hash lists and the first seven Manifest words before copying that file. Regenerate the separate nine-Blob NORMAL vector with `METIS_NORMAL_RECORD_BLOBS="$PWD/build/normal-record-blobs.json" go test -count=1 ./node -run '^TestGroupedHistory$'`. Verify its nine ordered hashes and H3–H4 Manifest against `spec/testvectors/da/normal-record-blobs.json`. Run `make check-blob` without the export variable. Reserve `bash tools/genesis/refresh-da.sh` for changes to the underlying stream or signed fixtures in an isolated checkout.

Generate a candidate with `node spec/testvectors/scripts/statements.mjs > build/statements.json`. Review the stream, Manifest, ordered roots and commitments before replacing the shared statements. Check the [eight-word ABI](design/da-settlement/publication.md#51-manifest), ordered 1, 2 and 64 Batch cases and public inputs. Each comparison should succeed without output.

```sh
node --test tools/da/*.test.mjs
for name in compact merkle-group manifest-abi settlement-ranges state-shards statements; do
  node "spec/testvectors/scripts/$name.mjs" | cmp - "spec/testvectors/da/$name.json" || exit 1
done
```

The `merkle-group` generator independently counts omitted siblings for every legal group in the base and candidate trees. It checks the distribution of proof lengths, per-group changes and the aggregate reduction for every Batch above six Blobs.

Check the publication workload in a new directory. The test builds each signed history, freezes it, checks the intended height span and Blob count, then recovers and compares every record. With no destination it skips. Require all 24 cases, the ordered hashes in each JSON file and the complete Blob sizes.

```sh
(
  set -eu
  inputs=$(mktemp -d "$PWD/build/publication.XXXXXX")
  METIS_PUBLICATION_INPUTS="$inputs" go test -count=1 -v -timeout=45m ./node -run '^TestPublicationGasInputs$'
  for n in 1 2 5 6 7 8 11 12 13 18 19 24 25 65 78 79 128 129 133 193 248 249 255 256; do
    test -s "$inputs/$n.json"
    test "$(wc -c < "$inputs/$n.blobs")" -eq "$((n * 131072))"
  done
)
```

#### Development deployments

Run `make contracts-build` and start each live gate with a fresh local deployment. Set `RUN` to its `build/settlement.*` directory. Verify the successful receipts, ordered Blob counts, independent `CommonHead` including both roots, `VerifiedThrough`, final `TargetAcceptedID` and empty `Gap` before copying any output. Each deployment has its own identity and checkpoint. Keep private deployment files out of the shared archives.

| Command | Expected final height | Verified run output | Destination under `spec/testvectors/` |
|---|---:|---|---|
| `bash tools/da/settlement-live.sh safe` | 5 | H1–H2 acceptance and its public Genesis package, followed by H3–H5 recovery through both the archive and Beacon | `da/accepted-range.json`, `da/accepted-genesis.tar.gz` and regenerated `da/published-openings.json` |
| `bash tools/da/settlement-live.sh capacity-range 133` | 40 | `capacity-range-history.tar.gz` for 133 + 1 | `settlement-capacity/history.tar.gz` |
| `bash tools/da/settlement-live.sh capacity-range` | 70 | `capacity-range-history.tar.gz` for 256 + 1 | `settlement-capacity/history-256.tar.gz` |
| `bash tools/da/settlement-live.sh capacity` | 70 | Separate 256 and 1 Blob acceptances | Local cost and replay evidence only |
| `bash tools/da/settlement-live.sh maximum-recovery` | 6 | `maximum-recovery-history.tar.gz` with one final Blob | `settlement-capacity/maximum-recovery-history.tar.gz` |
| `bash tools/da/settlement-live.sh history-programs` | 5 | Accept H2 with the native-only development verifier, disable that configuration and accept H5 with the DA recovery verifier. Reopen both archive receipts after restart. | Local only |
| `bash tools/da/settlement-live.sh snapshot` | 5, then 6 and 8 | Recover H5 from an H2 snapshot and compare the signed and unsigned exports. Verify the next Accepted at H6 and continue native replay to H8 after rotation. | Local only |
| `bash tools/da/settlement-live.sh bridge` | 18 | Enabled Outbox, two messages, H18/E17 recovery and Rust `bridge_ranges` | Local only |
| `bash tools/da/settlement-live.sh bridge-penalty` | Accepted penalty, then its first NORMAL successor | `da-recovered.json` matches the penalty Head and AcceptedID with an empty Gap. `bridge-penalty-continuation.log` checks the first outbound message, receipt and Outbox root against the native chain. | Local only |

For each exported pair run `cargo run --locked --quiet -p metis-da-blob --bin verify-da -- "$RUN/$NAME.inputs.json" "$RUN/$NAME.blobs"` with the matching prefix, for example `first`, `next`, `maximum` or `capacity`. Compare the output network, ordered IDs, height and execution-time interval, three commitments and total Blob count to that run's Prepared list and acceptance. Exercise publication and branch replacement separately with `bash tools/da/settlement-live.sh da-finalized`, `bash tools/da/indexed-live.sh` and `bash tools/da/settlement-reorg.sh`.

The Safe gate runs `bash tools/da/replay-fault-check.sh "$RUN" next`. To repeat it after shutdown, keep both one-Blob exports, the closed producer, recovered node, Prepared archive, publication evidence and captured History including `2.alternate.history.json`. Run outside the original Compose environment with Docker and the AWS CLI available. Without a Compose project or archive config the script populates a disposable local bucket from the saved Blobs. It uses `inputs export --l1-evidence` with the H5 AcceptedID for both closed nodes. The live gate also compares that output with a direct L1 export.

The snapshot gate runs the same fault check immediately after importing H2. Later rotation tests can advance the original directory. To repeat after shutdown, set `RUN` to the absolute deployment directory and `SNAPSHOT` to its completed `snapshot.*` subdirectory. Import a fresh H2 seed from the saved export. Malformed History must leave an H5 gap, zero published heights and no installed generation. Retrying from the same seed must reach the producer's H5 head.

```sh
seed=$(mktemp -d "$RUN/seed.XXXXXX")
jq --arg dir "$seed/full" --arg net "$RUN/source" '.Dir=$dir | .Network=$net' \
  "$SNAPSHOT/full.json" > "$seed/full.json"
go run -tags metis_dev_recovery ./cmd/metis-node snapshot import \
  --route "$RUN/route.json" --config "$seed/full.json" \
  --history-version "$(jq -er .HistoryVersion "$SNAPSHOT/trust.json")" \
  --accepted-id "$(jq -er .AcceptedID "$SNAPSHOT/trust.json")" \
  --checkpoint-id "$(jq -er .RegisteredID "$SNAPSHOT/trust.json")" \
  "$SNAPSHOT/snapshot.json"
bash tools/da/replay-fault-check.sh "$RUN" next --snapshot-datadir "$seed/full"
```

For each Safe and maximum-recovery run, execute `node tools/da/check-publication-export.mjs "$RUN" safe` or `node tools/da/check-publication-export.mjs "$RUN" maximum-recovery` respectively. The check reorders the log selection in a private copy, then changes one input per case. Both exports must reject the old registration wrapper, two-word events, a different group, missing first publication, incorrect ordering and a changed registration, publication or acceptance log index. Keep the original receipts and blocks for independent verification.

Both exporters run the Rust `verify-da` binary through Cargo to check the ordered Blob files against the accepted inputs and commitments. The default and Safe gates flip one low bit of the first field prefix of the H1–H2 Blob in a copy. The modified Blob still has canonical padding. Its KZG commitment must fail verification before the exporter writes a vector.

Re-export the first range with `node tools/da/export-accepted-range.mjs "$RUN"`. Compare the registered bytes, stream, BatchID, public values, receipt and AcceptedID with that deployment. To reproduce an archive, run `node tools/da/pack-settlement-fixture.mjs "$RUN"` with the same scenario arguments as the live gate. For independent replay, select the [matching Rust test](../crates/execution-stf/README.md#reproduction).

When replacing the Safe vector, export only the five public Genesis files from the same run. Review the archive and the acceptance together, then install both under `spec/testvectors/da/` before regenerating the parent openings.

```sh
COPYFILE_DISABLE=1 tar -czf "$RUN/accepted-genesis.tar.gz" -C "$RUN/source" \
  authority.json commitments.json evidence.json execution.l2state manifest.json
tar -tzf "$RUN/accepted-genesis.tar.gz"
```

Run `METIS_OPENINGS_EXPORT="$PWD/build/openings" go test -count=1 ./node -run '^TestPublishedOpenings$'`. Review `build/openings/published-openings.json` against the previous parent roots and copy it to `spec/testvectors/da/published-openings.json`. Run `go test -count=1 ./da -run '^TestPackedSettlementBlobs$'` to verify that the new parent consensus root opens the Published value used to recover the first Batch.

Keep a passing deployment-bound archive when its inputs are unchanged. For changed roots, export a complete new signed history. Use a fresh deployment and empty data directories for the entire build, including the node, proof programs and contracts. The protocol version alone cannot distinguish development builds. To roll back, restore the matching build and fixtures together.

Unset `METIS_CAPACITY_RUN`, `METIS_RECOVERY_SETTLEMENT` and `METIS_MAX_RECORD_BLOBS`. After reviewing the deployment fixtures, run `make check-blob`, `forge test --root contracts --match-contract '^L1SettlementTestVectors$'`, `go test -count=1 ./internal/l1sync ./internal/publication ./prover`, `cargo test --locked -p metis-execution-stf --test normal capacity_batch` and `cargo test --locked -p metis-execution-stf --test normal maximum_recovery_settlement`. Use `bash tools/da/settlement-reorg.sh` for the separate branch replacement and restart check.

For a new development proof under a second approved program, supply `--proof-config-hash 0x...` to `node tools/da/accept-local.mjs WORK NAME FORK`. The script checks the enabled route on chain. In `--resume` mode, an existing receipt retains its own key even after disablement.

Use the scenario-specific producers when refreshing the live archives for the wallet, five-process network, operating funds and L1 settlement. [Wallet](plans/m0.md#m05-wallet-transaction-interval-vector) · [Five-process network](plans/m4.md#development-of-the-five-process-core-network) · [Operating funds](plans/m4.md#cost-reconciliation-and-operating-funds) · [L1 capacity settlement](plans/m5.md#single-transaction-settlement-and-resource-bounds) · [L1 maximum recovery settlement](plans/m5.md#independent-publication-and-settlement-of-a-maximum-recovery-round-penalty-block)

Use the [development plan](plans.md) to find milestone acceptance evidence for a height, network identity, or protocol behavior. To set up a devnet for ongoing use, see the [devnet guide](guides/devnet.md).

#### Rebuild native proof inputs

Use the two [fixture indices and archives](design/da-settlement/proof.md#native-delivery-fixtures) from one checkout. Install the locked JS and contract dependencies, then run the following from the root. The tests read only the bundled inputs. Check both Go subtests, both JS inventory cases, the Rust delivery test and all three archive replays. A clean run needs neither a running node nor prover credentials.

```sh
make contracts-build
unset METIS_REPLAY_PROOF_INPUTS METIS_CAPACITY_RUN METIS_RECOVERY_SETTLEMENT
go test -count=1 -v ./prover -run '^Test(ReplayProofInputs|StateShardConnection)$'
node --test tools/da/manifest.test.mjs
cargo test --locked -p metis-execution-stf --test delivery --test normal -- archived_proof_inputs capacity_batch maximum_recovery_settlement
cargo test --locked -p metis-da-blob --test aggregation --test settlement --test segment
cargo test --locked -p metis-protocol --test signature_batch --test state_shards
```

To refresh after a reviewed archive change, set `METIS_REPLAY_PROOF_INPUTS` to a new empty directory for `go test -count=1 ./prover -run '^TestReplayProofInputs$'`. Inspect both `proof-inputs-*.json` against the corresponding archive. Check each ordered member, the H39 intermediate state, facts, journals, dependencies and the distinction between accepted and synthetic public values. Copy only reviewed indices into `spec/testvectors/da/`, clear the variable and repeat the checks above. A production run additionally requires the [complete delivery and external checks](guides/da-settlement.md#checking-a-proof-delivery).

#### Measure Codec 1

The Go and Rust CI jobs each install Node.js and compile the current measurement driver and adapter in the checkout. To check these interfaces locally, run `node tools/da/benchcodec/run.mjs --check go` and `node tools/da/benchcodec/run.mjs --check rust`. The DA benchmark scripts use only Node.js built-ins. The paired performance comparison runs separately.

Use separate checkouts, a fresh output path, `/usr/bin/time` and the locked dependencies for each checkout. Build the old contract dependencies in its own checkout if necessary. The [driver](../tools/da/benchcodec/run.mjs) creates temporary Go and Rust test sources exclusively and removes its own files even on compilation failure. Keep the original fixtures read-only and both trees idle during the run. Prepare the baseline once:

```sh
mkdir -p build
git worktree add --detach build/codec-old c8f28ee00e5f6c263c142951562b46632bee1b74
```

To repeat the [historical CSV](plans/m5-codec.csv) only, use Python 3.10 or later with assertions enabled and the driver pinned at `5a8a1d87`. That driver reads the baseline's signed inputs. Compare layout and commitment fields separately from machine-dependent timings.

```sh
git worktree add --detach build/codec-compact 5a8a1d87bc53cb3742bf8d81686fdae703d0aae3
python3 build/codec-compact/tools/da/benchcodec/run.py build/codec-old build/codec-compact build/codec-historical
python3 build/codec-compact/tools/da/benchcodec/report.py build/codec-historical > build/codec-historical.csv
```

For a current comparison, keep the same `build/codec-old` checkout and run the commands below. Both versions use the current signed capacity fixture. Run `go test -count=1 ./node -run '^TestPublishedOpenings$'` to check the parent openings at all possible split heights. The historical Rust frame timer includes the legacy record boundary check. The current frame timer covers bounded decompression, with conditional record preflight included in the visit and full timers.

```sh
node tools/da/benchcodec/run.mjs build/codec-old . build/codec-run
node tools/da/benchcodec/report.mjs build/codec-run > build/codec.csv
go test -run '^$' -bench '^(BenchmarkReplayDictionary|BenchmarkPreparedHistory)$' -benchmem -count=5 ./da
bash tools/da/indexed-backlog.sh
```

Repeat the last two commands in the baseline checkout. The driver runs each implementation separately in old/new order, first Go, then Rust release. Keep the complete output directories, including each Batch's JSON Manifest. The [report](../tools/da/benchcodec/report.mjs) checks coverage of every height in all three modes, pairs five rounds after warmup and takes the median of per-round totals, using the peak `heapInUse` within each round.

Compare `*.semantic` for signed and canonical native bytes, RecordHash, signing statements and roots. The report checks the last step of every `*.fold` against its Manifest and compares all steps for matching Batch intervals across modes. Across implementations, dictionaries, Auth and BlockID steps must match at common endpoints. The Replay commitment diverges from the first height whose public projection drops original bytes. Use `heights.csv` to compare delivered, wire and SSZ lengths by height after a split.

`segments` in [the measured CSV](plans/m5-codec.csv) lists `count:codec:q:e` in order. `tx` counts groups of up to six positions per Batch. `groups` counts occupied 127-byte payload groups. `tail` sums unused payload bytes. All time columns are nanoseconds. `bytes` and `allocs` measure Go allocation deltas including archive reads for the Builder; `heapInUse` samples the heap after construction and reads. Check `go.log` and `rust.log` for whole-process peak resident memory. Use `go tool cover -html=build/codec-run/new/calls.out -o build/calls.html` in the matching tree to inspect the separate one-pass counts. The idle profile checks five appends and one seal across ten probes. See [measurement boundaries and results](plans/m5.md#compact-record-measurements).

### Publication gas comparison

Use a checkout that includes the individual-leaf baseline A at `85ea9050772c55380c3045caeab86d2e68bde9d1`, the current contracts and their installed dependencies. Use Foundry with Amsterdam support, solc 0.8.39, Go and Node.js. The current comparison used Foundry 1.11.0. The archived comparisons used 1.10.1. From the repository root run the following commands.

```sh
make contracts-build
bash tools/da/benchcoverage/publication/run.sh
```

The script prints the evidence directory. It builds the same driver against each snapshot’s Go and Solidity sources. Use each snapshot’s encoder and proof implementation through the two benchmark adapters. Both sides use Full registration and Compact continuation. Inspect `build.txt` for source identities and tool versions. It creates signed histories with `TestPublicationGasInputs`, collects one real Batch per size and checks recovery before exporting the Prepared JSON and raw Blobs in `batches/`. To replay those exact inputs, copy that directory into a fresh work directory and pass the work directory as the script's first argument. Keep prior evidence separate. Source and compiler artifacts are under `A/` and `C/`. Before writing any files, the generator checks that its schedule contains 24 distinct sizes. The input check requires the exact set of 24 JSON and Blob pairs, including when reusing a directory. The harness regenerates KZG sidecars and uses disposable accounts on an isolated Amsterdam Anvil instance with independent snapshots. Each pair uses the same proxy, authorized senders, nonce sequence and ranges. Deployment, permissions, schedule setup and settlement are excluded.

Check `receipts/` for calldata, position hashes, logs, post-call bitmaps and type-3 receipts. To recheck the results, set `WORK` to a copy of the evidence directory. The first command below checks the inputs only. The second checks compiler settings, storage, selectors and paired receipts before rewriting both CSVs. It checks each event's transaction and block hashes against its receipt and the current publisher's BatchID and root against the exported Batch.

```sh
script="$PWD/tools/da/benchcoverage/publication/summarize.mjs"
(cd "$WORK" && node "$script" --inputs)
(cd "$WORK" && node "$script")
```

`transactions.csv` retains failures and orphaned calls. In `reorg` only the last registration remains canonical. With 16 activations at N=133, 193 and 255, compare the second and third `reorg` receipts. The same signed transaction must change from continuation to registration plus publication after the rewind and stay within its 400,000 gas limit. `missing` measures a failed compact transaction separately. `summary.csv` reports successful canonical execution and Blob Gas separately, counting calldata zero bytes and grouping execution by method. For each matched transaction the calldata difference must equal 32 times the proof node difference. Check 60 paired successes and both event formats independently. Compare normalized extents, ordered hashes and the shared 224 Manifest bytes. Each side must use its own root and ID. Run `bash tools/da/benchmark-coverage.sh` for reverse-order publication, repeats and 64-Batch settlement. Reproduce the older old/flat source substitution experiment using that entire checkout at `85ea9050`. The recovery benchmark uses its own historical snapshots. Compare with [M5 measurements and limitations](plans/m5.md#fixed-six-blob-publication).
