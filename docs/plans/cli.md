# CLI Responsibilities

The production commands are `metis-node`, `metis-da`, `metis-executor`, and `metis-key`. Development orchestration and L1 fixture collection run from `tools/devnet`. The protocol and persistent formats use the specifications referenced by the owning milestones.

| Task | Status | Deliverable and owning work packages |
| --- | --- | --- |
| CLI-01 | `done` | Command tree and flag meanings. [M0.1](m0.md), [M1.8](m1.md), [M4](m4.md), [M5](m5.md), [M7](m7.md), [M9.9–10](m9.md). |
| CLI-02 | `done` | Direct Signed, atomic Signed Batch, Finalized and temporary Safe replay under the node command. [CLI-A03](#cli-a03-signed-replay)–[CLI-A05](#cli-a05-safe-replay). |
| CLI-03 | `done` | Node initialization, Genesis inspection, Snapshot, L1 History Archive, Proof, database verification, and KeyReveal queries. [CLI-A02](#cli-a02-genesis-and-node-lifecycle), [CLI-A06](#cli-a06-l1-history-checkpoint-and-snapshot), [CLI-A07](#cli-a07-proof-and-witness), [KeyReveal](m4.md#fee-aware-rotation-and-operator-queries). |
| CLI-04 | `done` | Builder, Publisher, Prepared Archive, retention and Settlement evidence. [CLI-A08](#cli-a08-da-builder-and-http), [CLI-A09](#cli-a09-publisher). |
| CLI-05 | `done` | Key and Executor commands, shared runtime and Devnet test tools. [CLI-A10](#cli-a10-keys-and-executor). |
| CLI-06 | `done` | Command-specific flags, help, context and output contracts. [CLI-A01](#cli-a01-command-surface). |
| CLI-07 | `done` | Build, container, CI, test and operator commands. [CLI-A11](#cli-a11-engineering-integration). |
| CLI-08 | `done` | Regression acceptance, including [operator rotation](m4.md#role-rotation-source-update-and-backup-relay). |

## Acceptance Evidence

- [Commands](#cli-a01-command-surface) · [Signed replay](#cli-a03-signed-replay) · [Finalized replay](#cli-a04-finalized-replay) · [Safe replay](#cli-a05-safe-replay)
- [DA Builder](#cli-a08-da-builder-and-http) · [Publisher](#cli-a09-publisher) · [Keys and Executor](#cli-a10-keys-and-executor)

### CLI-A01 Command surface

`make check-cli` builds the four production commands and checks their recursive Help listings, required and inherited flags, replay mode conditions, publisher permissions, group errors, and unknown flags. Empty Genesis, replay, proof, pruning and export paths fail before opening the selected resources. Signed Batch replay returned exit 3 and Blob index 0 for a truncated carrier, then exit 2 and `SIGNATURE_AUTH_PENDING` for the restored carrier with no signed input. Neither run published the destination. The observed trees match the four target interfaces.

### CLI-A02 Genesis and node lifecycle

**CLI-A01–A02 / M4.12.** Run `make check-cli` and `go test -race -count=1 ./cmd/metis-node -run '^Test(ConfigCheck|RunConfigFromPipe|RunRPCEndpoints)$'` with the approved development Genesis. [Offline configuration checking](../guides/full-and-archive.md#check-the-configuration-offline) reported Archive with unbounded Witness retention and Full with 2,048 H / 1,024 E state windows. The explicit Witness override won over JSON. Reloading the initialized directory returned the same report, excluding reference URLs, paths and credentials. Disabling the last `metis` transport removed KeyReveal submission. IPv6 literals and DNS host names produced the expected listeners. URLs containing user information, paths and duplicate ports failed without echoing the supplied value. Invalid inputs left a new directory absent and saved configuration unchanged. Run `go test -race -count=1 ./internal/noderun -run '^TestCheckInstalledGenesis$'` to compare an installed `spec/genesis` with the saved network. The matching check returned the installed GenesisBlockID. Pointing the saved configuration at the valid [source history](../../spec/testvectors/source-history.tar.gz) failed the CL commitment check and preserved the file byte for byte. Run `go test -race -count=1 ./internal/noderun -run '^TestMigrationNodeStartup$'` for migration. After a rejected import left only the saved configuration and identity, both offline checking and startup required the verified migration Genesis. The installed directory passed. The command covers standalone Observers only. [Role and installation evidence](m4.md#shared-node-runtime) covers launcher-managed members.

The [local role status checks](m4.md#local-role-status) run `metis-node status --datadir DATA` against all four roles and compare the reported Head with the committed history at the same height.

`make check-docker` ran `metis-node init`, `db verify`, `run`, then `status` in the node image. The initial and restarted archive node returned the approved Genesis roots and the same PeerID. `go test ./internal/noderun -run '^TestMigrationNodeStartup$'` checks restart with the approved nonzero-height migration image. `build/metis-node genesis inspect protocol-schedule --network spec/genesis` returned `{"initialProtocolVersion":1,"upgrades":[]}`. `make check-network-isolation` replayed two independent networks sharing ChainID 761001 and protocol version 1 through H2. Independent Rust replay passed, while cross-network database and archive checks rejected the other Genesis. See [M1.8](m1.md#published-package-and-replay-evidence), [M4](m4.md#development-of-the-five-process-core-network), and [M9.2, M9.9–10 / V65–V67](m9.md#offline-status-and-nodes).

### CLI-A03 Signed replay

`go test -count=1 ./internal/replay -run '^TestSignedModesPersistence$'` uses the [signed consensus archive](../../spec/testvectors/consensus-history.tar.gz). Both modes reached the independent [H5/E2 head](../../spec/testvectors/consensus-head.json). Direct replay stopped at H1 when the H2 Witness was missing, rejected a mismatched installed prefix on Resume, then reached H5 after restoring the original inputs. Batch replay returned the missing-signature marker, rejected mismatched and invalid signed records before publication, and required explicit Resume against its installed range. `go test -race -count=1 ./internal/replay -run '^TestReplayWorkspace(RequiresClosedGeneration|RetainsHalt)$'` checks exclusive ownership of the existing generation and Snapshot seed and retains conflict evidence after a rejected workspace. A separate process also attempts to acquire the installed database lock after the clone returns and is refused. `make check-replay` reproduced all six Go archives and the corresponding Rust archive and source checks.

### CLI-A04 Finalized replay

The two-range development fixture from `bash tools/da/settlement-live.sh safe` recovered H5/E2 independently from S3 and the Beacon API. Both results matched the signed CommonHead and selected AcceptedID in `recovered.json` and `recovered-from-beacon.json` in the run directory. The fault check run against the same live fixture rejected corrupted receipt evidence, reported the failing height for a damaged History Witness, left the target unpublished and recovered the same head on retry. The `safe` scenario includes this fault check before fixture cleanup. `go test -race -count=1 ./internal/replay -run '^TestReplayWorkspaceRetainsHalt$'` retained the authenticated Safety Halt across rejection of a workspace. See [M5.3.12c / T12, T14, T17F, DZ05, DZ08–DZ11](m5.md#offline-finalized-unsigned-recovery) for the publication, parent, recovery checkpoint, and Snapshot Seed properties.

### CLI-A05 Safe replay

`bash tools/da/settlement-live.sh safe` passed `TestSafeDAReplayOnEthereum` with two L1 Reference pairs. The test checked the selected AcceptedID and provisional CL/EL head, rejected the same target after the simulated reorganization, and checked temporary-state cleanup. [M5 Safe replay evidence](m5.md#nonfinal-accepted-unsigned-recovery).

### CLI-A06 L1 History, Checkpoint, and Snapshot

**CLI-01–08 / Amsterdam genesis.** The four command trees passed the help and invalid-input checks in `make check`. The [minimal checkpoint replay](m0.md#registered-checkpoints-historical-execution-header-recovery) returned the same EL block 15 and hash at both registered distances. `TestReplayCheckpointVerify` rejected substitution of the preset, version or Ethereum genesis. The DA image returned the same historical anchor without a network connection in `make check-docker`. The [live window](m0.md#prysm-devnet-regression) uses the minimal preset.

`make check-replay` imported the ordered mainnet and minimal preset histories and verified each archived Tip. `go test ./tools/devnet/l1-history ./cmd/metis-da -run 'Test(ArchivedFinality|OfferBeforeCollection|RetainedBeaconObservation|ReplayCheckpointVerify)'` also exercised export, a pre-collection Witness offer, durable conflict handling, and fixed Checkpoint openings. `go test ./cmd/metis-node -run TestHistoryArchiveRejectsDifferentNodeGenesis` rejected a CL directory whose Genesis differed from the selected approved network. The two-range fixture passed the specific Accepted opening check. `bash tools/da/settlement-live.sh snapshot` exported and installed a finalized snapshot, verified direct and recovered heads, and passed Go state rotation and independent Rust Snapshot Replay checks. [M4 L1 synchronization](m4.md#embedded-l1-synchronization), [M0.6 / T17F, DZ08](m0.md#registered-checkpoints-historical-execution-header-recovery), and [M5 Snapshot authentication](m5.md#snapshot-authentication-and-node-installation-recheck).

### CLI-A07 Proof and Witness

`go test -count=1 ./internal/proofverify` passed. `TestSignatureFilesVerifyAndImport` matched the second of two approved program entries for the same protocol and proof versions using the signed NORMAL vector and a pinned fixture executable. Verify and import returned the same ArtifactID. Only import retained coverage, and both reopened at the original CommonHead. `TestSignatureVerifierBoundary` rejected changes to the proof version, journal, program, verifying key, format and executable digest, malformed responses and timeout. `node --test tools/da/check-proof-delivery.test.mjs` matched the shared 152-byte journal and rejected truncation and trailing bytes. The `TestFinalizedMultiBatchDelivery` gate in `bash tools/da/settlement-live.sh capacity-range` also ran the delivery CLI against both Batch journals and a single finalized transaction. See the [operator configuration](../guides/da-settlement.md#audit-a-public-signature-proof). `go test -race -count=1 ./internal/prepared -run '^TestPreparedProverInputs$'` checks the bearer token, partial reads and reclaimed coverage. The live Safe fixture passed `TestFinalizedArchiveMaintenance` and `TestSettlementWithoutBlobAccess` for independent archive retention and observation across unavailable Blob endpoints. Production guest delivery, proof integration, and joint acceptance follow the [existing M5 gates](m5.md#proven-replay-acceptance-matrix).

### CLI-A08 DA Builder and HTTP

`go test -race -count=1 ./internal/dabuilder -run 'Test(FollowTemporaryOutage|FollowServesPreparedDuringStartupOutage|RoutePollingRecoversAtOriginalParent)$'` verified durable batches during upstream outages, deadline sealing, route conflicts and recovery from the original parent. The same H1 input through Admin and the closed installed store yielded the same Manifest, BatchID and Blob bytes. [M5.1.6 / T14, DZ11](m5.md#scheduled-protocol-upgrades-and-da-recovery).

### CLI-A09 Publisher

`go test -race -count=1 ./internal/dapublisher -run 'Test(WinningPublicationVersionAfterRestart|PublicationStatusRetainsReorgObservations)$'` verified the durable transaction versions and offline observations. `TestWinningPublicationVersionAfterRestart/completed_reconciliation_during_outage` returned the same reconciliation result without a live route. `TestWorkingAccountCommands` in `./internal/cli` required explicit acknowledgement of duplicate spending for DA `tx resume-signing`. `bash tools/da/live-check.sh` preserved the transaction on duplicate publication, recovered a lost inclusion after Anvil reorganization, and repriced the transaction without changing its frozen Blob inputs. [M5.1.7 / T14](m5.md#scheduled-protocol-upgrades-and-da-recovery).

### CLI-A10 Keys and Executor

`TestWorkingAccountCommands` in `./internal/cli` restricted `tx rebroadcast --intent` to Executor. Executor accepted `tx resume-signing` with an intent, version and signing digest and rejected the DA acknowledgement flag. The [signed bridge replay](m7.md#shared-working-accounts) checked the independent cancellation permission, interrupted signature, preview, original hash, signing count and retrieval of the completed operation after expiry.

`go test ./cmd/metis-key ./internal/executorrun` verified Keystore and Native KeyID/PoP operations, historical openings, durable retries and reserve isolation. `bash tools/executor/kms.sh` passed with Rustack for native operators and transaction signers. The Generic bridge fixture completed after resuming the live delivery step. Independent Go and Rust replay reached H14/E13, and finalized DA recovery in `da-recovered.json` matched that head and its Outbox. The worker account observation in `executor-outage-account.json` retained signed fee exposure during the proof source outage. The same fixture passed archived Origin eviction, frozen route re-verification, and live Accepted index intake. Reproduce with `bash tools/da/settlement-live.sh bridge`. [M0.11 / T25](m0.md#keystore-v1), [M7 / EX02–EX13](m7.md#acceptance-evidence).

### CLI-A11 Engineering integration

`make check-cli`, `make lint-go`, `make check-replay`, `make integration-check`, and `make check-docker` passed. Devnet exercised Core and public nodes, live auctions, background load, custody, the wallet, and Archive failover. The image checks exercised Node, DA and Executor startup and shutdown. The Executor image loads a single `Proof.Store`. The CLI test checks that `publication publish` requires `--origin-bucket` and reaches manifest loading with that bucket and the required index and route inputs. The three service images run the corresponding production binary. [M0 build and image gates](m0.md#m01-engineering-toolchain-acceptance).

### CLI-08 Operator rotation regression

`make check-operator-rotation` restarted the same Sequencer data directory with the authenticated successor key and its own signing journal. The new key produced through the secondary Relay. [M4 acceptance evidence](m4.md#role-rotation-source-update-and-backup-relay).
