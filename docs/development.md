# Build and Development Checks

Run the commands on this page from the repository root. Install Git, Make, Go, rustup, Foundry, Node.js and pnpm. For `make check`, install jq for offline L1 capture, start Docker and install the AWS CLI (`aws`) for the local S3 fixtures. See the [Makefile](../Makefile) and [CI workflow](../.github/workflows/check.yml) for toolchain selection and CI steps.

Run `go run ./cmd/metis-node --help` to list the standalone node, Genesis, replay, and maintenance commands. Run `go run ./cmd/metis-node run --help` for the standalone node startup options. The development member commands live under `go run ./tools/devnet/command --help`.

`internal/noderun` owns node process configuration, local identity, network and RPC startup, and history maintenance. `internal/devnet` provisions the development topology and supplies its role and bootstrap settings to the same node runtime.

```sh
make bootstrap && make check
```

Bootstrap needs network access to update Rust stable, including rustfmt and Clippy, install the latest golangci-lint with the current Go toolchain, and restore project dependencies from the lockfiles. The JavaScript and Devnet jobs select pnpm and Node.js from the root `package.json`. CI resolves the latest stable Go, Rust, and Foundry releases. The development DA audit tools use the latest stable Node.js. System contracts use Solidity 0.8.39, the Amsterdam EVM and the via-IR compiler pipeline. The default optimizer uses 200 runs. Both bridge dispatchers and the `DeployL1.s.sol` deployment script use one run.

