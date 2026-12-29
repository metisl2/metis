# Metis L2 Development Plan

This index tracks code deliverables, dependencies, and development acceptance. For target-network approval, see the [M8 Release Plan](release.md). For the formal legacy cutover, see the [Legacy Cutover Plan](legacy-cutover.md). For common checks and CI, see [Build and Development Checks](development.md).

## Development Stages

| Stage | Deliverables | Remaining Development Work | Evidence |
| --- | --- | --- | --- |
| [M0 Engineering Foundations and Technical Validation](plans/m0.md) | Toolchain, shared vectors, high-risk prototypes, and items awaiting freeze | [Hosted Check](plans/m0.md#m01-hosted-check), [release images](plans/m0.md#m01-image-publication), [hosted recovery](plans/m0.md#m01-hosted-recovery), [hosted settlement](plans/m0.md#m01-hosted-settlement), [DZ03 freeze](plans/m0.md#m07-dz03) | [Acceptance](plans/m0.md#acceptance-evidence) |
| [M1 Native Protocol and Genesis](plans/m1.md) | Foundational types, canonical encoding, state proofs, and reproducible dual Genesis | — | [Acceptance](plans/m1.md#acceptance-evidence) |
| [M2 Minimal End-to-End NORMAL Flow](plans/m2.md) | Real block production, joint installation, and independent replay | — | [Acceptance](plans/m2.md#acceptance-evidence) |
| [M3 Full Consensus and Native Economics](plans/m3.md) | Three result types, roles, funds, recovery rounds, and upgrades | [Validator production and auction recovery](plans/m3.md#validator-production-and-auction-recovery), [M3.12b first formal L2 predeploy hard fork](plans/m3.md#first-l2-predeploy-hard-fork) | [Acceptance](plans/m3.md#acceptance-evidence) |
| [M4 Core Chain and Distributed Network](plans/m4.md) | Devnet, real L1 sources, P2P, catch-up, public RPC, and fees | [P2P runtime](plans/m4.md#p2p-runtime-optimization) | [Acceptance](plans/m4.md#acceptance-evidence) |
| [M5 DA / ZK / Ethereum Settlement](plans/m5.md) | [Publisher account](plans/m5.md#publisher-working-account), Replay DA, proof delivery interface, settlement, finality, and dual-root recovery | [M5.2.8b first formal L2 predeploy replay](plans/m5.md#cross-version-l2-predeploy-replay), [Real-proof joint acceptance](plans/m5.md#m53-real-proof), [Real Proven Replay proof integration](plans/m5.md#m53-proven-replay), [KeyReveal proof and availability](plans/m5.md#m53-keyreveal-proof), [Production Blob coverage and proofs](plans/m5.md#m53-blob-coverage-proof), [KeyReveal fee proof and joint acceptance](plans/m5.md#m53-keyreveal-fee-proof), [KeyReveal development performance](plans/m5.md#m53-keyreveal-performance) | [Acceptance](plans/m5.md#acceptance-evidence) |
| [M6 Bidirectional Bridge and Assets](plans/m6.md) | Contracts on both chains, [asset registration and upgrades](design/contracts/assets.md), historical proofs, fees, and refunds | [Real-proof bridge joint acceptance](plans/m6.md#m6-real-proof) | [Bridge revision](plans/m6.md#bridge-protocol-revision) |
| [M7 Executor and Proof Data Service](plans/m7.md) | Indexing, publication, [worker account scheduling](plans/m7.md#shared-working-accounts), Go and TypeScript SDKs, browser bridge and persistent bridge devnet | — | [Bridge revision](plans/m7.md#bridge-protocol-revision) |
| [M9 Legacy Technical Work Packages](plans/m9.md) | Legacy import, compatibility, controlled rehearsal, and fund verification | — | [Bridge revision](plans/m9.md#bridge-protocol-revision) |

Target-network work is tracked by the [M8 release gates](release.md#release-gates). Formal legacy actions are tracked by the [cutover gates](legacy-cutover.md#before-the-formal-cutover).

Fresh Genesis is the main development path. M0–M2 establish the first end-to-end Genesis → NORMAL → Commit → Independent Replay flow. M3–M7 expand application and network capabilities. Rust STF, Ethereum History, P2P, and shared bridge components proceed in parallel from M0. The M9 nonzero-height prototype can start in M0. Controlled M9 development can proceed before the fresh release.

The [CLI responsibilities work package](plans/cli.md) tracks the four production entry points and the CLI regression checks shared by M0, M1, M4, M5, M7, and M9.

### Selected Acceptance Evidence by Stage

- **M0** [Rust dependencies](plans/m0.md#rust-alloy-basic-dependencies)
- **M1** [Auction parameters](plans/m1.md#auction-parameters-at-genesis)
- **M2** [NORMAL environment](plans/m2.md#normal-execution-environment)
- **M3** [EndBlock settlement and permanent registration](plans/m3.md#endblock-settlement-and-permanent-registration) · [KeyReveal DA payment and Tip escrow](plans/m3.md#sequencer-creation-and-keyreveal-fees)
- **M4** [Signed auctions](plans/m4.md#signed-auctions-and-sequencer-availability) · [Live Header receipts and Relay recovery](plans/m4.md#live-header-receipts-and-relay-recovery) · [Signed synchronization](plans/m4.md#height-by-height-replay-of-chunked-signed-archives) · [Operator rotation](plans/m4.md#role-rotation-source-update-and-backup-relay) · [OperationsVault](plans/m4.md#cost-reconciliation-and-operating-funds) · [Parent-anchor fees](plans/m4.md#gloas-source-publication-and-parent-projection) · [KeyReveal relay and fee queries](plans/m4.md#fee-aware-rotation-and-operator-queries)
- **M5** [Conditional Anchor recovery](plans/m5.md#conditional-anchor-recovery) · [EndBlock replay resources](plans/m5.md#registration-endblock-and-identity-replay-resources) · [Blob coverage](plans/m5.md#fixed-six-blob-publication) · [Indexed publication](plans/m5.md#indexed-publication) · [Recovery CPU and I/O](plans/m5.md#recovery-cpu-and-io) · [Settlement and finality](plans/m5.md#continuous-settlement-and-record-specific-finality) · [V1 settlement archives](plans/m5.md#m529-settlement-archives) · [Maximum Batch gas](plans/m5.md#single-transaction-settlement-and-resource-bounds) · [Proven Replay §12 matrix](plans/m5.md#proven-replay-acceptance-matrix) · [Native verification and P2P measurements](plans/m5.md#repository-performance-measurements) · [Dual-archive retention and signer retirement](plans/m5.md#signature-retention-and-signer-retirement) · [Online mixed-evidence installation](plans/m5.md#canonical-history-storage) · [Finalized unsigned recovery](plans/m5.md#offline-finalized-unsigned-recovery) · [Safe replay and rollback](plans/m5.md#nonfinal-accepted-unsigned-recovery)
- **M6** [Bridge messages, principal, fees and refunds](plans/m6.md#bridge-protocol-revision)
- **M7** [Delivery, recovery and wallet verification](plans/m7.md#bridge-protocol-revision)
- **M9** [Original token deposits, withdrawals and protected upgrades](plans/m9.md#historical-assets-and-sc17)

### Cross-Stage Evidence

#### INVALID_PAYLOAD

Follow the decision from [transaction admission and witness collection](plans/m2.md#invalid-transaction-admission) through [attribution and settlement](plans/m3.md#invalid-payload-attribution-and-accounting), [maximum evidence](plans/m0.md#none-encoding-for-the-most-extreme-original-illegality-evidence) and [public replay](plans/m5.md#public-projection-of-invalid-payloads). Recovery depends on [historical approvals](plans/m5.md#historical-penalty-approval), [native witness availability](plans/m4.md#native-replay-after-a-penalty) and [candidate custody](plans/m5.md#candidate-custody-and-release). See the [replay](plans/cli.md#cli-a04-finalized-replay) and [repair](plans/cli.md#cli-a08-da-builder-and-http) commands and the [first outbound message after recovery](plans/m6.md#bridge-continuation-after-a-penalty).

These development checks used V1, DA codec 1, Amsterdam, Go 1.27.5, Rust 1.101, Node.js 26, Foundry 1.11 and local minimal Gloas chain 754157. The first run used the tree based on `819bafe0e8e9b03d2a01a6bf572bae3bc9898726`. The 2026-12-28 regressions used `21715181a722b16fb5707f7032f996c476c73c8b` with the implementation, locked dependencies and isolated development approvals.

Use the [development prerequisites](development.md) and fresh directories. Keep Genesis, carriers, proofs and settlement evidence from each deployment together. The linked measurements supersede earlier development carrier sizes and identities. Historical signed and Accepted bytes retain their original rules. Production activation requires coordinated code, schedule and verifier approvals; [A21 remains blocked](plans/m5.md#invalid-payload-regression-checks).

#### Execution resources and fees

Execution resource governance spans [Execution parameters at Genesis](plans/m1.md#execution-parameters-at-genesis), [Gas growth and candidate reconstruction](plans/m2.md#gas-growth-and-candidate-reconstruction), [Execution governance and bid accounting](plans/m3.md#execution-governance-and-bid-accounting), [Execution queries and bid delivery](plans/m4.md#execution-queries-and-bid-delivery), [Execution policy replay](plans/m5.md#execution-policy-replay).

Historical DA fee evidence follows [joint publication and WAL recovery](plans/m2.md#consensus-conversion-and-node-installation), [receipt errors](plans/m4.md#historical-fees-for-wallets), [lookup and Witness retention](plans/m4.md#automatic-historical-maintenance-and-path-mpt), [snapshot replay](plans/m5.md#dual-root-snapshot-and-post-anchor-replay), [state rotation](plans/m5.md#live-dual-root-state-reclamation), and [signature retention](plans/m5.md#signature-retention-and-signer-retirement).

### Protocol version acceptance

The [version rules](design/protocol/versions.md) apply to Fresh and controlled Legacy Genesis. The development release implements V1. Tests inject later versions to isolate activation, authorization and fee changes. The table links the current evidence for each property.

| Group | Development result | Reproduction and boundaries |
| --- | --- | --- |
| A1 Identity and startup | Both Genesis packages reconstruct their commitments. Equal ChainIDs do not select another instance’s plan. An unregistered deployment cannot pass the release check. | [M1 identity and configuration](plans/m1.md#protocol-version-and-schedule) · [M9 E41](plans/m9.md#controlled-migration-vector-refresh) |
| A2 Time selection | The boundary second selects the new version. Future additions preserve existing commitments. Unsupported execution stops at the boundary. | [Schedule and installed restart](plans/m1.md#protocol-version-and-schedule) · [Go and Rust signed records](plans/m3.md#endblock-settlement-and-permanent-registration) · [L1 intervals](plans/m5.md#scheduled-protocol-upgrades-and-da-recovery) |
| A3 Consensus and signing | Only a safely closed Attempt can reopen. Recovery preserves signed bytes and pending responsibilities. A conflicting schedule or authenticated fork stops advancement. | [M2 recovery, role pruning and Notice](plans/m2.md#scheduled-attempts-and-recovery) |
| A4 Execution and accounting | CL-only decisions preserve the last EL state. NORMAL joins Origin, transaction and queue roots. Backlogged requests retain their identity. Enrollment and signing policies can differ. | [M2 execution](plans/m2.md#scheduled-attempts-and-recovery) · [M3 payments](plans/m3.md#endblock-settlement-and-permanent-registration) · [M3.12a L2 predeploy upgrades](plans/m3.md#l2-predeploy-upgrade-mechanism) · [M5.2.8a historical replay](plans/m5.md#l2-predeploy-replay-mechanism) · [M4 fees](plans/m4.md#historical-fees-for-wallets) |
| A5 Encodings | V1 uses a 324-byte Open, 185-byte ResultHeader, 152-byte signature journal, 256-byte Manifest, 384-byte Accepted record and 896-byte settlement public values. The maximum recovery record and Blob occupancy were remeasured. | [Native vectors](plans/m1.md#historical-rules-and-withdrawal-records) · [M0 bounds](plans/m0.md#development-record-and-witness-resource-bounds) · [M5 proof vectors](plans/m5.md#external-prover-interface) · [Bridge](plans/m6.md#bridge-protocol-revision) |
| A6 DA, proof and settlement | Batches split at execution-time boundaries. The approved configuration hash selects an enabled program for the protocol version and the checkpoint’s registered history version. Multiple programs coexisted. Disabling one stopped new acceptance and preserved its records. The time schedule has a separate prefix commitment. Settlement reads live bitmaps against the Guest’s full masks. A 256-Blob singleton used 676 bytes. Both 133 + 1 and 256 + 1 Blobs needed 708 bytes for two Batches. A 64-Batch acceptance used 2,692 bytes. Only the last height has a record. A missing Blob in one archive blocked the entire range’s signature release. | [Publication and interval checks](plans/m5.md#scheduled-protocol-upgrades-and-da-recovery) · [Proxy upgrades](plans/m5.md#historical-accepted-verification-across-proxy-upgrades) · [State shards](plans/m5.md#external-prover-interface) · [Receipts, Amsterdam gas and replay](plans/m5.md#single-transaction-settlement-and-resource-bounds) |
| A7 Bridge and static proofs | Each Outbox sets Generic limits and one local asset fee. Sender, direction, network and Outbox instance bind identities. Historical roots remain provable after rollover. Delivery, cancellation, debit and refund remain independently verifiable. | [Messages, fees, assets and compatible upgrades](plans/m6.md#bridge-protocol-revision) · [Static proofs and wallet recovery](plans/m7.md#bridge-protocol-revision) · [Inherited assets](plans/m9.md#bridge-protocol-revision) |
| A8 Operations | Fresh nodes synchronize and recover. Legacy advances from H0/E41 to H1/E42. Wallets recheck source limits and quotes. The Executor respects 32 ranges and actual transaction and spending budgets. Auction, pending transactions and proof routing use the installed execution context. | [M4 pool and RPC](plans/m4.md#sequencer-transaction-pool-and-historical-fees) · [M5 verification routes](plans/m5.md#external-prover-interface) · [M7 wallet and budgets](plans/m7.md#bridge-protocol-revision) · [CLI](plans/cli.md) |

**Revised bridge V1 on `9467251c`.** The [consumer matrix](design/contracts/bridge-consumers.md) maps the contract and wire changes to their producers and readers. For the affected local checks run `make build lint`, `GOFLAGS=-p=3 make test`, `make check-blob check-replay check-cli` and `make check-docker`. The checks ran by component with Docker Desktop, Rustack and local development clients. The container checks used separate local image tags. The node reconstructed the published Genesis identity on start and restart. DA verified the historical checkpoint and the keyless Executor loaded the revised contract artifacts.

Two clean Solidity 0.8.39 builds agreed on the ABI, creation code, runtime and storage layout. Foundry passed 159 tests. The bridge and Settlement Gas report covered 110 of them. The Go suite passed 49 packages containing tests. The Rust workspace passed 151 tests with ten environment-specific tests excluded by default. The SDK, browser application, tools and Chromium suites passed 49, 6, 73 and 14 respectively. The seven integration scenarios and replay checks passed. In `make -k recovery-check` two instances sharing ChainID 761001 replayed independently at H2 and rejected cross-installation. The operator change at H3 reached admission at H4 and reveal at H6. All 12 transfers confirmed and replay reached H12. Race checks covered interrupted commits and signatures, history installation and CommonHead reads. For the separate signed histories, measurements and limitations see [M5](plans/m5.md#single-transaction-settlement-and-resource-bounds), [M6](plans/m6.md#bridge-protocol-revision), [M7](plans/m7.md#bridge-protocol-revision) and [M9](plans/m9.md#bridge-protocol-revision). These are development results. Earlier results below use their own fixtures.

**Local verification.** For the multi-Batch revision, run `make contracts-build`, `make test-go`, `make test-rust lint-rust`, `make test-contracts`, `make test-js test-bridge-browser`, `make check-blob check-replay check-cli` and `make integration-check recovery-check`. The final Go run with Rustack KMS passed all 47 packages containing tests, including damaged auction journals and the ten-Sequencer auction with the original deadlines. `make lint-go` reported no issues. The Rust workspace passed 134 tests, including the [shared registration cases](plans/m1.md#historical-rules-and-withdrawal-records). The eight environment-dependent tests passed separately with [signed and capacity archives](plans/m5.md#single-transaction-settlement-and-resource-bounds), [snapshots](plans/m5.md#dual-root-snapshot-and-post-anchor-replay), [bridge histories](plans/m6.md#sealed-epochs-and-historical-proofs) and fresh integration exports. Foundry passed 137 cases. The SDK, bridge application and tools passed 34, 6 and 25 tests respectively, with seven additional browser cases. `make check-docker` passed for the node, DA and Executor images.

The integration and recovery checks passed. They covered [closed and reserved Open attempts](plans/m2.md#scheduled-attempts-and-recovery), [enrollment across key sources](plans/m5.md#public-key-da-carrier), [History and State agreement](plans/m5.md#external-prover-interface), [bridge deployment with later activations](plans/m5.md#foundry-settlement-deployment), operator rotation, network isolation and race-enabled recovery. The two-Batch delivery gate matched both journals to one finalized transaction, using fixture signature artifacts and a development aggregate. See the [CLI evidence](plans/cli.md) for the limits of that check.

The [execution fixtures](plans/m5.md#execution-policy-replay), [origin eviction and historical payment](plans/m6.md#controlled-two-way-generic), [offline solvency](plans/m6.md#metis-operational-payment) and [mixed receipt accounting](plans/m7.md#competing-l2-deliveries) also passed targeted checks on the final inputs. The [development receipts](plans/m5.md#single-transaction-settlement-and-resource-bounds) and [signed bridge deployments](plans/m6.md#sealed-epochs-and-historical-proofs) use 256-byte Manifests and 896-byte public values. The DA implementation recomputed the full Ethereum Blob KZG commitments. The on-chain verifier used 32-byte development proofs. The compatible upgrades used new implementation addresses with identical runtime code.

**Pending gates.** Keep the [first formal L2 predeploy replacement](plans/m3.md#first-l2-predeploy-hard-fork), [replay of that activation](plans/m5.md#cross-version-l2-predeploy-replay), [real proof programs](plans/m5.md#m53-real-proof), [M6 proofs](plans/m6.md#m6-real-proof), [six checks for the first production proof configuration change](design/contracts/settlement.md#first-change-of-settlement-configuration), a second real signature algorithm and first L1 settlement from nonzero E separate from the development results. They require approved artifacts and actual historical inputs. [Target activation](release.md#release-gates) and [formal cutover](legacy-cutover.md) also require deployment-specific evidence.

## Parallel Development and Cross-Component Interfaces

| Track | Earliest Start | Main Joint Acceptance Stages | Key Interfaces |
| --- | --- | --- | --- |
| Native Protocol / CL | M0 | M2–M4, M5 | SSZ/SMT, authenticated parent and Attempt, CandidateTransition, signing, and Replay |
| geth / EL | M0 | M2–M5 | Real isolated execution, system CALLs, fund transfers, Header/Receipt/Root, and Witness |
| Core Solidity | M0 | M1–M5 | Runtime/ABI/Layout, Hub/Escrow/OperationsVault, L1Origin, and Treasury |
| P2P / Storage | M0 | M2–M5 | SafeSigner, raw descriptors, receipt, CommitID, CommonHead, joint Replay Import, and [persistent key definitions](../storage/README.md) |
| Rust Native STF / External Prover Interface | M0 | M1–M5, M6 bridge extension | Shared rules and golden vectors, authenticated Witness, native Replay, and StateAnchor |
| L1 History / DA | M0 | M4–M5, M6/M7 | L1PublicationPlan, History Witness, ReplayRecord, Batch/Accepted, and record-specific Finality |
| Bridge Contracts | M0 prototype, parallel implementation from M1 | M6–M7 | Envelope, IMT/MPT, historical Layout, RootIdentity, full Receipt, fees, and terminal states |
| Executor / SDK | M0 prototype, parallel implementation from M1 | M7 | Authenticated reads, complete Envelope, canonical records and native evidence, Tile, and ordinary transactions |
| Development verification | M0 | All development stages | Reproducible builds, fault injection, resource tests, and machine-readable specifications |
| Legacy | M0 nonzero-height prototype, parallel from M1 | M9 where applicable | l2state, migration Manifest, compatibility Layout, dual roots, and differential fund checks |

### Cross-Component Interfaces to Freeze First

| Interface or Specification | Producer | Consumer | Items to Freeze |
| --- | --- | --- | --- |
| Native SSZ / StateKey / Signing Domains | T02/T06 | Go, Rust, P2P, DA | Historical schemas, standard SSZ SHA-256 roots, Keccak-256 Key/ID/SignDigest/SMT, ObjectDescriptor/PayloadInputCommitment (P2P §5.1, defined by the native protocol version), exact bytes and domains, proofs, and negative vectors for incorrect algorithms |
| `PreExecuteNormal` / `CandidateTransition` | T04/T09 | Auction, Replay, Rust STF | Parent state, authenticated inputs, isolated execution outputs, and error classification |
| `CommitSignedResult` / `ReadCommonHead` | T08/T12 | P2P, RPC, DA, Executor | Shared CommitID, pinned CL/EL anchors, actual service coverage, and preimage retention |
| Hub/System CALL/Genesis artifacts | T05/T09, Solidity | geth, Rust, Genesis | Selector, CodeHash/Layout, request schema and original bytes, gas and resources, actual return values, and funds |
| `VerifyL1PublicationPlan` / `ProjectL1Origin` | T10/T17F | Auction, Execution, History Guest | Signed facts, interchangeable Witness data for the same facts, parent projection, and historical versions |
| ReplayRecord / Witness Export / StateAnchor | T12/T14/T15 | External Prover, DA, Sync | Canonical original bytes, complete authenticated reads, semantics for missing evidence, and history retention responsibilities |
| Manifest / PublicValues / Accepted | T14/T15/T16/T17F | Solidity, DA, Tracker, Executor | Compact Manifest ABI, ordered Blob Merkle root, authenticated coverage bitmap, Batch-local A, Guest KZG, ordered BatchCommitment and range publication commitment, authenticated L1 history and the specific AcceptedID |
| Envelope / RootIdentity / Layout | T17/T18 | Solidity, Go, Rust, TS, Executor | Source domain, nonce, Fee, historical deployment and storage slots, IMT, and full event preimages |
| `NativeAccepted` / authenticated historical reads | T17F/T12/T20 | Executor/SDK, Bridge | Specific record, actual proof and historical route, pinned state root, and missing-evidence classification |

Logical interfaces support parallel development. The owning specifications and machine-readable specifications freeze exact encodings, dependencies, and resource bounds. Joint acceptance runs close gaps at the interfaces.

## Task Status and Acceptance Evidence

Use one of these values in the Status column of each task or gate.

| Status | Meaning |
| --- | --- |
| `todo` | Work on this scope has not started and there is an actionable next step. |
| `in_progress` | Work has started and an implementation or acceptance step can still advance. |
| `done` | The task's stated delivery and acceptance have passed. Link the evidence and name any controlled version or rehearsal scope. |
| `blocked` | The next necessary step depends on an unavailable input, external delivery, or prerequisite gate. Name the dependency and what lets work resume. |

Retain the specification's T/L work packages and V, DZ, EX, and SC acceptance IDs. Give independently verifiable deliverables separate rows when their statuses differ. Update the corresponding row when a status changes and keep the index links to unfinished development work current.

### Recording Acceptance Evidence

Keep one current entry per acceptance property in its owning plan. For development work, use the milestone’s Acceptance Evidence section under the owning work package. Record target-network and formal cutover results with their respective gates. Record or update it when the property first passes, its observed result or acceptance status changes, or its reproduction inputs, procedure or expected result change materially. Link shared evidence from other rows and plans. Keep results from routine fixes, reruns and behavior-preserving maintenance in tests, CI or the PR record.

Write each entry so a reviewer with a fresh checkout and the stated prerequisites can check the conclusion. Give the versions, network, protocol inputs, commands, expected behavior, observed results and pending gates. Link shared setup instructions. Group limitations, failed checks and unresolved outcomes together.

- **Repeat a scenario.** Start from tracked inputs or explain how to generate them. Commands may write to ignored directories such as `build/`. Identify outputs relative to the new run and say which checks require live services. Never rely on files left by a previous run or use a temporary directory name to identify evidence.
- **Compare results.** State what must agree within each run. Label measured costs, heights, addresses and identifiers from a particular deployment as observations. A fresh network can produce different values. Keep inputs, commitments and receipts from the same deployment together.
- **Replay exact inputs.** When a claim depends on the original bytes, commit the smallest public input set and its verification procedure. Use `spec/testvectors/` for shared vectors, package `testdata/` for regression inputs and tables or CSV files beside the owning plan for measurements. Exclude credentials, private keys and working databases.
- **Handle gaps.** If required inputs are missing, identify what remains verifiable and what must be regenerated or recovered. Reassess the owning task or gate against its criteria. A new run can demonstrate the behavior but cannot establish the contents of a missing historical record.

Keep host runtime details out of acceptance evidence, including hostnames, usernames, local absolute paths, OS and hardware information, processes, environment variables, ports, and host logs. Use repository-relative paths in commands and artifact references. If the protocol explicitly requires real performance or fault testing, retain the acceptance results with host details omitted.

Use independent vectors and the [Collaboration Rules](../AGENTS.md#risk-driven-verification) to preserve the relevant authentication boundaries, negative cases and fault checks.
