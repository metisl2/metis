# Metis L2 Development Plan

This index tracks code deliverables, dependencies, and development acceptance. For target-network approval, see the [M8 Release Plan](release.md). For the formal legacy cutover, see the [Legacy Cutover Plan](legacy-cutover.md). For common checks and CI, see [Build and Development Checks](development.md).

## Development Stages

| Stage | Deliverables | Remaining Development Work | Evidence |
| --- | --- | --- | --- |
| [M0 Engineering Foundations and Technical Validation](plans/m0.md) | Toolchain, shared vectors, high-risk prototypes, and items awaiting freeze | [Hosted Check](plans/m0.md#m01-hosted-check), [release images](plans/m0.md#m01-image-publication), [hosted recovery](plans/m0.md#m01-hosted-recovery), [hosted settlement](plans/m0.md#m01-hosted-settlement), [DZ03 freeze](plans/m0.md#m07-dz03) | [Acceptance](plans/m0.md#acceptance-evidence) |
| [M1 Native Protocol and Genesis](plans/m1.md) | Foundational types, canonical encoding, state proofs, and reproducible dual Genesis | — | [Acceptance](plans/m1.md#acceptance-evidence) |
| [M2 Minimal End-to-End NORMAL Flow](plans/m2.md) | Real block production, joint installation, and independent replay | — | [Acceptance](plans/m2.md#acceptance-evidence) |
| [M3 Full Consensus and Native Economics](plans/m3.md) | Three result types, roles, funds, recovery rounds, and upgrades | [First Hub hard fork](plans/m3.md#first-hub-hard-fork) | [Acceptance](plans/m3.md#acceptance-evidence) |
| [M4 Core Chain and Distributed Network](plans/m4.md) | Devnet, real L1 sources, P2P, catch-up, public RPC, and fees | [P2P runtime](plans/m4.md#p2p-runtime-optimization), [Hoodi cross-fork acceptance](plans/m4.md#m41-hoodi) | [Acceptance](plans/m4.md#acceptance-evidence) |
| [M5 DA / ZK / Ethereum Settlement](plans/m5.md) | [Publisher account](plans/m5.md#publisher-working-account), Replay DA, proof delivery interface, settlement, finality, and dual-root recovery | [Cross-version Hub replay](plans/m5.md#cross-version-hub-replay), [Real-proof joint acceptance](plans/m5.md#m53-real-proof), [Real Proven Replay proof integration](plans/m5.md#m53-proven-replay), [KeyReveal proof and availability](plans/m5.md#m53-keyreveal-proof), [Production Blob coverage and proofs](plans/m5.md#m53-blob-coverage-proof), [KeyReveal fee proof and joint acceptance](plans/m5.md#m53-keyreveal-fee-proof), [KeyReveal development performance](plans/m5.md#m53-keyreveal-performance) | [Acceptance](plans/m5.md#acceptance-evidence) |
| [M6 Bidirectional Bridge and Assets](plans/m6.md) | Contracts on both chains, [ERC20 registration and upgrades](plans/m6.md#standard-erc20-registration-and-upgrades), historical proofs, fees, and refunds | [Real-proof bridge joint acceptance](plans/m6.md#m6-real-proof) | [Acceptance](plans/m6.md#acceptance-evidence) |
| [M7 Executor and Proof Data Service](plans/m7.md) | Indexing, publication, [worker account scheduling](plans/m7.md#shared-working-accounts), Go and TypeScript SDKs, browser bridge and persistent bridge devnet | — | [Acceptance](plans/m7.md#acceptance-evidence) |
| [M9 Legacy Technical Work Packages](plans/m9.md) | Legacy import, compatibility, controlled rehearsal, and fund verification | — | [Acceptance](plans/m9.md#acceptance-evidence) |

Target-network work is tracked by the [M8 release gates](release.md#release-gates). Formal legacy actions are tracked by the [cutover gates](legacy-cutover.md#before-the-formal-cutover).

Fresh Genesis is the main development path. M0–M2 establish the first end-to-end Genesis → NORMAL → Commit → Independent Replay flow. M3–M7 expand application and network capabilities. Rust STF, Ethereum History, P2P, and shared bridge components proceed in parallel from M0. The M9 nonzero-height prototype can start in M0. Controlled M9 development can proceed before the fresh release.

The [CLI responsibilities work package](plans/cli.md) tracks the four production entry points and the CLI regression checks shared by M0, M1, M4, M5, M7, and M9.

### Selected Acceptance Evidence by Stage

- **M0** [Rust dependencies](plans/m0.md#rust-alloy-basic-dependencies)
- **M1** [Auction parameters](plans/m1.md#auction-parameters-at-genesis)
- **M2** [NORMAL environment](plans/m2.md#normal-execution-environment)
- **M3** [EndBlock settlement and permanent registration](plans/m3.md#endblock-settlement-and-permanent-registration) · [KeyReveal DA payment and Tip escrow](plans/m3.md#sequencer-creation-and-keyreveal-fees)
- **M4** [Signed auctions](plans/m4.md#signed-auctions-and-sequencer-availability) · [Live Header receipts and Relay recovery](plans/m4.md#live-header-receipts-and-relay-recovery) · [Signed synchronization](plans/m4.md#height-by-height-replay-of-chunked-signed-archives) · [Operator rotation](plans/m4.md#role-rotation-source-update-and-backup-relay) · [OperationsVault](plans/m4.md#cost-reconciliation-and-operating-funds) · [Parent-anchor fees](plans/m4.md#fulu-source-publication-and-parent-projection) · [KeyReveal relay and fee queries](plans/m4.md#fee-aware-rotation-and-operator-queries)
- **M5** [EndBlock replay resources](plans/m5.md#registration-endblock-and-identity-replay-resources) · [Blob coverage](plans/m5.md#blob-coverage-development-acceptance) · [Recovery CPU and I/O](plans/m5.md#recovery-cpu-and-io) · [Settlement and finality](plans/m5.md#continuous-settlement-and-record-specific-finality) · [Current-Profile Settlement archives](plans/m5.md#m529-settlement-archives) · [Maximum Batch gas](plans/m5.md#single-transaction-settlement-and-resource-bounds) · [Proven Replay §12 matrix](plans/m5.md#proven-replay-acceptance-matrix) · [Native verification and P2P measurements](plans/m5.md#repository-performance-measurements) · [Dual-archive retention and signer retirement](plans/m5.md#signature-retention-and-signer-retirement) · [Online mixed-evidence installation](plans/m5.md#canonical-history-storage) · [Finalized unsigned recovery](plans/m5.md#offline-finalized-unsigned-recovery) · [Safe replay and rollback](plans/m5.md#nonfinal-accepted-unsigned-recovery)
- **M6** [Public delivery and fee claims](plans/m6.md#public-delivery-and-fee-claims)
- **M7** [Competing L2 deliveries](plans/m7.md#competing-l2-deliveries)

### Cross-Stage Evidence

Execution resource governance spans [Execution parameters at Genesis](plans/m1.md#execution-parameters-at-genesis), [Gas growth and candidate reconstruction](plans/m2.md#gas-growth-and-candidate-reconstruction), [Execution governance and bid accounting](plans/m3.md#execution-governance-and-bid-accounting), [Execution queries and bid delivery](plans/m4.md#execution-queries-and-bid-delivery), [Execution policy replay](plans/m5.md#execution-policy-replay).

Historical DA fee evidence follows [joint publication and WAL recovery](plans/m2.md#consensus-conversion-and-node-installation), [receipt errors](plans/m4.md#historical-fees-for-wallets), [lookup and Witness retention](plans/m4.md#automatic-historical-maintenance-and-path-mpt), [snapshot replay](plans/m5.md#dual-root-snapshot-and-post-anchor-replay), [state rotation](plans/m5.md#live-dual-root-state-reclamation), and [signature retention](plans/m5.md#signature-retention-and-signer-retirement).

## Parallel Development and Cross-Component Interfaces

| Track | Earliest Start | Main Joint Acceptance Stages | Key Interfaces |
| --- | --- | --- | --- |
| Native Protocol / CL | M0 | M2–M4, M5 | SSZ/SMT, HeightContext, CandidateTransition, signing, and Replay |
| geth / EL | M0 | M2–M5 | Real isolated execution, system CALLs, fund transfers, Header/Receipt/Root, and Witness |
| Core Solidity | M0 | M1–M5 | Runtime/ABI/Layout, Hub/Escrow/OperationsVault, L1Origin, and Treasury |
| P2P / Storage | M0 | M2–M5 | SafeSigner, raw descriptors, receipt, CommitID, CommonHead, joint Replay Import, and [persistent key definitions](../storage/README.md) |
| Rust Native STF / External Prover Interface | M0 | M1–M5, M6 bridge extension | Shared Profile and Golden Vectors, authenticated Witness, native Replay, and StateAnchor |
| L1 History / DA | M0 | M4–M5, M6/M7 | L1PublicationPlan, History Witness, ReplayRecord, Batch/Accepted, and record-specific Finality |
| Bridge Contracts | M0 prototype, parallel implementation from M1 | M6–M7 | Envelope, IMT/MPT, historical Layout, RootIdentity, full Receipt, fees, and terminal states |
| Executor / SDK | M0 prototype, parallel implementation from M1 | M7 | Authenticated reads, complete Envelope, canonical records and native evidence, Tile, and ordinary transactions |
| Development verification | M0 | All development stages | Reproducible builds, fault injection, resource tests, and machine-readable specifications |
| Legacy | M0 nonzero-height prototype, parallel from M1 | M9 where applicable | l2state, migration Manifest, compatibility Layout, dual roots, and differential fund checks |

### Cross-Component Interfaces to Freeze First

| Interface or Specification | Producer | Consumer | Items to Freeze |
| --- | --- | --- | --- |
| Native SSZ / StateKey / Signing Domains | T02/T06 | Go, Rust, P2P, DA | Historical schemas, standard SSZ SHA-256 roots, Keccak-256 Key/ID/SignDigest/SMT, ObjectDescriptor/PayloadInputCommitment (P2P §5.1, sourced from the Protocol Profile), exact bytes and domains, proofs, and negative vectors for incorrect algorithms |
| `PreExecuteNormal` / `CandidateTransition` | T04/T09 | Auction, Replay, Rust STF | Parent state, authenticated inputs, isolated execution outputs, and error classification |
| `CommitSignedResult` / `ReadCommonHead` | T08/T12 | P2P, RPC, DA, Executor | Shared CommitID, pinned CL/EL anchors, actual service coverage, and preimage retention |
| Hub/System CALL/Genesis artifacts | T05/T09, Solidity | geth, Rust, Genesis | Selector, CodeHash/Layout, request schema and original bytes, gas and resources, actual return values, and funds |
| `VerifyL1PublicationPlan` / `ProjectL1Origin` | T10/T17F | Auction, Execution, History Guest | Signed facts, interchangeable Witness data for the same facts, parent projection, and historical versions |
| ReplayRecord / Witness Export / StateAnchor | T12/T14/T15 | External Prover, DA, Sync | Canonical original bytes, complete authenticated reads, semantics for missing evidence, and history retention responsibilities |
| Manifest / PublicValues / Accepted | T14/T15/T16/T17F | Solidity, DA, Tracker, Executor | Compact Manifest ABI, ordered Blob Merkle root, authenticated coverage bitmap, Batch-local A, standard KZG, authenticated L1 history and the specific AcceptedID |
| Envelope / RootIdentity / Layout | T17/T18 | Solidity, Go, Rust, TS, Executor | Source domain, nonce, Fee, historical deployment and storage slots, IMT, and full event preimages |
| `NativeAccepted` / authenticated historical reads | T17F/T12/T20 | Executor/SDK, Bridge | Specific record, actual proof and historical route, pinned state root, and missing-evidence classification |

Logical interfaces support parallel development. The owning specifications and machine-readable Profiles freeze exact encodings, dependencies, and resource bounds. Joint acceptance runs close gaps at the interfaces.

## Task Status and Acceptance Evidence

Use one of these values in the Status column of each task or gate.

| Status | Meaning |
| --- | --- |
| `todo` | Work on this scope has not started and there is an actionable next step. |
| `in_progress` | Work has started and an implementation or acceptance step can still advance. |
| `done` | The task's stated delivery and acceptance have passed. Link the evidence and name any controlled Profile or rehearsal scope. |
| `blocked` | The next necessary step depends on an unavailable input, external delivery, or prerequisite gate. Name the dependency and what lets work resume. |

Retain the specification's T/L work packages and V, DZ, EX, and SC acceptance IDs. Give independently verifiable deliverables separate rows when their statuses differ. Update the corresponding row when a status changes and keep the index links to unfinished development work current.

### Recording Acceptance Evidence

Keep one current entry per acceptance property in its owning plan. For development work, use the milestone’s Acceptance Evidence section under the owning work package. Record target-network and formal cutover results with their respective gates. Record or update it when the property first passes, its observed result or acceptance status changes, or its reproduction inputs, procedure or expected result change materially. Link shared evidence from other rows and plans. Keep results from routine fixes, reruns and behavior-preserving maintenance in tests, CI or the PR record.

Keep each entry concise. Include the applicable versions and Profile, repository-relative reproduction commands, protocol inputs, expected and observed results, artifact references and pending gates. Group limitations together. Report failed checks and unresolved outcomes that affect acceptance.

Keep host runtime details out of acceptance evidence, including hostnames, usernames, local absolute paths, OS and hardware information, processes, environment variables, ports, and host logs. Use repository-relative paths in commands and artifact references. If the protocol explicitly requires real performance or fault testing, retain the acceptance results with host details omitted.

Use independent vectors and the [Collaboration Rules](../AGENTS.md#risk-driven-verification) to preserve the relevant authentication boundaries, negative cases and fault checks.