`make bootstrap` and the CI jobs that use nextest run `make bootstrap-nextest`. The target uses a fixed revision of the [official installer](https://nexte.st/docs/installation/pre-built-binaries/) to download the latest stable prebuilt release for the host. Install Bash, curl, tar, gunzip and a SHA-256 tool such as `shasum` or `sha256sum`. The installer checks the archive checksum and the [nextest runner](../tools/nextest.sh) checks that the executable reports a stable cargo-nextest version before replacing `.local/bin/cargo-nextest`.

Run `bash tools/nextest.sh --check` to check the installed binary offline and `bash tools/nextest.sh --version` to see its version. Replay, settlement and [L1 capture](guides/genesis-and-l1.md) use the repository copy directly and look on `PATH` only when it is absent. Rerun `make bootstrap-nextest` to refresh the local copy. Installations at different times can resolve different releases.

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
| `make contracts-build && pnpm --filter @metisl2/tools test` | Build the contracts and run the tools tests, including Outbox proofs, checkpoints, DA benchmarks, L1 capture and Go test selection |
| `pnpm --filter @metisl2/integration test` | Run the devnet integration tests used by `make integration-check` |
| `make test` | Build the contracts and run pnpm workspace tests, the Chromium bridge tests, seven devnet scenarios, and Go, Rust, and Solidity tests |
| `make check` | Run the local build, lint, workspace, devnet, Go fixture, Blob, replay and CLI checks |
| `make check-go-fixtures` | Exercise bid journal capacity, disk-full recovery and four S3 publication tests using Docker and the AWS CLI |
| `make check-cli` | Build the four production commands and verify their command trees, help and argument validation |
| `make check-docker` | Check release tag naming and build and test the Node, DA, and Executor container images locally with Docker and jq |
| `make check-blob` | Build contracts and run the Go, Rust, and Solidity Blob checks |
| `make check-replay` | Build contracts and run the Go and Rust Blob checks, cross-language claim proofs, six archive replays, [offline L1 capture](plans/m4.md#embedded-l1-synchronization), interval Witness checks, and queue checks |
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

The Go job runs [six additional fixtures](../tools/go-fixtures.sh). Only `TestBidUpdateCapacity` gets `METIS_BID_PRESSURE=1`. The indexer fills a dedicated 32 MiB tmpfs. The S3 cases use a disposable Rustack bucket with local test credentials. Run `bash tools/executor/storage.sh` separately for the heavier incremental publication workload.

The [Go test runner](../tools/run-go-tests.mjs) checks `go test -json -count=1` events for each named test and required subtest, including its parent. Run each parent with independent acceptance criteria separately. Use `--require-subtest=NAME` once per required result under that parent. Names are literal Go event paths, including dots and nested paths such as `proof/observed/later`. This keeps other children enabled and detects omissions even when Go emits no skip event. For a variable set of inputs, put the checks in named subtests and iterate over the inputs inside each check. Go numbers repeated names, so a single base name cannot prove that every input was checked. A precompiled command runs through `go tool test2json` with the same checks. A skip, failure, missing run or pass, incomplete package result or nonzero exit fails the command. Each named Rust replay runs separately with `bash tools/nextest.sh run --locked`, `--no-tests=fail` and `-- --exact NAME`. Ignored cases add `--run-ignored=only`. Ordinary workspace suites retain their normal test selection.

Reproduce the Solidity dependency installation from the checkout using the following commands.

```sh
git cat-file -e HEAD:contracts/soldeer.lock &&
  make bootstrap-contracts &&
  git diff --exit-code HEAD -- contracts/soldeer.lock
```

Then run `make bootstrap-go bootstrap-rust bootstrap-nextest bootstrap-js && go mod tidy -diff && make check && make check-docker` to reproduce the workflow checks locally. After the dependency checks above, use the commands below to reproduce an individual job. The local commands build the contracts where required.

| Job | Local command |
| --- | --- |
| Solidity | `make contracts-build lint-contracts test-contracts check-blob-solidity` |
| Go | `go mod tidy -diff && make build-go lint-go test-go check-go-fixtures` |
| Rust | `make build-rust lint-rust test-rust` |
| JavaScript | `make lint-js test-js test-bridge-browser` (on Linux, install browser system dependencies with `pnpm --dir bridge-spa exec playwright install-deps chromium`) |
| Replay | `make check-replay` |
| Devnet | `make check-cli integration-check` |
| Docker | `make check-docker` |

Rerun failed jobs to reuse an available Solidity artifact. If the artifact has expired, rerun the entire workflow.

Devnet runs `node-recovery.mjs` as part of `make integration-check`. It verifies a standalone Full restart with the same identity, history source failover, the Common Head and pruning boundary after interruption, and independent Go and Rust replay.

The [Recovery Regression workflow](../.github/workflows/recovery.yml) runs on pull requests and daily at 20:17 UTC on the default branch and supports manual runs. It checks on-chain Sequencer key rotation and backup relay recovery, independent network instances sharing a ChainID, and Go signing, installation, history source, and RPC tests with the race detector. Reproduce it by running the Solidity dependency installation above, then `make bootstrap-rust bootstrap-js && make -k recovery-check`. The individual targets are `check-operator-rotation`, `check-network-isolation`, and `test-go-recovery-race`.

The [Settlement Regression workflow](../.github/workflows/settlement.yml) runs on pull requests and daily at 21:43 UTC on the default branch. To run all four scenarios manually, select **Actions → Settlement Regression → Run workflow**. Each scenario starts a separate minimal-preset Ethereum network. The jobs run independently, even if one fails.

After installing the locked dependencies and running `make bootstrap-nextest`, start Docker with Compose v2 or later and install jq and ripgrep. For Bridge and the [offline Indexed check](plans/m5.md#archive-replay-and-settlement-tags), also install the AWS CLI (`aws`). Each test configures one local S3 bucket with test credentials. No AWS account is required. Run these commands from the repository root. CI calls the same entry point. Each scenario checks its own results before exiting.

| Scenario | Local command | Required checks |
| --- | --- | --- |
| Bridge | `make contracts-build && bash tools/da/settlement-live.sh bridge` | Cached first delivery, indexed wallet and queue recovery, `bridge_ranges` and `TestS3LiveRewindRestore` in a fresh local bucket |
| Snapshot | `make contracts-build && bash tools/da/settlement-live.sh snapshot` | `TestDAFinalizedColdPrefix`, `TestReplayCheckpointAcceptedOutput`, `TestDAFinalizedSnapshot`, signer protection, state rotation, Gateway recovery, `exported_snapshot_batches`, `finalized_snapshot_interval`, `snapshot::finalized_snapshot_normal` |
| Safe replay | `make contracts-build && bash tools/da/settlement-live.sh safe` | The precompiled `safe.test` must pass `TestSafeDAReplayOnEthereum` before the finalized recovery and fault checks finish |
| DA finalized | `make contracts-build && bash tools/da/settlement-live.sh da-finalized` | Six ordered stage files and independent Safe replay |

Safe and Snapshot use the [Accepted evidence check](../tools/da/check-accepted.sh) shared with the reorg scenario. Set `RUN` to the absolute settlement directory. Run `bash tools/da/check-accepted.sh "$RUN"` offline to check every evidence file against its own registration under all nine identity cases. With the Snapshot archive, run `METIS_ACCEPTED_ARCHIVE="$RUN" node --test tools/da/check-accepted-selection.mjs`. The gate must reject a missing check, an empty selection and a corrupted second proof even when `#01` results are filtered. The corruption test works on a copy.

The DA job uses no Prover or acceptance. Check `build/replay-da.*/da-stage-{1..6}.json` for the raw settlement results, authenticated scans and masks. Expect null, H2, H2, H2, H5 and H5 including the first offline read. The Snapshot job publishes H3–5 before accepting H2. Compare `authenticate` and `restart` in `da-prefix.json`. Both must show Finalized H2, DA H5 and complete bitmaps at their respective authenticated execution hashes. The restart retains authenticated H2 and clears only the DA index. The imported Snapshot test checks two distinct ways to close the H3 gap, a separate publication and a higher locally matched Finalized endpoint. See [M5](plans/m5.md#finalized-publication-progress).

## Dependency Updates

[Dependabot](../.github/dependabot.yml) checks Go modules, the Cargo and pnpm workspaces, GitHub Actions, the root Dockerfile, and the shared Layer 1 Compose file for version updates weekly. Related packages share a pull request according to the package-name rules in the configuration. For example, OpenTelemetry modules update together, and AWS SDK modules and Smithy form their own group. Dependencies outside the configured groups receive individual pull requests.

Review these pull requests with the corresponding [Check jobs](#github-actions). When changing a Layer 1 client image, check the [shared client pins](../tools/l1/compose.yaml) and verify that both ethPandaOps Prysm minimal images use the same release commit. The four existing CI scenarios use this Compose file. Update Soldeer dependencies through `contracts/foundry.toml` and commit the resulting `contracts/soldeer.lock`.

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

Use two-space indentation for plain JSON in [spec/testvectors](../spec/testvectors). End new files with a newline. Preserve the exact bytes of existing migration inputs such as `state-delta.json`, whose digest is recorded in the manifest. Large histories use compact JSON compressed with gzip. Examples include the following boundary cases.

- [Maximum transaction count penalty](../spec/testvectors/requests/TestMaximumCountPenalty.json.gz)
- [FIFO before and after a transaction penalty](../spec/testvectors/requests/TestInvalidTransactionFIFO.json.gz)
- Maximum-size candidate with the [first](../spec/testvectors/execution-parameters/admission-0.json.gz) or [last](../spec/testvectors/execution-parameters/admission-64.json.gz) transaction rejected
- [Oversized block](../spec/testvectors/execution-parameters/oversized.json.gz)
- [Oversized block with an incorrect hash](../spec/testvectors/execution-parameters/oversized-wrong-hash.json.gz)
- [Stale Open budgets](../spec/testvectors/execution-parameters/stale-open.json.gz)

The [refresh script](../tools/genesis/refresh-history.js) selects Go tests from `requests/Test*.json` and `requests/Test*.json.gz`. It derives the names of `TestInvalidTransactionA` through `TestInvalidTransactionD` from the [independent admission cases](../spec/testvectors/invalid-transaction.json) and runs their common parent `TestInvalidTransaction`. `TestAdmissionAtCandidateLimit` exports both `admission-*.json.gz` files. Register any new generator whose name differs from its outputs and include new execution fixtures in `executionFiles`. The script checks the staging directory for every expected request history and listed execution fixture before replacing approved files. An absent or empty output stops the refresh. The [KeyReveal commitment](../spec/testvectors/requests/key-reveal-commitment.json) has its own generator.

Go compares formatted JSON bytes for plain histories and decompressed bytes for gzip histories. To check both formats against the development Genesis after building the contracts, run the following with the export variables unset.

```sh
go test -count=1 ./node -run '^Test(NativePayments|MaximumCountPenalty|ExecutionBlockSize|ExecutionHashArchive|SignedOpenParentBudget)$'
go test -count=1 -v ./node -run '^Test(InvalidTransaction(Prefix|Ancestor|Funding|FIFO|Reveal|Settlement)?|AdmissionAtCandidateLimit)$'
cargo test --locked -p metis-protocol --test consensus requests::request_histories -- --exact
cargo test --locked -p metis-execution-stf --test normal -- --exact request_histories maximum_transaction_penalty
```

Both Rust `request_histories` tests replay the request and production histories by default. Set `METIS_REQUEST_HISTORY_DIR` for the execution STF test to replay only the histories in a selected directory.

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

Set `KIND=source` for the development Genesis and `KIND=gloas` for the independent Gloas fixture. Run once for each corresponding live `$L1` with an unused output directory. The two archives must each include two successive execution observations, an alternate witness for the first update and the authenticated bid. Regenerate the committee and inheritance samples with `node spec/testvectors/scripts/committee-transition.mjs` when replacing the development source. The script writes both JSON files under `spec/testvectors`. After updating the signed DA and state shard inputs regenerate `spec/testvectors/da/statements.json` with `node spec/testvectors/scripts/statements.mjs` and compare the statement digests in Go and Rust.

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

For a ResultBody change, regenerate the signed and unsigned history together. With the same V1 Genesis authority, run `node tools/genesis/refresh-history.js --offline` to regenerate the [two-Batch pricing history](plans/m5.md#authenticated-price-replay) from its source archive along with the schedule and predeploy fixtures. Refresh the live and deterministic fixtures separately. A price changes BodyRoot, the signed BlockID, successor links and all dependent commitments. The candidate budget, Open, original transaction envelopes and receipt format retain their definitions.

Start a fresh development deployment with matching binaries, DA codecs, proof programs and fixtures. Replay deployed history at its approved activation boundaries. If versions disagree, stop signing and publishing. Preserve signed records, published Batches and the last trusted CommonHead. Restore a matched baseline only in an isolated run without irreversible effects. Reconcile existing on-chain effects against the applicable history before resuming.

Codec 1 projects the installed signed record to [compact bytes](design/da-settlement/publication.md#34-compactrecord-da-codec-1) within each Segment. Compare the recovered canonical SSZ to the signed source before comparing identities. For a codec-only change, preserve the native history, signature vectors, fee inputs and protocol commitments for fixed endpoints. Use a separate checkout and output directory for candidates. Review the seven production JSON files for changes outside `Batch`, check `reentry.blob.gz` against that same source, and inspect the output paths in [refresh-da.sh](../tools/genesis/refresh-da.sh) before running it. Regenerate derived physical identities only after verifying the input history. Keep the live `accepted-range.json` independent of the local `current-range.json`.

Start with `make contracts-build` and `mkdir -p build`. Generate the reference bytes with `node spec/testvectors/scripts/compact.mjs > build/compact.json`. The generator uses native SSZ offsets, typed tree roots and the signed schedule history. It checks all 15 prefix lengths, 784 and 958 bytes for the two NONE layouts and the three scheduled streams. Check `da/compact.json` before updating `segment/`, `pair/`, `proven-stream.json`, the current and backlog ranges and `scheduled.json`. In `proven-stream.json`, `encodedBytes`, `compactExpandedBytes` and `expandedBytes` are L, Q and R respectively.

#### Invalid transaction fixtures

Regenerate the [independent admission cases](../spec/testvectors/invalid-transaction.json) with `node spec/testvectors/scripts/invalid-transaction.mjs | cmp - spec/testvectors/invalid-transaction.json`. The script signs raw RLP fields so host transaction integer limits cannot determine the expected outcome. For the two creation cases, concatenate the prefix, the specified number of zero bytes and the suffix. Run the [node cases](plans/m2.md#transaction-admission-and-discipline) and [signed and conditional State replay](plans/m5.md#invalid-transaction-replay) to compare first failures and successor roots. Keep the transaction index and reason out of the ReplayRecord.

#### Conditional Anchor fixtures

Run `node spec/testvectors/scripts/anchor.mjs | cmp - spec/testvectors/da/anchor.json`. The generator reads the signed source archive and builds the Anchor SSZ, compact records, all 81 Segment and Batch partitions, and the H101–H106 retries independently. Run `node --test tools/da/manifest.test.mjs` to check the generator and the capacity and maximum-recovery layouts. Each entry keeps the compact length separate from its optional Anchor.

After `make contracts-build`, run `METIS_OPENINGS_EXPORT="$PWD/build/openings" go test -count=1 -timeout=45m ./node -run '^TestPublishedOpenings$'`. For unchanged inputs, `cmp build/openings/published-openings.json spec/testvectors/da/published-openings.json` must succeed. The test replays native histories, including the capacity parents, and opens the Accepted fixture’s original Genesis. Preserve signed records, full INVALID_PAYLOAD inputs and accepted carrier identities. Include the ordered private opening array in the corresponding proof input JSON.

To replace the Accepted fixture, use a separate checkout and set `RUN` to the verified [Safe deployment](#development-deployments) directory. Take `accepted-range.json` and the five public Genesis files for `accepted-genesis.tar.gz` from that same run. Check the network and parent ConsensusRoot in words 0 and 10 of the 896-byte journal before replacing either input. The offsets below include the `0x` prefix. Use the [settlement fixture](../tools/da/pack-settlement-fixture.mjs) tar settings to omit host ownership, extended attributes and modification times. Regenerate `published-openings.json` only after installing both inputs.

```sh
set -eu
node tools/da/export-accepted-range.mjs "$RUN"
vectors=spec/testvectors/da
network=$(jq -er .Instance "$RUN/source/manifest.json")
parent=$(jq -er .ConsensusStateRoot "$RUN/source/commitments.json")
jq -e --arg network "$network" --arg parent "$parent" '
  .publicValues[0:66] == $network and
  ("0x" + .publicValues[642:706]) == $parent
' "$RUN/accepted-range.json"
cp "$RUN/accepted-range.json" "$vectors/accepted-range.json"
source_dir=$(cd "$RUN/source" && pwd)
(
  cd tools
  node --input-type=module - "$source_dir" "../$vectors/accepted-genesis.tar.gz" <<'JS'
import { create } from "tar";

const [cwd, file] = process.argv.slice(2);
await create(
  { cwd, file, strict: true, portable: true, noMtime: true, gzip: true },
  ["authority.json", "commitments.json", "evidence.json", "execution.l2state", "manifest.json"],
);
JS
)
go test -count=1 ./tools/replay

mkdir -p build
out=$(mktemp -d "$PWD/build/openings.XXXXXXXX")
METIS_OPENINGS_EXPORT="$out" go test -count=1 -timeout=45m ./node -run '^TestPublishedOpenings$'
jq -e --arg parent "$parent" 'has($parent)' "$out/published-openings.json"
cp "$out/published-openings.json" "$vectors/published-openings.json"
go test -count=1 ./da ./internal/l1sync -run '^Test(PackedSettlementBlobs|CanonicalSettlement)$'
cargo test --locked -p metis-da-blob --test segment accepted_range_matches_native_blob_and_solidity_record -- --exact
node --test tools/da/submit-local.test.mjs
forge test --root contracts --match-test testPublishedFirstRangeVector
```

Review all three files together. For a change confined to the Accepted deployment, compare the old and new parent entries by ConsensusRoot. Require unchanged openings for unrelated parents. The Go and Rust checks must verify the new opening under the accepted network and recover the H1–H2 carrier. Require the Rust and Foundry filters to run one test each. Check that the submission and contract tests reproduce the same calldata and AcceptedID.

The Safe and snapshot gates use two authenticated Ethereum advances. H1 publishes A. H2 and H3 attempt B without publishing it. H4 publishes B and H5 inherits B. Use the same verified A-to-B History for retries when preparing a snapshot suffix. The scripts check both recovery with that evidence and refusal without it. Run `bash tools/da/indexed-live.sh` for five one-height Batches, then `bash tools/da/indexed-offline.sh "$RUN"` with its printed directory to check missing, corrupt and repaired archived Blobs after shutdown.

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

For tree changes run `make contracts-build` and create `build/`. Generate `node spec/testvectors/scripts/merkle-group.mjs > build/merkle-group.json` first. Check the ordered inputs, roots and proof order before copying the file into `spec/testvectors/da/`. Repeat with `manifest-abi.mjs` and `manifest-abi.json` after installing the tree vector. Regenerate the maximum record commitments with `METIS_MAX_RECORD_BLOBS="$PWD/build/maximum-record-blobs.json" go test -count=1 ./node -run '^TestMaximumEvidenceRecord$'`. Check both nine-Blob hash lists and the first seven Manifest words before copying that file. Run `make check-blob` without the export variable. Reserve `bash tools/genesis/refresh-da.sh` for changes to the underlying stream or signed fixtures in an isolated checkout.

Generate a candidate with `node spec/testvectors/scripts/statements.mjs > build/statements.json`. Review the stream, Manifest, ordered roots and commitments before replacing the shared statements. Check the [eight-word ABI](design/da-settlement/publication.md#51-manifest), ordered 1, 2 and 64 Batch cases and public inputs. Each comparison should succeed without output.

```sh
node --test tools/da/*.test.mjs tools/da/benchcoverage/publication/summarize.test.mjs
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
| `bash tools/da/settlement-live.sh safe` | 5 | H1–H2 acceptance and matching `source/` after H3–H5 recovery through the archive and Beacon | [Refresh together](#conditional-anchor-fixtures) under `da/` with `accepted-range.json`, `accepted-genesis.tar.gz` and `published-openings.json` |
| `bash tools/da/settlement-live.sh capacity-range 133` | 40 | `capacity-range-history.tar.gz` for 133 + 1 | `settlement-capacity/history.tar.gz` |
| `bash tools/da/settlement-live.sh capacity-range` | 70 | `capacity-range-history.tar.gz` for 256 + 1 | `settlement-capacity/history-256.tar.gz` |
| `bash tools/da/settlement-live.sh capacity` | 70 | Separate 256 and 1 Blob acceptances | Local cost and replay evidence only |
| `bash tools/da/settlement-live.sh maximum-recovery` | 6 | `maximum-recovery-history.tar.gz` with nine final Blobs | `settlement-capacity/maximum-recovery-history.tar.gz` |
| `bash tools/da/settlement-live.sh snapshot` | 5 | H2 finalized while publication reaches H5 on cold start and restart; signed and unsigned snapshots agree | Local only |
| `bash tools/da/settlement-live.sh bridge` | 18 | Enabled Outbox, two messages, H18/E17 recovery and Rust `bridge_ranges` | Local only |

For each exported pair run `cargo run --locked --quiet -p metis-da-blob --bin verify-da -- "$RUN/$NAME.inputs.json" "$RUN/$NAME.blobs"` with the matching prefix, for example `first`, `next`, `maximum` or `capacity`. Compare the output network, ordered IDs, height and execution-time interval, three commitments and total Blob count to that run's Prepared list and acceptance. Exercise publication and branch replacement separately with `bash tools/da/live-check.sh`, `bash tools/da/indexed-live.sh` and `bash tools/da/settlement-reorg.sh`.

For each Safe and maximum-recovery run, execute `node tools/da/check-publication-export.mjs "$RUN" safe` or `node tools/da/check-publication-export.mjs "$RUN" maximum-recovery` respectively. The check reorders the log selection in a private copy, then changes one input per case. Both exports must reject the old registration wrapper, two-word events, a different group, missing first publication, incorrect ordering and a changed registration, publication or acceptance log index. Keep the original receipts and blocks for independent verification.

Both exporters run the Rust `verify-da` binary through Cargo to check the ordered Blob files against the accepted inputs and commitments. The default and Safe gates flip one low bit of the first field prefix of the H1–H2 Blob in a copy. The modified Blob still has canonical padding. Its KZG commitment must fail verification before the exporter writes a vector.

Re-export the first range with `node tools/da/export-accepted-range.mjs "$RUN"`. Compare the registered bytes, stream, BatchID, public values, receipt and AcceptedID with that deployment. To reproduce an archive, run `node tools/da/pack-settlement-fixture.mjs "$RUN"` with the same scenario arguments as the live gate. For independent replay, select the [matching Rust test](../crates/execution-stf/README.md#reproduction).

Keep a passing deployment-bound archive when its inputs are unchanged. For changed roots, export a complete new signed history. Use a fresh deployment and empty data directories for the entire build, including the node, proof programs and contracts. The protocol version alone cannot distinguish development builds. To roll back, restore the matching build and fixtures together.

Unset `METIS_CAPACITY_RUN`, `METIS_RECOVERY_SETTLEMENT` and `METIS_MAX_RECORD_BLOBS`. After reviewing the four files, run `make check-blob`, `forge test --root contracts --match-contract '^L1SettlementTestVectors$'`, `go test -count=1 ./internal/l1sync ./prover`, `cargo test --locked -p metis-execution-stf --test normal capacity_batch` and `cargo test --locked -p metis-execution-stf --test normal maximum_recovery_settlement`. Use `bash tools/da/settlement-reorg.sh` for the separate branch replacement and restart check.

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

Use Python 3.10 or later with assertions enabled, `/usr/bin/time`, identical toolchains and each checkout’s locked dependencies. The [driver](../tools/da/benchcodec/run.py) builds Go tests through an overlay and removes the temporary Rust test after compilation. To check the current adapters without measuring, run `python3 tools/da/benchcodec/run.py --check go` and `python3 tools/da/benchcodec/run.py --check rust`. Use clean trees, a fresh output directory and the same baseline signed histories for both implementations. Reserve both trees for the measurement. Run one implementation at a time and keep unrelated work off the measurement host for timing comparisons.

Run the driver from this checkout and select one comparison. Record the two revisions and any local changes with each result.

- `historical` reproduces the [original SSZ versus CompactRecord measurements](plans/m5.md#compact-record-measurements). Keep both historical revisions pinned. Their signed ResultBody has a 296-byte fixed section.
- `working-tree` compares the current tree with the first CompactRecord revision that includes DAGasPrice. Both builds must use the same signed inputs and a 304-byte ResultBody fixed section. Before compiling, the driver compares the signed records each checkout reads from its own consensus and pair archives. If they differ, select a baseline with the same histories as the candidate. The driver uses each checkout’s own Cargo target directory.

The historical candidate predates a rebase. The working-tree baseline is an intermediate commit. If the series is squashed, retain that commit in a mirror before deleting the branch. A fresh clone may lack either object. The commands fetch missing commits by full ID from `origin`. If the remote no longer serves a commit, set `codec_remote` to a mirror retaining the original objects. Stop the historical comparison if either revision is unavailable.

```sh
set -eu
mkdir -p build
pair=$(mktemp -d "$PWD/build/codec.XXXXXXXX")
comparison=historical  # or working-tree
codec_remote=$(git remote get-url origin)
checkout_codec_revision() {
  git clone --local --no-hardlinks --no-checkout . "$1"
  if ! git -C "$1" cat-file -e "$2^{commit}" 2>/dev/null; then
    git -C "$1" fetch --no-tags "$codec_remote" "$2"
  fi
  git -C "$1" checkout --detach "$2"
}
baseline="$pair/codec-old"
case "$comparison" in
  historical)
    checkout_codec_revision "$baseline" 65d4c4a6271bba454c93b4739f009c6b7a4b5548
    candidate="$pair/codec-historical"
    checkout_codec_revision "$candidate" 89c5c4af0b657c54fbd0ebf39fb397b3be793b66
    report_flag=
    ;;
  working-tree)
    checkout_codec_revision "$baseline" a979ec92a669ffaf1a4df836e6098502e27b6b25
    candidate=$PWD
    git status --short
    report_flag=--compact-baseline
    ;;
  *) exit 1 ;;
esac
for tree in "$baseline" "$candidate"; do
  git -C "$tree" rev-parse HEAD
  make -C "$tree" bootstrap-contracts contracts-build
done
python3 tools/da/benchcodec/run.py "$baseline" "$candidate" "$pair/run"
python3 tools/da/benchcodec/report.py "$pair/run" $report_flag > "$pair/codec.csv"
python3 tools/da/benchcodec/check_report.py "$pair/run" $report_flag
for tree in "$baseline" "$candidate"; do
  (
    cd "$tree"
    go test -run '^$' -bench '^(BenchmarkReplayDictionary|BenchmarkPreparedHistory)$' -benchmem -count=5 ./da
    bash tools/da/indexed-backlog.sh
  )
done
```

The historical report checks the size reduction from SSZ to CompactRecord. Compare its structural columns with the [historical per-Batch CSV](plans/m5-codec.csv). With `--compact-baseline`, both builds must produce compact records and agree on the uncompressed length Q for identical fixed partitions. Compare encoded lengths and timings in the new `codec.csv`. Identical implementations can produce equal lengths.

The driver runs Go, Rust release and separate instrumented tests in baseline and candidate order. Each `*.semantic` includes signed bytes, canonical SSZ, RecordHash, BlockID, statements and ordered roots. For each range the opposite Go binary exports `*.signed` and computes `*.source` with fresh initial commitments for that range. The Rust `check_source_folds` test decodes the signed inputs, compares canonical SSZ and checks all three intermediate values at every height outside the timed loops. The report checks every Replay, Auth and BlockID step against `*.fold` and compares dictionaries for common layouts. The negative checks change intermediate steps while keeping the terminal Manifest intact. They must fail at H1 even for a changed NONE partition. Check `heights.csv` for delivered, wire and canonical lengths per height.

In the CSV, `segments` lists `count:codec:q:e` in order. `tx` counts six-position sends rounded up per Batch. `groups` counts occupied 127-byte groups and `tail` sums unused payload bytes. Times are in nanoseconds. Go `bytes` and `allocs` include archive reads for the Builder. `heapInUse` samples the heap after construction and reads. Check `go.log` and `rust.log` for peak process resident memory. Inspect `calls.out` against the corresponding checkout’s source lines. Both `idle.out` and `retries.out` require five appends and one seal. The first reads the durable H4 cursor ten times in one H5 load. The second drives the Builder's HTTP retry loop. The local server receives one request per height through H4, returns ten consecutive HTTP 503 responses for H5 and succeeds on request eleven. Each test compares the entire Blob to uninterrupted collection.

For the [three-way recovery control](plans/m5.md#go-recovery-control), use a checkout containing all three commits below. The first two build the original SSZ and compact carriers. The third supplies the test driver and the two optimized readers. The compact carrier revision predates `checkCompactContext`, which the optimized SSZ reader needs.

```sh
set -eu
mkdir -p build
control=$(mktemp -d "$PWD/build/recovery.XXXXXXXX")
baseline="$control/ssz"
candidate="$control/compact"
reader="$control/reader"
mkdir "$baseline" "$candidate" "$reader" "$control/old" "$control/new"
git archive 06b5270d64fc17aa8db2979ed951f532c64080ba | tar -xf - -C "$baseline"
git archive 4176ac7959d51d7331bbc8678fa272698f21bbec | tar -xf - -C "$candidate"
git archive 8bcc3ed4d2a38f9aeb1f2ea86b1ccf45b11af0f9 | tar -xf - -C "$reader"
for tree in "$baseline" "$candidate"; do
  cp "$reader/tools/da/benchcodec/measurement_test.go.in" "$tree/da/measurement_test.go"
done
measure_codec_inputs() {
  VECTORS="$baseline/spec/testvectors" OUTPUT="$control/$2" \
    go -C "$1" test -count=1 ./da -run "^$3$"
}
measure_codec_inputs "$baseline" old TestMeasureCodec
measure_codec_inputs "$candidate" new TestMeasureCodec
measure_codec_inputs "$baseline" new TestSourceFolds
measure_codec_inputs "$candidate" old TestSourceFolds
python3 "$reader/tools/da/benchcodec/recovery.py" "$baseline" "$reader" "$control"
```

Each build exports the signed source for the other build's batch boundaries. The Go overlays in `recovery.py` verify canonical SSZ against those signed inputs before timing. Compare the medians of five single-pass samples for wall time, process CPU time, allocated bytes, encoded bytes and Blob counts. The optimized SSZ reader is only compiled for this control.

Compare grouped, interleaved and concurrent requests for the three witness parts on the original and updated archives. Use the benchmark driver from `78c17d34` for the original archive at `4176ac79`. The current driver supplies a Published opening during setup. Both drivers run the same timed reads. Each iteration reopens the archive before timing. `replay-pins/op` counts logical references read from the store. The OS file cache can remain warm.

```sh
set -eu
mkdir -p build
base=$(mktemp -d "$PWD/build/prepared.XXXXXXXX")
git archive 4176ac7959d51d7331bbc8678fa272698f21bbec | tar -xf - -C "$base"
git show 78c17d3428dbe4d914fc4533866397822b3a49d2:da/prepared_read_test.go > "$base/da/prepared_read_test.go"
for tree in "$base" .; do
  go -C "$tree" test -count=1 ./da -run '^$' -bench '^BenchmarkPreparedInputReads$' -benchtime=15x -benchmem
done
```

### Publication gas comparison

Use a checkout that includes the individual-leaf baseline A at `85ea9050772c55380c3045caeab86d2e68bde9d1`, the current contracts and their installed dependencies. Use Foundry 1.10.1 with solc 0.8.39, Go and the Node.js version selected by the root `package.json`. From the repository root run the following commands.

```sh
make contracts-build
bash tools/da/benchcoverage/publication/run.sh
```

The script prints the evidence directory and builds the same driver against each snapshot’s Go and Solidity sources. Each adapter uses the corresponding encoder and proof implementation. Both sides use Full registration and Compact continuation. Inspect `build.txt` for source identities and tool versions.

The script creates signed histories with `TestPublicationGasInputs`, collects one real Batch per size and checks recovery before exporting the Prepared JSON and raw Blobs in `batches/`. To replay those exact inputs, copy that directory into a fresh work directory and pass the work directory as the script's first argument. Keep prior evidence separate. Source and compiler artifacts are under `A/` and `C/`. Before writing any files, the generator checks that its schedule contains 24 distinct sizes. Run `node /path/to/tools/da/benchcoverage/publication/summarize.mjs --inputs` from the evidence directory to check the exact 24 JSON and Blob pairs, including file sizes, ordered hash counts and the Blob count derived from each Manifest. The Go driver checks commitments against the actual Blob bytes.

The harness regenerates KZG sidecars and uses disposable accounts on an isolated Amsterdam Anvil instance with independent snapshots. Each pair uses the same proxy, authorized senders, nonce sequence and ranges. Deployment, permissions, schedule setup and settlement are excluded.

Check `receipts/` for calldata, position hashes, logs, post-call bitmaps and type-3 receipts. Run `node /path/to/tools/da/benchcoverage/publication/summarize.mjs` from the evidence directory to recheck compiler settings, storage, selectors and pairwise equality of the shared inputs. Each event must belong to its receipt by transaction and block hash, have the expected registry, topics and data, and have `removed=false`.

`transactions.csv` retains failures and orphaned calls. In `reorg` only the last registration remains canonical. With 16 activations at N=133, 193 and 255, compare the second and third `reorg` receipts. The same signed transaction must change from continuation to registration plus publication after the rewind and stay within its 400,000 gas limit. `missing` measures a failed compact transaction separately. `summary.csv` reports successful canonical execution and Blob Gas separately, counting calldata zero bytes and grouping execution by method. For each matched transaction the calldata difference must equal 32 times the proof node difference. Check 60 paired successes and both event formats independently. Compare normalized extents, ordered hashes and the shared 224 Manifest bytes. Each side must use its own root and ID. Run `bash tools/da/benchmark-coverage.sh` for reverse-order publication, repeats and 64-Batch settlement. Reproduce the older old/flat source substitution experiment using that entire checkout at `85ea9050`. The recovery benchmark uses its own historical snapshots. Compare with [M5 measurements and limitations](plans/m5.md#fixed-six-blob-publication).

To reproduce the [M5 report comparison](plans/m5.md#fixed-six-blob-publication), set `RUN` to the absolute evidence directory above. From the repository root use Python 3.10 or later with assertions enabled. Both `cmp` commands should finish silently.

```sh
legacy=$(mktemp -d)
for input in A C batches receipts; do
  ln -s "$RUN/$input" "$legacy/$input"
done
git show 06b5270d:tools/da/benchcoverage/publication/summarize.py > "$legacy/summarize.py"
(cd "$legacy" && python3 summarize.py)
cmp "$legacy/summary.csv" "$RUN/summary.csv"
cmp "$legacy/transactions.csv" "$RUN/transactions.csv"
```

### Recovery and finality benchmarks

Run `bash tools/da/benchmark-recovery.sh` with Go, Node.js and the two revisions listed in [M5](plans/m5.md#recovery-cpu-and-io) available locally. The driver alternates the old and current binaries over the same ordered Blob data. Each process writes one file under `samples/`, such as `old-1.coverage.txt` or `current-5.archive.txt`. Each file must end in `PASS` and report all five sizes exactly once for its path and iteration count. Set `RUN` to the printed directory. To recheck the five rounds, run `node tools/da/benchrecovery/summarize.mjs "$RUN" 5 5000 3 | cmp - "$RUN/summary.tsv"`. Expect two rows per size, with median CPU times and per-operation GET counts and bytes for archive reads. The flat-list archive retrieves one extra 320-byte Manifest.

To reproduce the [M5 report comparison](plans/m5.md#recovery-cpu-and-io) with Python 3 and assertions enabled, use the same `RUN` and combine the validated samples in their original order. A successful `cmp` prints nothing.

```sh
legacy=$(mktemp -d)
for variant in old current; do
  for round in 1 2 3 4 5; do
    cat "$RUN/samples/$variant-$round.coverage.txt" "$RUN/samples/$variant-$round.archive.txt"
  done > "$legacy/$variant.txt"
done
git show 06b5270d:tools/da/benchrecovery/summarize.py > "$legacy/summarize.py"
python3 "$legacy/summarize.py" "$legacy" 5 5000 3 | cmp - "$RUN/summary.tsv"
```

Run `make contracts-build && bash tools/da/benchmark-finality.sh` for the [finality projection workload](plans/m4.md#common-head-publication-and-concurrent-rpc). The Node.js instrumenter modifies a temporary copy of the pinned geth Pebble adapter. It requires exactly one match for each of the nine methods. Check the Go test output for latency, database reads, allocations and writes. The fixture exercises repeated observations, missing replay data, repair and signed history growth.
