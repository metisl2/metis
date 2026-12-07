# Metis L2 Development Plan

This index tracks code deliverables, dependencies, and development acceptance. For target-network approval, see the [M8 Release Plan](release.md). For the formal legacy cutover, see the [Legacy Cutover Plan](legacy-cutover.md). For common checks and CI, see [Build and Development Checks](development.md).

## Development Stages

| Stage | Deliverables | Development Evidence |
| --- | --- | --- |
| [M0 Engineering Foundations and Technical Validation](plans/m0.md) | Toolchain, shared vectors, high-risk prototypes, and items awaiting freeze | [M0 Acceptance](plans/m0.md#acceptance-evidence) / [Keystore V1](plans/m0.md#keystore-v1) / [Foundry build](plans/m0.md#foundry-build) / [Parallel CI](plans/m0.md#parallel-github-actions) / [Docker Image Builds and Publication](plans/m0.md#docker-image-builds-and-publication) / [Automated Recovery Regression](plans/m0.md#automated-recovery-regression) / [Full Go Regression Suite](plans/m0.md#go-full-regression) / [Geth v1.17.11 Regression](plans/m0.md#geth-v11711-regression) / [Prysm volume and history regression](plans/m0.md#prysm-v733-devnet-regression) / [Checkpoint CLI](plans/m0.md#registered-checkpoints-historical-execution-header-recovery) / [Rust RLP Dependency](plans/m0.md#rust-rlp-dependency) / [Rust Alloy Dependencies](plans/m0.md#rust-alloy-basic-dependencies) |
| [M1 Native Protocol and Genesis](plans/m1.md) | Foundational types, canonical encoding, state proofs, and reproducible dual Genesis | [M1 Acceptance](plans/m1.md#acceptance-evidence) / [Native signature policy](plans/m1.md#native-signature-policy-and-genesis-role-binding) / [Fresh Genesis producer](plans/m1.md#fresh-genesis-producer) |
| [M2 Minimal End-to-End NORMAL Flow](plans/m2.md) | Real block production, joint installation, and independent replay | [M2 Acceptance](plans/m2.md#acceptance-evidence) / [Consensus Transition and Node Installation](plans/m2.md#consensus-conversion-and-node-installation) / [Native signature journal](plans/m2.md#native-signature-journal) / [Operator Signing Recovery](plans/m2.md#operator-signature-recovery) / [Remote Operator Signing](plans/m2.md#remote-operator-signing) |
| [M3 Full Consensus and Native Economics](plans/m3.md) | Three result types, roles, funds, recovery rounds, and upgrades | [Two-stage key activation](plans/m3.md#two-stage-keyid-activation) / [Signature policy at role rotation](plans/m3.md#signature-policy-at-role-rotation) / [KeyReveal penalty evidence](plans/m3.md#keyreveal-attribution) / [M3 Acceptance](plans/m3.md#acceptance-evidence) / [Auction Authorization and Signing Journal](plans/m3.md#bidding-authorization-and-signature-logs) |
| [M4 Core Chain and Distributed Network](plans/m4.md) | Devnet, real L1 sources, P2P, catch-up, public RPC, and fees | [M4 Acceptance](plans/m4.md#acceptance-evidence) / [Native role routing](plans/m4.md#native-role-routing-and-rotation) / [Embedded L1 synchronization](plans/m4.md#embedded-l1-synchronization) / [Prysm cross-fork regression](plans/m4.md#prysm-v733-cross-fork-regression) / [Standalone startup and recovery](plans/m4.md#standalone-node-catch-up-and-recovery) / [Shared node runtime](plans/m4.md#shared-node-runtime) / [Node telemetry](plans/m4.md#node-telemetry) / [Transaction Pool and Common Head](plans/m4.md#sequencer-transaction-pool-and-historical-fees) / [Proof RPC parameter compatibility](plans/m4.md#proof-rpc-parameter-compatibility) / [RPC transports and subscriptions](plans/m4.md#rpc-transports-and-subscriptions) / [KeyReveal propagation](plans/m4.md#keyreveal-propagation) |
| [M5 DA / ZK / Ethereum Settlement](plans/m5.md) | Replay DA, proof delivery interface, settlement, finality, and dual-root recovery | [KeyReveal attribution in Raw Replay](plans/m5.md#key-reveals-in-raw-replay) / [M5 Acceptance](plans/m5.md#acceptance-evidence) / [Variable-length Raw Replay](plans/m5.md#variable-length-raw-replay-signatures) / [L1 settlement deployment](plans/m5.md#foundry-settlement-deployment) / [Snapshot Authentication and Node Installation Rechecks](plans/m5.md#snapshot-authentication-and-node-installation-recheck) / [Scheduled source profiles and DA recovery](plans/m5.md#scheduled-source-profiles-and-da-recovery) / [Embedded settlement synchronization](plans/m5.md#embedded-settlement-synchronization) / [Archive Replay and settlement tags](plans/m5.md#archive-replay-and-settlement-tags) |
| [M6 Bidirectional Bridge and Assets](plans/m6.md) | Contracts on both chains, assets, historical proofs, fees, and refunds | [M6 Acceptance](plans/m6.md#acceptance-evidence) / [L1 bridge deployment](plans/m6.md#foundry-bridge-deployment) / [Protected Generic delivery](plans/m6.md#protected-generic-delivery) / [SC13 callback gas](plans/m6.md#controlled-generic-callback-gas) / [Glamsterdam gas compatibility](reviews/glamsterdam-gas-invariants.md) |
| [M7 Executor and Proof Data Service](plans/m7.md) | Indexing, publication, worker account scheduling, Go and TypeScript SDKs, browser bridge and persistent bridge devnet | [M7 Acceptance](plans/m7.md#acceptance-evidence) / [Keystore V1 Signing](plans/m7.md#keystore-v1-signing) / [Generic target wait policy](plans/m7.md#generic-target-wait-policy) / [Protected Generic wallet](plans/m7.md#protected-generic-wallet) / [Browser Wallet](plans/m7.md#browser-bridge-wallet) / [Bridge Devnet](plans/m7.md#persistent-bridge-devnet) / [Working account limits and reserve recovery](plans/m7.md#working-account-limits-and-reserve-recovery) |
| [M9 Legacy Technical Work Packages](plans/m9.md) | Legacy import, compatibility, controlled rehearsal, and fund verification | [M9 Acceptance](plans/m9.md#acceptance-evidence) / [Controlled migration vector](plans/m9.md#controlled-migration-vector-refresh) |

Fresh Genesis is the main development path. M0–M2 establish the first end-to-end Genesis → NORMAL → Commit → Independent Replay flow. M3–M7 expand application and network capabilities. Rust STF, Ethereum History, P2P, and shared bridge components proceed in parallel from M0. The M9 nonzero-height prototype can start in M0. Remaining M9 development follows its actual dependencies and can proceed before the fresh release.

## Parallel Development and Cross-Component Interfaces

| Track | Earliest Start | Main Joint Acceptance Stages | Key Interfaces |
| --- | --- | --- | --- |
| Native Protocol / CL | M0 | M2–M4, M5 | SSZ/SMT, HeightContext, CandidateTransition, signing, and Replay |
| geth / EL | M0 | M2–M5 | Real isolated execution, system CALLs, fund transfers, Header/Receipt/Root, and Witness |
| Core Solidity | M0 | M1–M5 | Runtime/ABI/Layout, Hub/Escrow/Registry, L1Origin, and Vault |
| P2P / Storage | M0 | M2–M5 | SafeSigner, raw descriptors, receipt, CommitID, CommonHead, joint Replay Import, and [persistent key definitions](../storage/README.md) |
| Rust Native STF / External Prover Interface | M0 | M1–M5, M6 bridge extension | Shared Profile and Golden Vectors, authenticated Witness, raw Replay, and StateAnchor |
| L1 History / DA | M0 | M4–M5, M6/M7 | L1PublicationPlan, History Witness, ReplayRecord, Batch/Accepted, and record-specific Finality |
| Bridge Contracts | M0 prototype, parallel implementation from M1 | M6–M7 | Envelope, IMT/MPT, historical Layout, RootIdentity, full Receipt, fees, and terminal states |
| Executor / SDK | M0 prototype, parallel implementation from M1 | M7 | Authenticated reads, complete Envelope, Accepted Finality Evidence, Tile, and ordinary transactions |
| Development verification | M0 | All development stages | Reproducible builds, fault injection, resource tests, and machine-readable specifications |
| Legacy | M0 nonzero-height prototype, parallel from M1 | M9 where applicable | l2state, migration Manifest, compatibility Layout, dual roots, and differential fund checks |

### Cross-Component Interfaces to Freeze First

| Interface or Specification | Producer | Consumer | Items to Freeze |
| --- | --- | --- | --- |
| Native SSZ / StateKey / Signing Domains | T02/T06 | Go, Rust, P2P, DA | Historical schemas, standard SSZ SHA-256 roots, Keccak-256 Key/ID/SignDigest/SMT, ObjectDescriptor/PayloadInputCommitment (P2P §5.1, sourced from the Protocol Profile), exact bytes and domains, proofs, and negative vectors for incorrect algorithms |
| `PreExecuteNormal` / `CandidateTransition` | T04/T09 | Auction, Replay, Rust STF | Parent state, authenticated inputs, isolated execution outputs, and error classification |
| `CommitSignedResult` / `ReadCommonHead` | T08/T12 | P2P, RPC, DA, Executor | Shared CommitID, pinned CL/EL anchors, actual service coverage, and preimage retention |
| Hub/System CALL/Genesis artifacts | T05/T09, Solidity | geth, Rust, Genesis | Selector, CodeHash/Layout, historical schemas, gas and resources, actual return values, and funds |
| `VerifyL1PublicationPlan` / `ProjectL1Origin` | T10/T17F | Auction, Execution, History Guest | Signed facts, interchangeable Witness data for the same facts, parent projection, and historical versions |
| ReplayRecord / Witness Export / StateAnchor | T12/T14/T15 | External Prover, DA, Sync | Canonical original bytes, complete authenticated reads, semantics for missing evidence, and history retention responsibilities |
| Manifest / PublicValues / Accepted | T14/T15/T16/T17F | Solidity, DA, Tracker, Executor | ABI, Keccak-256 Batch-local A and Blob digests, wide Hash-to-Field, standard KZG, actual historical facts, and the specific AcceptedID |
| Envelope / RootIdentity / Layout | T17/T18 | Solidity, Go, Rust, TS, Executor | Source domain, nonce, Fee, historical deployment and storage slots, IMT, and full event preimages |
| `GetAcceptedFinalityEvidence` / authenticated historical reads | T17F/T12/T20 | Executor/SDK, Bridge | Specific record, actual proof and historical route, pinned state root, and missing-evidence classification |

Logical interfaces support parallel development. The owning specifications and machine-readable Profiles freeze exact encodings, dependencies, and resource bounds. Joint acceptance runs close gaps at the interfaces.

## Development Completion Rules

- Retain the specification's T/L work package IDs and V, DZ, EX, and SC acceptance IDs. Maintain each status on the corresponding stage task row. Incomplete means no deliverable has passed acceptance. Partially Complete means a portion has passed and development gaps remain. Complete means code and acceptance for the agreed development scope are delivered. State the scope for entries that use a controlled Profile.
- Each stage's Acceptance Evidence records rerun commands, inputs, actual results, preimage or artifact references, and remaining development gaps. Cover the actual authentication boundaries for joint installation, original signatures, and historical inputs. Development can run real Ethereum clients and Blob publication or use an isolated development verifier to validate local interfaces.
- Go, Rust, Solidity, and TypeScript share machine-readable specifications and independently derived expected vectors. Use the [Collaboration Rules](../AGENTS.md#risk-driven-verification) to select boundary, negative, differential, and fault checks for critical paths. Release records can reference development evidence. Record on-site results for the target deployment in the release or cutover plan.

## Current Development Priorities

- Freeze the Blob Binding transcript and security parameters for [M0.7 / DZ03](plans/m0.md#blob-binding-independent-review) after independent review. Use the stage record to reproduce the implemented candidate and vectors.
- The controlled [M7.5](plans/m7.md#authentication-publication-and-index-recovery-regression) evidence covers the current authentication and fallback paths. Permanent invalidation still requires authenticated evidence of irreversible retirement from the route.
- The stage task tables track other partially complete work, completed portions, and pending deliverables. Once development is complete, follow the applicable scope in the [Release Plan](release.md).
