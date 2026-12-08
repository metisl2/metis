# Architecture and Trust Boundaries

[Native Protocol Specification V1.17.11](README.md) / [Design Audit Index](../README.md)

Confirm instance identity, the authority of the status for CL and EL, and the authentication boundary for L1 facts entering this chain.

Implementation entry: [protocol/identity.go](../../../protocol/identity.go) / [l1source/anchor.go](../../../l1source/anchor.go). Development evidence: [M1 Execution Configuration Commitment and Network Isolation](../../plans/m1.md#execution-configuration-commitment-and-network-isolation) / [M4 Fulu Source Release and Parent Projection](../../plans/m4.md#fulu-source-publication-and-parent-projection).

## 0. Read the rules, specification hierarchy, and design boundaries

### 0.1 First understand the system, then proceed to the code

Metis is an EVM chain where an active Validator and multiple licensed Sequencers run the consensus mechanism, with separate configurations for DA operations and E→M Executor functions. The Validator organizes bidding and determines the consensus blocks; the Sequencers provide pre-executed EVM candidate blocks; the authorized Executor executes Ethereum→Metis messages and records service fees into a unified ledger. The DA role is responsible for data publication and operations, managing two independent METIS funds: the DA pool and the M→E pool. The Prover is responsible for proof-of-computation and does not participate in the economic incentives within the consensus process, with governance authority to manage it. The same Owner of the Ethereum L1Settlement maintains two authorized sets: one for DA publication and another for Settlement submissions. DA operators can be granted both types of permissions, while no L2 role or Prover has automatic L1 access.

The system has two state domains that must be submitted in coordination: the native Consensus State of the Consensus Layer (CL), and the standard EVM Execution State of the Execution Layer (EL). A consensus block may not contain an EVM block, but an EVM block cannot exist independently from the corresponding NORMAL consensus block. Bridge messages, bridge fees, and DA operating funds belong to the real EVM contract state; while role bonds, fixed rewards, bidding income, and principal payments belong to the native Consensus State.

```mermaid
flowchart TD
    L1["Ethereum: Finality / Header"] --> S["L1 Synchronizer: Unified Anchor Authentication"]
    S --> V["Validator: Open / BidSet / Selection / Result"]
    Q["Sequencers: Candidate NORMAL Pre-execution"] <-->|"Open / Bid / Reveal"| V
    V --> C["CL: Unique Consensus SMT"]
    V --> E["EL: geth / Standard EVM State"]
    C <-->|"Native request, L1Origin, real migration, joint submission"| E
    E --> B["Solidity: Bridge / Outbox / FeeLedger / Vault"]
    X["EL: L2ExecutorRegistry"] -->|"Operator executes / Registry Owner receives ETH"| B
    D["EL: L2DARegistry"] -->|"DA Owner: Manage Two Operating Vaults"| B
    C --> A["Full/Archive Node: Shared Commit / Replay"]
    E --> A
    A --> DA["Independent Go DA Tool: Batch / Blob / Archive"]
    A --> PR["Rust Prover: Stateless STF / Guest / Aggregation"]
    DA -->|"Official Publication"| SET["Ethereum: L1Settlement"]
    DA -->|"Prepared Batch / Unreliable Delivery"| PR
    SET -->|"Verified L1 View / Parent Anchor and Publication"| PR
    HR["L1HistoryRegistry: EIP-4788"] --> PR
    PR -->|"Authorize submission of complete Proof"| SET
    GOV["L1Settlement Owner: Manages two authorization collections separately"] --> SET
    SET --> TRACK["Node: FinalityTracker (Non-consensus)"]
    A --> EX["Independent Go Executor: Message Indexing / IMT / Dual-Link Transactions"]
    S -->|"Authentication L1 Historical Read"| EX
    SET -->|"Specific Accepted Records"| EX
    PR -->|"Accepted Finality Proof Product"| EX
    EX -->|"E→M Operator: Regular Transactions"| E
    EX --> CDN["M→E Permanent Merkle Tiles / Evidence / CDN"]
    CDN --> CLIENT["Go/TS SDK: Client Proof"]
    CLIENT -->|"Public execution as required"| L1B["Ethereum: L1BridgeDispatcher"]
    EX -->|"Optional authorization for submission"| L1B
```

**Minimum main chain to get started first:** Independent Genesis → Freeze height context → Sign AuctionOpen → Sequencer full pre-execution → Bid/Selection/Reveal → Validator replay → PBTS timing and durable signing → CL/EL joint submission → Replay DA/full ZK → Ethereum Accepted-finalized. The bridge is certified based on direction and applicable mapping/functional version; BootstrapProof is available to receive, and the source is enabled for sending. Chain migration is just another Genesis construction path, and does not change the normal block production protocol.

CL only manages the native parameters such as Validator, Sequencer, economic qualifications, funds, and actual consumption; the DA Owner, Executor authorization, source bridge rates, and each business contract Owner in EL are directly managed within the EVM. The access, configuration, and adjustment of Prover are handled by the governance capabilities. The ordinary business Owner is separated from the protocol-level upgrade authority.

### Develop by module

| Module | Main Definition | Work Package |
| --- | --- | --- |
| Native types, state tree, and Genesis | §1.2–1.5, §2.5, §5.5 | T01, T02, T06 |
| Bidding, PBTS, Decisions and Discipline | §2, §4.2–4.4, §5.1–5.4 | T03, T07, T08, T11 |
| Geth Compatibility and NORMAL Joint Execution | §3.1–3.6, §3.12 | T04, T09 |
| Native role requests, consensus funds, Heap/FIFO | §3.12, §4, §5.2 | T05, T06, T09 |
| EL DA / Executor Registry and Local Business Authorization | §1.7, §5.1, §5.3 | T03, T18D, T17, T18 |
| DA Billing and Operations Vault | §3.7–3.11, §4.9 | T09D, T18D, T20 |
| L1 source authentication and EVM mirror | §1.6, §3.13, §7.3–7.4 | T10, T17F, T09 |
| Bidirectional bridge, IMT, Caller, Refund | §6, §1.7 | T17, T18, T19, T19G |
| Executor standalone service, incremental IMT/Tile, client SDK, transaction recovery | §6.12, [Executor Specification](../executor/README.md) | T25 |
| DA/ZK/Settlement Integration | §7 | T14, T15, T16, T17F |
| Node, Signer, Storage, P2P/RPC | §8 | T08, T12, T13, T20, T21, T23 |
| Release and migration of old State | §9–11, Appendix B–C | T22, T24; only legacy: L01–L06 |

### 0.2 Specification Level and Conflict Priority

| Level | How to handle it during development |
| --- | --- |
| Protocol Invariant | Security, finality, identity, fund conservation; cannot be downgraded |
| Protocol Semantics | Legal input, state transitions, observable behaviors, failure categories; all implementations must be consistent |
| Implementation Baseline | Selected project plan; cannot replace it arbitrarily due to parameters that need further measurement |
| Candidate Design | Unconfirmed implementation items; only the selected models that have been confirmed and verified can be included in the implementation baseline |
| Activated Profile | Bytes, algorithms, parameters, and permissions with precise regulatory validity for designated networks, H/E effective coordinates, and historical versions |
| Verification Evidence | Code, Golden Vectors, differential, formal proof, performance, fault injection and auditing; not additional state authority |

In this document, "must" refers to mandatory behavioral constraints. Interface names, logical fields, and pseudocode do not have fixed encoding; suggested slots and unfrozen constants are not considered activated. All components follow the same target protocol and approved machine profile since the initial Genesis. Unactivated designs, formats, and interfaces do not impose implementation requirements. After production, activation changes as per §5.6 are verified, and the true submitted state and asset responsibilities remain unchanged.

**Ethereum Execution Inheritance Rules (applicable to the entire document):** The actual activated historical Ethereum Execution Specification is used. Metis only defines differential testing. Transaction verification, Gas/refund, EVM, standard system operations, Header/MPT/transactions/Receipt/Withdrawal/EIP-7685 commitments and standard RPC are inherited; native SSZ/SMT does not cover standard execution commitments. The Execution Profile must include network registration, H/E effective boundaries, Fork, locked geth/specification version, inheritance/disabling/substitution mechanisms, Metis insertion point, and differential evidence. The upstream specification serves as the semantic basis for inheritance; geth is the implementation baseline. Any inconsistency between the two must be resolved before activation. Ethereum L1 is interpreted according to its own historical Fork. Subsequent forks such as Glamsterdam are adapted forward. T04 is responsible for centralizing differential testing, and other modules reuse its standard tests, but special behaviors and the complete ZK must not be omitted.

**Default general hashing rules (applied to the entire text and specialized specifications):** Metis's custom hashing uses Ethereum Keccak-256; standard SSZ (including Metis native objects) maintains SHA-256 Merkleization. External protocols and proof systems follow their respective specifications. For the complete algorithm boundaries, domain isolation, and implementation validation, see §9.3.1.

### 0.3 Overview of Confirmed Specifications

| Object | Agreement Behavior and Implementation Baseline |
| --- | --- |
| Consensus | Single active Validator; S=H; E only uses NORMAL advancement; three types of decisions; no Bid = no block |
| Time | Configurable local positive Duration P; PBTS; T_open, T_exec, T_cons separation |
| Default General Hash | Ethereum Keccak-256 (32 bytes); standard SSZ SHA-256 Merkleization, algorithms specified by external protocols, and internal algorithms for special proof systems are independently retained per §9.3.1 |
| Native Commitment | Standard SSZ `serialize/hash_tree_root` (SHA-256 Merkleization);Metis custom commitment uses default Keccak-256;Unique 256-layer Keccak-256 Binary SMT;Versioned Hash Key and Typed Value |
| Business Index | Authentication: Binary Min-Heap, Head/Tail FIFO, current native configuration, historical benefits, accounting cumulative |
| Persistence | Pebble v2; default CL and geth independent DB; cross-instance CommitID; independent and non-rollbackable signing responsibility record |
| P2P | Unified go-libp2p Host; Public Kademlia DHT + GossipSub; Hidden Core Node + Specialized Circuit Relay v2; Independent Wire SSZ, Zstd; See §8.4 |
| EVM | Native NORMAL joint execution; coinbase and PREVRANDAO are fixed by Sequencer before the candidate pre-execution; PREVRANDAO does not have a value validation check (execution of Genesis is zero); BaseFeePart is deposited into the Treasury upon each transaction settlement; other standard execution fees are inherited. |
| Cross-domain Funds | Integer Gwei consensus debt and Wei EVM balance; EIP-7685 request, real SubBalance, EIP-4895 payment |
| DA | Must preserve the original Markdown structure, link targets, code within backticks, protocol identifiers, and numbers. Maintain the specified conditions and order. No new transaction types/signature fields added; standardization for independent DA Gas, parent L1Anchor pricing, and actual DA Vault receipts; Replay-based DA; independent Go DA Tool, Ethereum Blob, complete Batch |
| L1 Source | Unique L1Anchor UPDATE/INHERIT; the parent publication source applies the generic L1Origin as needed in the subsequent NORMAL BeginBlock |
| Bridge | Bilateral 32-layer Keccak Epoch IMT; E→M Executor regular transactions Solidity MPT+IMT verification; M→E public Ethereum execution |
| Executor Service | Independent Go; E→M is executed automatically, and M→E is executed on demand. Permanent Merkle Tiles and authentication materials are generated automatically (CommonHead is built in advance, and the specific content is released after Accepted-finalized); Go/TS SDK, independent Pebble v2, dual-chain TxManager, Local Keystore/AWS KMS |
| Bridge Fees | E→M type: First-time terminal full ETH Wei is recorded in Executor account; Earn→Claim/Mint; M→E: Fixed METIS Wei is placed in a independent BridgeFeeVault managed by DA |
| Operation Role | DA Owner manages two operation pools; Executor independently manages the execution and historical ETH claims; Prover is responsible for proofing calculations and does not participate in the economic incentives within the consensus process, with governance capabilities managing it. |
| Publish | L1 DA Publisher/Authorization Prover – two independent multi-address authorization sets; bootstrap-first, specific Accepted-finalized proof with cumulative E>Genesis E, target reception preparation precedes source transmission; METIS – fixed distribution independent access control; legacy – only State migration, old bridge handled separately |

### 0.4 Implementation and Document Boundaries

This project includes consensus, Geth difference, funding, system contracts, bridges, storage, RPC, L1 source, DA/ZK/Settlement, and an independent Executor Service. The special specifications for DA/ZK include a separate definition of Go DA Tool, SSZ Replay Record, Record-aligned Segment, Batch-local Keccak-256 Rolling Accumulator, Manifest/Blob/Publication, Rust Stateless STF, DA/State/History Guest and aggregation, as well as the native Ethereum historical authority and full engineering validation. This document defines system behavior and cross-module interfaces; special implementations and real-world proof cannot be delivered without blocking production, and mock objects cannot replace them.

Five specifications collectively define the system: This document covers system behavior, native protocols, and cross-module interfaces; DA/ZK covers data protocols, full proofs, historical authority, Settlement, and special acceptance checks; P2P covers network behavior, Wire, and network acceptance checks; Executor specifically covers off-chain two-way message services, permanent Tile/Proof data, client construction, transaction management, operations, and EX01–EX16; [Smart Contract Specifications](../contracts/README.md) V1.1.2 defines Solidity implementations, ABI/Storage, deployment/upgrading, and SC01–SC16 (only for legacy, additionally SC17). The relationship between L1Anchor and History Witness is described in §1.6.5, while the common Replay Import, settlement tags, finalized Batch replay and authenticated Archive snapshots between P2P and Ethereum DA are covered in §8.2–8.4, DA/ZK in §13–14, and P2P in §5.5/§8.4/§9.

| Document | Current Document Version | Main definition and document dependencies |
| --- | --- | --- |
| [Native Protocol Specification](README.md) | V1.17.11 | Native consensus, execution, funding, roles, bridge, and overall access control; DA/ZK interface corresponds to V2.0.13, P2P documentation to V1.1.6, and Executor to V1.0.5 |
| [DA and Proof Specification](../da-settlement/README.md) | V2.0.13 | Corresponds to main specification V1.17.11; the only valid DA/ZK-specific definition, independently maintaining Replay, proof, Ethereum historical authority, Settlement, synchronization, and DZ01–DZ13 |
| [P2P Specification](../network/README.md) | V1.1.6 | Independent maintenance of network architecture, Wire, delivery, synchronization, resource security, and V82–V91; DA/ZK interfaces comply with §1.6.5, §8.2.2, §8.4, and DA/ZK V2.0.13 of this document |
| [Executor specification](../executor/README.md) | V1.0.5 | Independent maintenance of E→M automatic execution, M→E on-demand execution, permanent Tile/RootRef/authentication materials, Go/TS SDK, TxManager/Signer, persistence and EX01–EX16; inherits §6, DA/ZK §12 and P2P §8.5/§10 |
| [System Contract Specification](../contracts/README.md) | V1.1.2 | Independently maintain Solidity physical boundaries, typed interfaces, real funds permissions, historical proof layout, contract deployment, and hard forks, SC01–SC16 (only legacy, plus SC17); inherit this document and other specialized interfaces |

This version only records the current document dependency, and does not represent the machine Profile ID, deployment version, or activated declaration. The precise Schema, ABI, Hash Domain, code/dependency version, resource parameters, and implementation/verification evidence remain frozen according to their respective registration tables; items without evidence are kept as `PendingEvidence`. Document references or interface mappings do not indicate closed semantic, implementation, and joint acceptance across documents. Adjustments related to native commitments, signatures, time/cause predicates, state transitions, and complete proofs still need to be reviewed and implemented according to §0.2 and §5.6 as the corresponding main definitions; they cannot be implicitly activated through reference-specific specifications. The Wire implementation does not alter the native semantics.

### 0.5 Implementation Limitations and Items Awaiting Freeze

settlement, precise SSZ/Hash Domain/Proof, signature algorithm, Fork/geth/Pebble version, Gas/capacity, ABI, Storage Layout, true Ethereum history Finality/subsequent, native configuration and normal rotation, Registry permissions and MinBond overall qualification conversion, DA/full proof cost, etc. are frozen according to Appendix B and §10. Missing implementation item markers: `PendingEvidence`; the selected implementation baseline remains valid, and production activation must pass the corresponding access control. L1Anchor can be inherited indefinitely; price deviation, bridge backlog, and L1 settlement delays are operational risks; historical authenticity does not guarantee independent UTC timing or latestness. A permanent disconnection of a single Validator may cause the chain to stop permanently, and the protocol does not guarantee forced transaction inclusion, new key takeover for chain shutdown, or disaster asset exit; unsettled assets and unearned service fees may remain for a long time. Standard wallet compatibility is subject to non-protocol release access control. Special restrictions for chain migration are described in §11.

### 0.6 Specification Terms and Logical Type Index

This table defines the logical names and permitted abbreviations that are shared among the body text, pseudocode, implementation interfaces, and acceptance test cases. The precise field widths, physical storage, and API are fixed by the implementation profile; the abbreviations do not constitute an independent state authority. The generic Registry in the role/fund context must be parsed as either L2DARegistry or L2ExecutorRegistry depending on the operation, and cannot serve as a common authorization entry other than these two. The Asset Mapping Registry and the Deployment Contract Registry maintain their respective responsibilities.

| Standard Name | Meaning and Alternative Names Boundary | Main Definition |
| --- | --- | --- |
| `ConsensusCustodyGwei` | Total derived value of consensus funds or cumulative authentication; `Custody` and `TotalCustody` are abbreviations, not another balance | §4.1.3 |
| `ActiveBond` / `PendingBond` | Single-identity valid principal / unpaid principal that has been moved out; `ReservedUnpaidBondPrincipal` is the accounting category for all unpaid principal (including Heap and FIFO), not another debt claim | §4.1, §4.6 |
| `EverBondQualified` / `BondQualified` / `CanBid` | Historical economic compliance facts / Current Bond derived conditions relative to the frozen MinBond / Current Bid admission conditions; No additional state authority is established for the latter two. | §2.6, §4.2, §5.2.1 |
| `NativeParameters` / `ValidatorConfig` | CL Current native parameter atomic configuration group / Unique Validator Key and revenue beneficiary address; Parent state configuration for the current H, modification support for the next H | §3.9.3, §5.2 |
| `HeightContext` / `HeightContextRef` | H Parent identity frozen before the first open, valid parameters/roles and economic eligibility context / authentication references; not equal to the status of a newly submitted CL | §2.6 |
| `RecoveryRound` / `RecoveryNotice` | The original Selection delivery window is round=0; the recovery round for the same H/Selection and the explicit new window authorization signed by the original H Validator are not new Attempts, result types, or execution inputs. | §2.9 |
| `L2DARegistry` / `DA Owner` | The sole DA management authority for the two-operating EL Vault / the current non-zero Owner; only owner/pendingOwner, with no DA entity ID or private historical claims | §5.3.1, §4.9 |
| `L2ExecutorRegistry` | E→M Authorization Execution and Service Fee Collection Authority | §5.3.2, §1.7 |
| `L1Anchor` / `L1PublicationPlan` | The only authenticated L1 finalized Header and historical cost-derived/frozen parent Anchor, UPDATE or INHERIT, candidate Anchor, and actual specification input; the auxiliary History Witness can be replaced, see §1.6.5 | §1.6 |
| `L1Origin` | The parent L1Anchor represents a protected EVM circular log proving the general state projection; no separate authoritative source is established. | §3.13 |
| `RootIdentity` / `AuthenticationEvidence` | Hashiine immutable specification identity / Specific historical evidence of initial authentication of this identity; Cache only contains authentication history facts | §6.10 |
| `FinalityTracker` | Rebuildable node DA/Accepted/Finalized index; does not participate in consensus conversion, CommitID, or payment authorization | §8.2.2 |
| `CandidateTransition` / `ExecutionResult` / `ConsensusDraft` | Isolated candidate joint conversion / complete EL output / unfinalized CL subsequent business status; not part of the signed result | §3.1 |
| Finalize / Seal / Sign / Install / Commit | Finalize: After meeting the timestamp requirements, it generates the exact un-signed result. Seal: Durablely stores the preimage and the signing intent, and cannot be changed thereafter. Sign: Only signs the sealed preimage. Install: Durablely installs the participation state domain based on the same CommitID. Commit: Completes the verification of the signed result and the installation of the shared atom. The block dedicated to consensus only installs CL. | §2.7, §3.1, §8.1–8.2 |
| `L1 DA Publisher` / `L1 Authorized Prover` | L1 addresses that respectively possess the rights to publish via `publishBatch` or `publishDA` and submit proofs via `acceptRange`; Settlement Submitter is an abbreviated term for the latter's responsibilities, and does not represent a third type of authorization | §7.4.1 |
| `Prover` | Responsible for proving the calculations; does not participate in the economic incentives within the consensus, managed by governance capabilities | §5.3.4 |
| `Proof Generator` / `Proof Worker` | Formal definition: The technical entity that implements Witness/Proof; any entity can compute or verify it independently, and formal submission requires verification of the corresponding L1 permissions | §5.3.4, §7.4.1 |
| `L2Executor` / `Executor Owner` | Current E→M Authorization Address / Management Execution Authorization and Service Fee Registry Owner | §5.3, §6.5, §6.8 |
| `Executor Service` / `L1 Execution Account` | Independent chain-based bidirectional services / M→E: Optional regular public execution accounts; neither of these are new on-chain roles | §6.12, Special Section on Executor §0–1 |
| `RootRef` / `TileProfileID` | Unchangeable RootIdentity, evidence positioning, and Tile format references / standalone Tile format version; not a on-chain root or final authoritative version | Executor Special Section §4–7 |
| `FinalizeCandidate` | During the NORMAL phase 8, candidate CL/EL outputs that can be independently replayed are generated; no final consensus signing intent is produced. | §3.12.3 |
| Publish | CL source deployment refers to writing to this H's subsequent state and taking effect with a Commit; Head deployment refers to becoming visible externally after joint installation; P2P broadcasting and L1 DA deployment are neither equivalent to a Commit. | §1.6, §7, §8.2 |
| `P0–P3` / `Phase 0–4` | Contract Upgrade Security Level / Development Phase; Not Mixed Use | §1.7.6, §10.3 |

### 0.7 Feature Module Contracts and Development Entry

The module is delivered in the following eight dimensions: responsibilities, authoritative state, interfaces, state transition, failure semantics, dependencies, acceptance criteria, and pending items. The main body definition, Appendix D, complete V use cases, and all applicable Gate requirements are mandatory. Authentication inputs/explicit results are used between modules, without implicitly granting permissions through shared mutable global variables. The following "dependencies" refer to behavioral interfaces or joint acceptance relationships, not build dependencies that require each module to complete sequentially; bidirectional dependencies must be decoupled through agreed interfaces, parent snapshot, and candidate output, with production access controls specified in §10.

#### M01 Native Protocol and State Authentication

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | Maintain network domains, historical profiles, SSZ objects, single-rooted SMT and Genesis; order is not determined. |
| Authoritative Status | Authentication CL Typed Values, SMT Root; object root, BlockID, and signature fields are independent. |
| API | `Encode/DecodeCanonical`, `VerifySMTProof` (native SMT proof, distinct from the full state transition proof in §7.7)`VerifyStateProof`, `ApplyStateWrites(parentRoot, orderedWrites, witness)` → new root/specification Witness. |
| State Transition | §1.3.1, §2.5, §5.5: Merge the tree entries after the tasks are completed in sequence, with independent recalculation. |
| Failure semantics | Reject non-standard bytes, incorrect domains, and incorrect roots; nodes lacking are unverifiable, and no empty values are fabricated. |
| Dependencies | Historical Profile, real-world business transition; Genesis determines the NetworkInstanceID first. |
| Acceptance | T01/T02/T06; V01–V03, V15, V68–V72; G-B/C/E. |
| Pending freeze | Schema, DST, Proof encoding, signature algorithm, and worst-case cost. |

#### M02 Bidding, Decisions, and Signatures

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | Manage H/Attempt, BidSet, Selection, current RecoveryRound/RecoveryNotice, delivery responsibility assignment, and PBTS; do not handle NORMAL construction. |
| Authoritative Status | Independent durability signer/Attempt/Recovery rounds and notification intent logging; CL discipline and economics are written to candidates by the common conversion and funding module. |
| API | `PrepareHeight`, `PrepareAttempt`, `ValidateBid`, `Select`, `CreateRecoveryNoticeIntent`, `ResolveSelectedResponsibility` (including `VerifyReveal`), `VerifyDecisionRecoveryEvidence`, `FinalizeConsensusResult`, `SealResult` → single result; §2,§3.1. |
| State Transition | §2.6 Common Height Conversion; §2.3 Three Types of Decisions; §2.7 Seal After Time Assignment; §2.9 The Current Round Recovery and Notification/Adjudication/Result Intention are mutually exclusive with Selection. |
| Failure semantics | No Bid secure retry; NO_REVEAL only Jail; Slash only for objective INVALID_PAYLOAD; restore the same responsibility window when §2.9 is met, reject unsafe progression due to missing evidence/conflicts. |
| Dependencies | M01/M03/M04/M05/M07/M09; source and pre-execution successful before signing the bid. |
| Acceptance | T03/T07/T08/T11; V01–V09, V53–V59; G-B/C/D/E. |
| Pending freeze | Time precision, deadline, budget, historical role authentication, RecoveryNotice Schema/independent domain/frozen parameters, and normal rotation signature security. |

#### M03 NORMAL - Joint Execution

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | Run the real EL/CL phase eight based on historical forks; no state authority outside of candidates is generated. |
| Authoritative Status | Isolate workCL/workEL, execution, and system results; only effective during Commit. |
| API | `PreExecuteNormal(parentCL, parentEL, open, candidateInput)` → `CandidateTransition`; `VerifyReveal` replay. |
| State Transition | §3.12.3: Freeze → BeginBlock/tx → Parent FIFO → Export → Economic/Maturity → Consumption → Actual Deduction Synchronization → Source/Candidate Root. |
| Failure semantics | For standard transaction failures, the receipt method is used; for REJECTED transactions, the source transaction is not rolled back; the distinction between illegal agreements and non-verifiable local environments must be clear. |
| Dependencies | M01/M04/M05/M06/M07; M09 joint submission; standard execution rules are activated. |
| Acceptance | T04/T09; V03, V30, V33–V39, V52, V58, V75; G-A/B/C/E. |
| Pending freeze | geth/Fork insertion point, system selector, independent Gas, full diff. |

#### M04 Local Roles and Permissions

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | Freeze the native identity/configuration of H in the authenticated parent state; maintain an independent EL DA / Executor Registry and direct business authorization. |
| Authoritative Status | CL ValidatorConfig, SequencerIdentity/Nomination, Economic Eligibility and NativeParameters; EL L2DARegistry, L2ExecutorRegistry, and various business contract Owners; L1Settlement – two independent authorization sets for operations. |
| API | `ResolveHeightContext(parent,H)`, native request consumption; DA Registry `owner/pendingOwner`, Executor Registry `owner/pendingOwner/executor`: Entry points for each contract’s inspected Owner. |
| State Transition | §5: Hub enqueues authentication, CL processes in sequence and writes subsequent configurations; EL enables immediate effect for regular calls, two-phase ownership transfer, and single-entry snapshotting. |
| Failure semantics | Operation denied due to lack of valid identity/qualification; native H does not grant self-authorization, old nominations and irreversible withdrawal revivals are denied; actual EVM rollback; true signature conflict triggers SAFETY_HALT. |
| Dependencies | M01/M05, Hub Acceptance Channel, M03 Real EVM; L2DARegistry is the core dependency of DA Vault; Bridge is not enabled during Executor initialization; For Prover management, see §5.3.4. |
| Acceptance | T03/T05/T06/T08/T09/T18D; V13/V15/V42/V56/V59/V71/V74/V75; G-A/B/E. |
| Pending freeze | Native identity/PoP/configuration and historical reward keys, nomination sequence numbers, Registry ABI/layout and deployment identity, evidence of normal rotation and bounded eligibility conversion. |

#### M05 Consensus Funds and Requests

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | Manage real Bond/Reward/Bid, deposits, maturity, joint payments, and pending fines; no bridge custody or operating funds. |
| Authoritative Status | CL Gwei rights, Heap/FIFO, current native configuration, historical beneficiary ledger, accounting accumulation; Hub/Escrow EL sources and refunds. |
| API | `DeriveEconomicEligibility`, `ApplyHeightTransition`, `ConsumeHubPrefix`, `PayParentFIFO`, `SyncDepositResults`. |
| State Transition | §4, §3.12: Qualification derived first; actual deductions, credit, payments, status, and sequence are all converted together; subsequent payments for new members in this section. |
| Failure semantics | Insufficient business conditions: REJECTED; disorderly sequencing, repetition, and mismatched actual deductions render the agreement invalid; lack of status does not bear responsibility. |
| Dependencies | M01/M03/M04; Parent state, frozen T_exec, actual system response. |
| Acceptance | T05/T06/T09; V09–V12, V35, V37–V39, V56, V70–V71, V74; G-A/B/C/E. |
| Pending freeze | Request for ABI/Schema, capacity, data bit width, Heap/FIFO/Witness resources. |

#### M06 DA Billing and Operational Funds

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | Independent DA measurement/pricing/actual payments; DA manages two operational Vaults, both querying L2DARegistry.owner(), without merging funds. |
| Authoritative Status | CL L1Anchor and native parameters; EL L2DARegistry and the real Wei balance of the two independent Vaults. |
| API | §3.11 `DeriveDAPrice/MeterDA/ValidateAndChargeFees`; `withdraw`, `availableBalance`. |
| State Transition | The fee field of the parent L1Anchor is calculated based on this H parameter; for regular transaction users, DA fees are actually deducted before code execution; withdrawals are made by the current Owner for regular transactions; the fee is not equal to the ETH bridge debt. |
| Failure semantics | DA is still charged for standard failures; no payment is made for invalid candidates; no withdrawal is processed for unauthorized/transfer failures; when INHERIT is used, the fees are recalculated based on the fee field of the parent L1Anchor. |
| Dependencies | M03/M04/M05/M07; M→E Payment is processed via the M08a source transaction. |
| Acceptance | T09D/T18D/T20 (M→E Vault; additionally T18); V28–V34, V40–V43; G-A/D/E/G. |
| Pending freeze | Q, metering, parameter limits, balance vs. RPC difference, direct Registry authentication vs. Vault ABI. |

#### M07 L1 Source and Mirror

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | Authentication unique L1Anchor, historical successor, and cost fields; maintain a general EL L1Origin, without source verification per message. |
| Authoritative Status | CL L1Anchor; EL L1Origin single-ring projection. |
| API | `VerifyL1PublicationPlan`, `VerifyL1AnchorUpdate`, `ProjectL1Origin`, `ApplyParentL1OriginIfChanged`; §1.6.7. |
| State Transition | §1.6, §3.13: Published by this H NORMAL; the next actual NORMAL shall use the parent projection; consensus-specific blocks are inherited. |
| Failure semantics | Legal INHERIT is permitted in the absence of new certification materials; the signed UPDATE Anchor is not replaced by actual specification inputs; final conflicts in true history are halted. |
| Dependencies | M01/M08b External Real Historical Authority; M03 System Calls. |
| Acceptance | T09/T10/T17F; V19–V20/V40–V44/V50–V52/V57/V76; G-D/E. |
| Pending freeze | History: Finality/Subsequent/Fork, Trusted Starting Point, K_origin, Projection ABI/Gas. |

#### M08a Two-Way Bridge and Assets

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | Source: actual lock capital/charges, IMT; Target: Solidity verification source, consumption, Caller, assets, refunds, charges; does not affect the progress of CL messages. |
| Authoritative Status | Both sides' Outbox/root, permanent outcome/consumed, RefundEntitlement, Escrow/Reserve, L2FeeLedger, L2ExecutorRegistry, L2DARegistry, and source rate plans on both sides as well as the bridge operation Vault. |
| API | `send`, `verifyRootIdentity/verifyRange`, `executeMessage(s)`, `claimETH`, `refund` ,Direction Activation and Decommissioning (Role Name); §6. |
| State Transition | §6: Full batch verification source-based services, with individual true results linked to consumption/revenue atoms; permanent decommissioning in two stages is mutually exclusive from ordinary refunds. |
| Failure semantics | No consumption during the wait period; real Generic CALL failure results in charging; protocol error rollback; source fees are separate from the principal. |
| Dependencies | M04/M06/M07/M08b; L1 Independent Accepted-finalized verification, historical profile, and actual asset reserves. |
| Acceptance | T17/T18/T19/T19G/T17F; V21–V23, V45–V48/V50–V52, V60–V61, V77–V79; G-A/B/D/E/F/G. |
| Pending freeze | Actual deployment/ABI/historical proof, RootIdentity cache, Gas envelope, bidirectional preparation, fixed issuance and funding audit. |

#### M08b DA/ZK/Settlement Integration

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | Independent Go DA Tool, Rust Stateless full proof, real recoverable continuous H, L1 Accepted, and specific finality certification; the internal algorithm is defined by DA/ZK V2.0.13; frozen Batch delivery, independent acquisition, prover acceptance, and conditional parent anchor follow DA/ZK §7.3/§9.4. |
| Authoritative Status | L1Settlement is immutable. Publication/Accepted; History Registry is an authenticated checkpoint; Independent Accepted Finality Verifier; No authoritative data in the local cache. |
| API | §7.7 `PublishDA/ResolveDAInputs/RequestStateProof/AcceptRange/VerifyHistoricalL1Source`; `GetPreparedBatch/GetBlob/ResolvePreparedBatchInputs/AdmitBatch/AuthenticateParentAnchor/CheckSubmissionReadiness`. |
| State Transition | §7: Complete single batch continuous parent-child StateAnchor; For the same L1Settlement, authorizedDAPublishers and authorizedProvers are checked separately. The real Blob KZG/Replay/complete aggregation Proof is bound and atomically accepted; finally, independent authentication is implemented. |
| Failure semantics | If there is no valid publication, complete aggregation proof (including required historical authority) or approved profile, the Accepted is rejected. Without a specific Accepted finalization proof, only payments and activations that depend on its finality will be blocked. |
| Dependencies | M01–M07, M09; Bridge expansion coverage M08a: conversion is enabled; historical certification based on the native authority of Ethereum. |
| Acceptance | T14/T15/T16/T17F; V16–V20, V25, V27, V58, V72, V73/V78/V81; G-D/E/G (bridge: G-F). |
| Pending freeze | Record/Segment/Manifest/Blob Precise Machine Profile, KZG transcript/verified proof and Verifier, Ethereum historical authentication, maximum resources/cost. |

#### M08c Executor Independent Service and Proof Data

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | E→M: Automatic execution; M→E: Active indexing, preparation, and publication of permanent proof materials. The client can execute or authorize the submission on demand; Refund eligibility indexing and on-demand Proof/Claim features with unsigned assistance. |
| Authoritative Status | No new protocol authorities are added; an independent derived index for Pebble v2 along with durable transactions/publishing journals; the actual on-chain RootIdentity, final state, permissions, assets, and paid bits remain determined by M08a/M08b. |
| API | Authentication history reading, `BuildProof/BuildRangeProof`, `ResolveRootEvidence`, `BuildExecutionTransactions`, `BuildRefundProof`, dual-link TxManager; for details, refer to the [Executor specification](../executor/README.md). |
| State Transition | Incremental IMT/ stabilization layer: 0/8/16/24. CommonHead is built in advance; Tile/RootRef cannot be changed after Accepted-finalized. E→M non-blocking scheduling, real ordinary transactions, and message-by-message reconciliation are supported; M→E is not executed automatically. |
| Failure semantics | No data available / No budget / Rights revoked / Network latency and error proofing rejection / Real conflict safety shutdown; No stalemate / Refund / Consensus penalty, service interruption does not disrupt legitimate NORMAL operation. |
| Dependencies | M07/M08a/M08b/M09; real historical MPT, DA/ZK Accepted Finality outputs, common Head, regular transactions and historical originals; does not participate in consensus generation. |
| Acceptance | T25; EX01–EX16 and corresponding V/DZ/P2P use cases; G-F/G-G depending on direction and activation range, core flip-flop does not rely on this module. |
| Pending freeze | TileProfile/data paths, node and proof APIs, resources and budgets, real-world adaptation of the two signer types, Journal/object storage recovery, auditing. |

#### M09 Node Persistence, Network, and RPC

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | Maintain the security of the signer, joint installation, recovery, archive, transmission, and querying; no re-evaluation of historical responsibilities. |
| Authoritative Status | Durable signer: independent records, current RecoveryRound/Notice intentions, CL/EL dual Pebble instances, CommitID; derived indices such as FinalityTracker are non-consensus. |
| API | `PersistIntent`, `Recover`, `CommitSignedResult`, `PublishCommonHead` ;P2P follows the specification in §8.4 and independent special specifications to generate the preimage; RPC checks the actual status and settlement progress. |
| State Transition | §8: First obtain the preimage, then sign; after achieving consistency in both domains, publish the Head; restore the original value. |
| Failure semantics | Signing is indefinite; semi-installed idempotent operations yield the same result or maintain the original Head; RPC does not create state. |
| Dependencies | M01/M02/M03/M07/M08b; Locked DB and full preimage. |
| Acceptance | T08/T12/T13/T20/T21/T23; V24, V27, V34, V54–V59, V72, V80; G-C/G-G. |
| Pending freeze | WAL/fsync/CommitID protocol, Snapshot/GC, separate Wire Profile and RPC bytes; network implementation details are provided in the P2P-specific specifications. |

#### M10 Genesis, Deployment, and Old State Migration

| Dimensions | Implement the contract |
| --- | --- |
| Responsibilities | Create independent new Genesis, protected contracts, and real addresses; in legacy, only State migration is available, while the old bridge is handled separately. |
| Authoritative Status | Two Genesis Roots, Manifest, target account, and real consensus funds; old history is only archived offline. |
| API | `BuildGenesis/VerifyGenesis`; legacy `l2state`, source/target dual roots, `LegacyStateDispositionRef`. |
| State Transition | §1.7, §5.5, §11: First deploy/freeze the target State, then start verification in read-only mode; bootstrap-first, bidirectional reception preparation, and independent asset access control. |
| Failure semantics | Error root, address conflict, non-uniform funds, high-risk signature – rejection of switch operation; no additional writing during the initial startup. |
| Dependencies | All use the Profile/Funding and Deployment Proof; legacy L01–L06; fresh does not rely on the old chain. |
| Acceptance | T02/T04/T12/T24; V15, V26, V60, V68–V72, V78/V79; legacy V62–V67/G-H, other cases apply G-A–G-G. |
| Pending freeze | Actual Manifest, non-zero Genesis Geth adaptation, migration tools, and deployment evidence. |

---
## 1. System Architecture and Trust Model

### 1.1 Participants and Authority Boundaries

| Main body | Actual Responsible Party | Power not possessed |
| --- | --- | --- |
| Active Validator | Frozen Height/Attempt, Public L1 Publication Plan, Validate Timely Bids, Select Highest Price, Publish Winning SignedBid, Verify Reveal, Sign Unique Result and Commit | No proxy construction, NORMAL or fictional balances or bonds, signature replacement instead of replay, subjective Slash |
| Sequencer | Independently verify the public launch plan and local Ethereum specification chain, select regular transactions and coinbase, pre-execute, sign Bid, Reveal | Does not assume E→M message scheduling/Go IMT/fee sharing; cannot be modified for signed inputs |
| DA (L2 Operations Management) | L2DARegistry Current Owner manages two independent Vaults: DA and M→E; data publishing follows operational schedules | Do not receive Executor ETH claims, automatically obtain L1 permissions, misappropriate capital, or bypass full verification solely as a DA. |
| Active Executor (L2) | Authorize Operator to execute E→M; the ETH fees from the first legal final state are recorded in a unified ledger, and the registry Owner receives historical earnings | Do not claim ownership, mint arbitrarily, enforce others' creditor rights, use two operating Vaults solely as Executor, or grant L1 permissions to oneself. |
| Executor Service (Under Chain) | Automatic E→M, M→E execution based on demand, along with public Proof data and two-way refund support; independent working accounts and budgets | No new on-chain permissions, consensus status, or final authority; does not possess Owner/governing signature capabilities, cannot replace Solidity verification, or force inclusion |
| L1 DA Publisher / Authorized Prover | Publish via `publishBatch` or `publishDA`, and submit proofs via `acceptRange`, each under its corresponding L1 authorization set. The complete proof is accepted with atomic verification of acceptRange; the same DA operator can possess both rights. | Due to L1 work permission management, L2 roles or L2 operations Vault usage |
| Prover | Responsible for proving the calculations; does not participate in the economic incentives within the consensus, managed by governance capabilities | Proof validity is constrained by established verification rules; formal submission requires additional verification permissions |
| Proof Generator / Proof Worker | Any entity can independently construct or verify proofs. | It does not grant on-chain operations rights or alter the verification process/VK/Profile due to the generation of the proof. |
| Full/Archive Node | Independent verification replay, historical archiving, conflict detection, and provision of Witness | Local IO issues or lack of data do not constitute evidence of Sequencer violations |
| Ethereum Settlement | Authentication continuous H, complete DA/ZK, historical Verifier; executes L1 local submission permission check; the final status of specific Accepted is determined by an independent protected verification interface authentication | Do not accept gaps, duplicate ranges, self-reported roots, incomplete proofs, or administrator substitution proofs. |
| Business Contract Owner | Perform local management operations as permitted; Hub Owner can only submit restricted native management requests, Executor Registry Owner only manages execution address authorization and service fee collection, and DA Owner only manages DA permissions and the two operation pools according to the definition. | It does not automatically own the historical returns of other contracts or entities, protocol upgrades, or any funding permissions. |
| Sequencer Entity Owner / Native Revenue Beneficiary | Separate entities: Key/Future benefit addresses/Principal and the individual's historical original returns | Without mutual recognition, there is no way the work key, Coinbase, or any permission can alter the historical debt. |
| Optional Local Pauser | Only pause the corresponding normal sending or delivery. | Do not restore, do not synchronize across chains, do not possess CL, no upgrade or funding permissions |

The receipt of decisions by a single Validator, and T_open/T_cons, rely on its formal scheduling. Other nodes cannot generally prove that there is no receipt of data, nor can they rule out the possibility that the Validator hides illegal Payloads and claims NO_REVEAL; this is the trust boundary of the single Validator scheduling model. The permitted Sequencer bidding does not guarantee that any ordinary transaction (including Executor/DA management, governance, and refunds) is included within the deadline. The activity of the bridge message service does not enter the NORMAL legitimacy predicate; a complete proof still validates all genuine transactions that have been included. If a single Validator becomes permanently offline with no valid key-recovery path, it may stop permanently; both operation authorization sets in L1 are invalidated, blocking formal release and settlement, but not legitimate L2 production; L2 Executor can undergo normal local governance rotation. The complete proof does not provide automatic fork selection, forced inclusion, or the ability to withdraw assets from permanently stopped chains.

**Cross-role authentication principles.** The historical public keys, permissions, and economic qualifications of Validators/Sequencers derive from the authenticated parent CL state (§2.5–2.6, §5.2); signatures fix the actual native inputs and result commitments, but they cannot replace a complete STF or verify the absence of double-signing/hidden quotes/real unreceived items. The DA Tool constructs Batches only from fully verified sources with joint Commit evidence; the identity of DA Submitters, L1 publishing rights, Batch Hashes, or official Publications do not confer status authority. Provers independently verify frozen Batches, genuine carriers, and Replay attacks, as well as parent anchors, historical signatures/roles, CL/EL Witnesses, and complete STF/History proofs; they do not trust self-claims from DAs, nodes, Hosts, or Provers. Genesis and independently authenticated Ethereum/Settlement states form the basis of trust; unsettled subsequent anchors must be continuously authenticated or used only as condition proofs with clear dependencies (§7.2.5, DA/ZK §9.4). Formal on-chain permissions remain independently checked by their respective collections. No additional batch co-signing, DA Committee, shared keys/databases, or new Registries are required; physical installation, signature uniqueness, and actual receipt are still handled according to the operational responsibilities in §2/§8, not proven by ZK claims.

### 1.2 Consensus Height, SlotNumber, and Independent Execution Height

| Coordinates | Rules |
| --- | --- |
| H / ConsensusHeight | Genesis is 0; NORMAL, NO_REVEAL, and INVALID_PAYLOAD all equal +1 |
| S / SlotNumber / SlotNum | Constantly equal to H; not a wall clock Slot |
| E / ExecutionHeight | Genesis is denoted as G; only NORMAL +1 is available. |
| Attempt | Durable allocation within the same unsubmitted H, not reused or rewound; no change in height |
| RecoveryRound | Delivery window cycle for the same H/Selection; the original window is 0. §2.9 specifies that the recovery window increases monotonically without advancing H/S/E or creating new Attempts |

```text
H = parent.H + 1
S = H
E = parent.E + (result == NORMAL ? 1 : 0)
ConsensusParentID = parent.BlockID
LatestExecutionAnchor = NORMAL ? newExecutionAnchor : parent.LatestExecutionAnchor
```

EVM Mapping: NUMBER=E; SLOTNUM=H; TIMESTAMP=T_exec; ParentHash=Last actual EVM block Hash; ParentBeaconRoot=Previous actual consensus BlockID (not L1 Beacon Root or the old consensus ID corresponding to the previous EVM); PREVRANDAO=32-byte value randomly generated by the candidate Sequencer and fixed before pre-execution; COINBASE=Address specified by the candidate Sequencer for signing the execution commitment. This is the value after the standard operation consumption mapping.

**PREVRANDAO candidate input.** The opcode and Header field encoding for EIP-4399 are inherited from the actual Execution Profile; prevRandao and the historical name mixHash refer to the same Header field. The value for NORMAL is randomly generated by the Sequencer and is a candidate specification input. It does not belong to the public Open/BuildContext of the Validator, and does not introduce an independent RANDAO state machine:

```text
ExecutionGenesis.prevRandao = bytes32(0)
CandidateInput.prevRandao = sequencerChosenBytes32
NORMAL.ExecutionHeader.prevRandao = CandidateInput.prevRandao
```

When executing Genesis, a zero value is used regardless of whether E=0 or E=G>0 in legacy mode, without referencing the BlockID of the new Consensus Genesis, the currently executed Hash, or the mixHash of the old chain. NORMAL does not derive this value from the parent consensus ID, L1Anchor, or other parent states; the protocol does not verify its randomness, generation method, uniqueness, or relationship to parent states, and any bytes32 that conforms to the standard field format (including zero values, duplicate values, or values exactly equal to the parent BlockID) is not considered invalid, nor is proof of randomness required.

The Sequencer retains the original value before the candidate is finalized for the complete pre-execution. Current candidate input commitments, ExecutionBlockHash, and SignedBid bind this value, without adding any independent signature field. Different candidates or different Attempts under the same H and Open can use different values. For already signed candidates, Reveal, independent replay, recovery, Header, and EVM PREVRANDAO returns must use the original value of that candidate, and cannot be re-sampled or retroactively replaced. The complete State Proof only verifies the consistency between the original input, actual execution, and commitments, without adding random sources or quality predicates. The Replay DA must be able to restore the original 32 bytes. This field does not provide protocol-level randomness or anti-manipulation guarantees.

| Time | Freezing Timing | Unique Use Boundary |
| --- | --- | --- |
| T_open | When Open is signed, read the healthy local clock | Jail access, Attempt context, and T_exec scope |
| T_exec | Open: integers in seconds; Bid: before | EVM and all business activities that affect execution hash; principal acceptance/maturity |
| T_cons | Seal the result after it is prepared and meets the scheduling criteria; the seal intention remains unchanged. | PBTS, Strict Monotonicity, NO_REVEAL Jail |
| Local observation/Commit time | Local record | Operation and Recovery Fence; not a specification historical time |

```text
parent.T_cons <= T_open
max(lastExecution.T_exec + 1, floor_seconds(T_open)) <= T_exec
T_exec <= floor_seconds(T_open + MaxPrebuildLead)
T_cons > parent.T_cons
T_open <= T_cons
NORMAL: T_exec <= floor_seconds(T_cons)
```

The integer conversion, Duration units, and ranges are constrained by the historical Profile, with no implicit truncation or overflow. If there is no valid T_exec, waiting is required before signing a new Open. Legacy recovery allows freezing of T_exec based on the actual time elapsed, without altering the original input. `TargetBlockInterval=P` refers to the local positive Duration of 2 seconds, while `PreferredCheckpointIntervalSlots=N` refers to the local publishing preference and is not an effective interval for historical blocks; see §2.7 for details. Non-zero G values and old historical breakpoints are covered in §11.

### 1.3 Authoritative State Domain

| Domain | Standard Status | Update Conditions |
| --- | --- | --- |
| CL | ValidatorConfig, Sequencer native identity/nomination/licensing, current native parameters, Bond/historical Reward/Bid, Jail/Slash/Exit, Treasury pending, Heap/FIFO, cumulative, unique L1Anchor, L2 Outbox checkpoint | All three types of decisions allow for conversion; the only one is ConsensusStateRoot |
| EL | Account, Code, Storage, Real Balance, RequestHub, L1Origin, L2DARegistry, L2ExecutorRegistry, Contract Owners/Applicable Suspension, Source Bridge Fees, Bridge, Permanent Consumption, Caller, RefundEntitlement, FeeLedger, Two Vaults, Outbox | Only NORMAL; standard EVM StateRoot |
| Source Tree | The respective currentEpochRoot/globalCount, sealedEpochRoots, and Epoch at the end of shutting down the instance on both ends | True atomic Append of the source transaction; CL only authenticates the L2 outbound checkpoint |
| L1 Authority | Ethereum Specification: Finality, Historical Header/State, Settlement, L1 Local Operation Authorization Set, Real Escrow | Independent historical evidence shows that this is not a RPC/signature self-report; the operation authorization set is checked by the L1 call entry point. |

CL No E→M: Per queue or independent ProtocolStateRoot; EVM L1Origin is a unique universal source image, not a second-level authenticity authority. Special blocks for consensus inherit the most recent execution anchor, L1Anchor, and authenticated L2 Outbox checkpoint; the interface is not enabled or has not been output for the first time, so it is explicitly not applicable/invalid.

#### 1.3.1 Native SSZ, Single-Root Binary SMT, and Versioned KeySpace (Implementation Baseline)

The native objects (Open/Bid/Selection/Header/Body, etc.) utilize versioned SSZ Canonical Bytes and object Merkle Roots. The standard `hash_tree_root(object)` employs SHA-256 Merkleization, rather than a flat hash for `serialize(object)`, whether using SHA-256 or Keccak-256. The Consensus State is a fixed 256-depth Keccak-256 Binary SMT; the Namespace is not the root of a subtree. Each Value is a versioned SSZ Typed Value divided by independent update boundaries, with ValueRoot using the standard SHA-256 SSZ object root. For SMT, Key/Leaf/Node/Empty all utilize Keccak-256; no leaves are created per field, and the entire high-frequency Sequencer state is not packed into a single leaf. The native object root, SMT, standard Ethereum MPT, and bridge Keccak IMT are strictly isolated.

| Namespace (Logical) | KeyIdentity | Value / Purpose |
| --- | --- | --- |
| ProtocolMeta / Accounting | Fixed key or cumulative item | Protocol metadata and verifiable incremental accounting |
| ValidatorConfig | Fixed Key | Only OperatorKey, RewardBeneficiary |
| SequencerIdentity / SequencerPendingOwner / Bond / Discipline | SequencerIndex | Owner, Key, Beneficiary, Permission, Creation and Acceptance H; Pending Acceptance Owner and Nomination Request Number; Principal, EverBondQualified and Discipline Updates |
| SequencerRewardClaimable | (SequencerIndex, earningBeneficiary) | Total Earnings Not Paid Out and Reserves |
| ValidatorBidClaimable | earningBeneficiary | Total Earnings Not Paid Out and Reserves |
| WithdrawalRecord | Request Identity | Payment type, true claim key (principal entity or historical benefit status), amount, frozen recipient, accepted H/serial/date, applicable matureAt, queue position and status |
| MaturityHeapMeta / MaturityHeapNode | Fixed Key / Stack Position | Maturing principal amounts are sorted by (matureAt, acceptanceSequence) |
| PaymentQueueMeta / PaymentQueueItem | Fixed key / Queue index | Head/Tail, Withdrawal Index, Payment Entry |
| NativeParameters | Atomic Configuration Group | Current complete native configuration; the last valid value accepted in order becomes the parent configuration for the next H. |
| NativeIdentityMeta / HubConsumption | Fixed Key / Request Identity | Standardized SequencerIndex allocation (0 retained), consumed sequence numbers, and specification acceptance results (based on recovery and duplicate prevention requirements) |
| L1Anchor / L2OutboxCheckpoint | Individual Fixed Keys | Unique verified L1 Anchor and independent L2 outbound current root/count |

`NetworkInstanceID` It is determined in advance by the Key and Genesis Root, without referencing the final Genesis BlockID/Root/signature. TheNamespace is never reused, and KeyIdentity adopts the specification SSZ; the precise DST, type ID, and field width remain pending confirmation. For the development codes and proof byte order of both types of revenue records, refer to the [Revenue State Machine Specification](../../../spec/state/rewards.json) and the [Cross-Language Acceptance Criteria](../../plans/m1.md#revenue-state-tree-and-independent-proofs).

For the order of the Namespace, key bytes, and SSZ fields in the current fresh-genesis development Profile, refer to the [Key Space Specification](../../../spec/state/keyspace.json). When a withdrawal is recorded, H and T_exec of the NORMAL are frozen during processing; when enqueued, E and the absolute FIFO position are frozen. The payment retains the processing and enqueue facts, and the delay in freezing the principal amount is calculated by subtracting the processing time from the matureAt.

L2OutboxCheckpoint uses a fixed empty key, type 21, and Schema 1. This leaf is absent before activation; the first enabled NORMAL and subsequent NORMAL entries are written into SourceDomain from real EndBlock requests, along with the current root and global counts. CL-only follows the parent tree. The Accepted snapshot reconstructs this leaf using the same authenticated checkpoint and verifies the CL root. [Native Checkpoint Vector](../../../spec/testvectors/outbox-state.json)

```text
StateKey = Keccak256(DST_STATE_KEY || NetworkInstanceID || Namespace || SSZ.serialize(KeyIdentity))
ValueRoot = SSZ.hash_tree_root(TypedValue)  // standard SHA-256 Merkleization
LeafHash = Keccak256(DST_STATE_LEAF || StateKey || ValueTypeID || ValueSchemaVersion || ValueRoot)
NodeHash(left,right) = Keccak256(DST_STATE_NODE || left || right)
Empty[0] = Keccak256(DST_STATE_EMPTY || NetworkInstanceID)
Empty[i+1] = NodeHash(Empty[i], Empty[i])   // i=0..255
EmptyStateRoot = Empty[256]
```

- From root to leaf: MSB→LSB; from leaf to root: LSB→MSB. A zero business value does not imply non-existence; only by deleting the Key can it be restored to Empty. ValueTypeID/SchemaVersion must match the Namespace.
- Single-leaf Membership/Non-membership: Recalculate Key, starting from real leaves/Empty[0]; the bit i of the fixed 256-bit siblingBitmap indicates the presence of a non-default sibling at the i-th layer of the leaf; unmarked use Empty[i]. Explicit nodes increase layer by layer, with the number equal to the number of settings. Reject redundant default nodes, additional bytes, duplicate positions, and non-specification Values.
- Specification: The specification defines the order of key deduplication. The position and sequence of the Helper are determined by the Key set. A new Root is generated by verifying the old Root, performing real business operations, comparing old and new key values, and using shared nodes. For multiple operations with the same Key, the operations are settled in the order of business operations first, and then the trees are merged for writing. It is prohibited to determine the order of business operations based on Hash Key.
- Physical nodes can be shared/COW/compressed; the depth of the specification tree, root, and Proof cannot be changed. Heap/FIFO/native configuration/accumulation are all under the same SMT certification, and database secondary indexes do not determine validity.
- This H `HeightContextRef` and unsubmitted Attempt form a signing durable record; freezing or retrying does not alter the parent Root. All three result types require authentication of the current subsequent Root; independent Go/Rust proofing requires reverification. Version changes must be authenticated for forward state migration.

### 1.4 Asset Security and Final State

The native supply is determined by the trusted Genesis/migration initial state and legitimate certified supply changes; Consensus Custody Gwei and EVM Wei are jointly conserved (§4.1). Bridge reserves, representation assets, and operational funds are accounted for separately. Bridge capital cannot be used for bonds.

| Status | Meaning |
| --- | --- |
| CONSENSUS_DECIDED | Consensus results have been verified (local signatures and installations are still separate). |
| EVM_EXECUTED | Realistic NORMAL EVM Execution |
| Safe | The highest specific L1Settlement Accepted record proved under the common Ethereum Safe state root and matched to locally installed CL/EL history. The authenticated finalized endpoint is the lower bound for the effective RPC `safe` tag. |
| L1_ACCEPTED | Accepted Settlement Range |
| L1_FINALIZED | Specified Accepted has been Ethereum Finalized |

The pure consensus Range can promote the finalization of H while E remains unchanged. Soft confirmation cannot unlock L1 actual assets; the ETH fee Claim/Mint and the withdrawals from the two operating Vaults in L2 do not wait for the source block Accepted-finalized. Unfinalized L1 observations can be reorganized, and finalized paid rights cannot be re-established. Consensus decisions, execution, and the three external settlement states are reported by individual nodes; those that do not participate in the consensus state or payment authorization still verify the corresponding finalized records (§7.4.2).

### 1.5 Independent Genesis and Deployment Methods

`fresh-genesis` Does not read the old chain State; `legacy-migrate` Forms a separate new Genesis only through the conversion of the old State per §11. Both modes have independent NetworkInstanceID/Genesis Manifest, consensus H=0, real execution G, initial permissions, supply and state root. There is a unique Validator for the initial CL, an EL L2DARegistry with a non-zero DA Owner, and a unique Active Executor for the L2ExecutorRegistry. At least one Sequencer that meets the §5.2.1 bidding criteria under the initial native configuration and has a positive Bid amount (the actual Bid still follows the first Open check) is required. The RewardPool can be zero. The initial real L1Anchor, two independent operation authorization sets for L1, and local roles are initialized separately; the bridge is disabled. For core bootstrapping, bidirectional receiving preparation and sending, see §5.5; a separate case for old bridge liquidation is included.

### 1.6 L1 Synchronization and Unified Anchor and Business Consumption Boundaries

#### 1.6.1 Synchronization Module and Responsibilities within the Node

L1 Synchronizer uses the independently verified Ethereum CL/EL as a secure baseline. It continuously retrieves, verifies, caches, and recovers real Beacon/Execution Header, Finality, subsequent relationships, and historical forks. Node caching, ordinary RPC tags, or individual Light Client signings are not consensus authorities. Before a Validator signs a Open, it actually verifies the finalized source and freezes the Anchor identity and actual specification input of the public Plan. Before a Sequencer signs a Bid, it checks the same facts against the independently verified Ethereum specification chain. It does not sign when confirmation, disagreement, or non-compliance with the local lag strategy is not found; the lag strategy does not constitute an additional consensus rejection or Slash/Jail basis. Full Nodes and complete ZK must authenticate the same historical facts, and the auxiliary History Witness can regenerate them. The existing signing responsibility is not automatically revoked due to changes in the local view.

#### 1.6.2 Unique L1Anchor

```text
L1Anchor = (BeaconBlockRoot, BeaconSlot, ExecutionHash,
            ExecutionNumber, StateRoot, Timestamp, BaseFee,
            BlobBaseFee, ForkVersion)
```

Binds Ethereum network instances and historical authentication profiles. BlobBaseFee is derived from the same real historical Header and the corresponding Fork at that time. The complete Header, auxiliary History Witness for Finality/subsequent authentication, can be obtained from independent verified history and verifiable archives. There is no mandatory requirement for signing or Replay. The actual L1Anchor field is fixed according to the specification input. The trusted starting point, historical SSZ path, and actual associations with Beacon/Execution (including ePBS) are explicitly frozen. Settlement uses the Ethereum Finalized Beacon Checkpoint certified by the L1HistoryRegistry. CL only certifies the general historical Anchor; specific Ethereum contract accounts and Storage details are verified by the consumer.

In Fulu/Gloas development profile, `ForkVersion` refers to the CL fork in the slot where the finalized Beacon header is located. Gloas certifies that `signed_execution_payload_bid.message.parent_block_hash` is the actual execution header within this header block; costs are derived based on the time of this execution header and the EL fork. When a valid Beacon still points to the same execution block, its Beacon ancestor relationship is verified and the complete parent Anchor is retained. The response version determines the transmission container, and the historical SSZ path is determined by the slot of the proven header. The committee selects the period of the signature slot, and the signature domain selects the fork of the previous slot. Gloas can certify the Osaka execution block. [Evidence of development across forks](../../plans/m4.md#gloas-cross-fork-source-publication)

The development network is bound to the Ethereum consensus layer preset in a trusted source configuration. New networks support `mainnet` and `minimal`; existing archives without a preset are validated according to their original mainnet parameters. The epoch conversion, sync committee, and the full SSZ structure, as well as the historical window, are determined by the selected preset. When registering contract deployments, the number of slots per epoch and the Gloas-active epoch are fixed. The number of slots per epoch for mainnet and minimal is 32 and 8 respectively, with committee cycles being 256 and 8 epochs, and the number of committee members being 512 and 32 respectively. The historical window sizes are 8192 and 64 slots respectively. If the registration occurs at the window boundary, ring data will be extracted; otherwise, access to the historical summary will be granted through the end state of the window that includes the target. Both presets require at least two-thirds of the committee to participate. [Cross-Window Acceptance](../../plans/m0.md#l1-consensus-layer-preset)

#### 1.6.3 UPDATE / INHERIT and Release

```text
INHERIT: candidate == parent.L1Anchor
UPDATE: candidate.ExecutionNumber > parent.L1Anchor.ExecutionNumber
        && authentic finalized Beacon/Execution association
        && authentic historical Header/Fork/derived fee fields
        && canonical descendant of parent.L1Anchor
```

It is allowed to skip the intermediate L1 block, and any length of valid INHERIT and earlier but real finalized successors are permitted. Rejection is applied to rollback, different Hash values, forged fields, unfinalized or irrelevant history; real finality conflict triggers SAFETHHT. Only in the NORMAL phase, stage 8, a new Anchor is published; dedicated results for consensus inherit from parent values. All three determined results verify the referenced Open and its applicable public inputs. Errors in the public release plan provided by the Validator cannot serve as a basis for Slash on the Sequencer; liability must comply with §2.3/§7.5.

#### 1.6.4 Parent State Consumption and Block Activity

This H DA pricing uses the parent L1Anchor; the current NORMAL BeginBlock only applies the general projection of the parent Anchor based on changes, while the current candidate new Anchor follows the earliest actual NORMAL application (§3.13). E→M is determined by Solidity from the Outbox account/Storage and IMT members with an applied StateRoot authentication history; for the specific source of CL authentication, see §6.10. Source delays, bridge backlog, the invalidation of the two operation authorization sets of L1, or settlement delays do not individually block legitimate NORMAL. The initial Anchor must be authentically certified; it cannot be forged from the parent state or constructed from default values in local RPC.

#### 1.6.5 Signature Binding and Replaceable Historical Authentication Witness

Open, Bid, Selection, and result commitment precise L1Anchor identity/field, UPDATE/INHERIT, and all actual specification state transition inputs. Used for authentication; the auxiliary Finality/Header/subsequent History Witness does not enter the above signing commitment or mandatory Replay bytes, and can be re-generated or replaced via posteriori verification; no replacement is allowed for already signed Anchors, transaction calldata, or other specification inputs. Before Validator signs Open, and before Sequencer signs Bid, actual independent confirmation is required that the target source has been finalized; Full Node provides independent verification, and complete ZK authentication confirms that the already signed fact is truly finalized. Posteriori proof does not prove that the actual signing moment is finalized, the true UTC, or the latest history. The application can use the authenticated Timestamp to set its own validity conditions.

#### 1.6.6 Public Release Plan and Independent Operation Strategy

Each Open has a unique `L1PublicationPlan`: parent L1Anchor, INHERIT or UPDATE, candidate Anchor, and actual specification input. All Bids use the same Plan; the alternative auxiliary History Witness can be transmitted/verified independently, without being included in the Plan commitments. Protocol source authentication and EVM pre-execution can proceed simultaneously, and all steps must succeed before the Bid is signed. P/N, pre-fetching, latency tolerance, and monitoring are configured for local operations, without forming historical validity or mandatory message deadlines.

In the Fulu/Osaka development profile, the parent BlockID of Open and the parent Anchor for the root authentication of the root, `PublicationPlan`, are fixed candidate Anchors with the SSZ root (native Namespace 9). Both indicate INHERIT, and UPDATE only accepts authenticated forward steps. The signing intention stores the parent and candidate preimages, and the replacement proof can be saved according to the two anchors. The release of UPDATE and the submission of CommonHead are processed in the same batch; later authenticated candidates are still retained, and delayed observation is verified according to the relevant interval, with persistent downtime in case of authentication conflicts. The penalty block inherits from Anchor. EL only consumes the already released parent state, with a single SYSTEM projection during changes and zero calls during inheritance. [Development Repeat Run](../../plans/m4.md#fulu-source-publication-and-parent-projection)


In the development runtime, each signing process owns a rolling L1 history namespace in its open CL Pebble database. On an empty namespace the collector authenticates the latest finalized endpoint observed through the configured Ethereum Authority and confirms that exact endpoint with the independent reference pair. When the reference is still catching up, the collector keeps retrying the same endpoint. It commits a new cursor only after independent confirmation. On restart it resumes the durable cursor. The collector advances independently of the installed Metis parent, and a separate worker obtains or assembles the exact Beacon and execution interval from that parent for each UPDATE candidate. A rolling checkpoint supplies collection continuity and never grants permission to publish an Anchor.

The Validator orders candidates with complete, bounded interval evidence by Beacon slot. A candidate matures once the configured `L1AnchorMaturity` has elapsed since its first local verified write. The delay defaults to 60 seconds and is local to the Validator. A single mature candidate can be selected. If several candidates exist, the newest is excluded and the remaining mature candidate with the highest slot is selected. The Validator confirms the chosen fact against its reference before signing. V57 and V76 continue to govern historical validation and replay. The [Core relay witness request](../network/auction.md#core-relay-l1-history-witness) can provide the exact fact to a Sequencer with an independent local view.

The rolling retention window is 14 days by default and may be configured or disabled. Age starts at the first verified write. Installed replay proofs and proofs needed for signing recovery remain available through the durable record and pin lifecycles. A delayed authenticated sample below a previously pruned floor requires verified covering history before the collector advances. A successful repair remembers the authenticated observation, so a reference that repeats the same point does not recreate the pause. Comparison also uses any covering installed Replay evidence, including for samples before the initial collection checkpoint or ahead of a lagging rolling cursor. Each ancestry request has its own deadline. A verified conflict gates all new consensus signing, including Selection and Result within an already-open auction.

#### 1.6.7 Source Module API and Failure Categories

| API | Input → Output | State writing |
| --- | --- | --- |
| `VerifyL1PublicationPlan(parentAnchor, plan, historyEvidence)` | Parent L1Anchor, Frozen Plan, Historical Profile, History Witness for Authentication of the Same Fact, or Independent Verification History → `VerifiedPublicationPlan` (Verified UPDATE or INHERIT) or rejection reasons | None; only verified results are available for the NORMAL phase 8 release |
| `VerifyL1AnchorUpdate(parentAnchor, candidate, evidence)` | Parent L1Anchor, candidate, certified Ethereum finality/Header/Fork/subsequent evidence → `VerifiedL1Anchor` or rejection (only UPDATE, no INHERIT processing) | No |
| `ProjectL1Origin` | Verified Anchor → General EL Record | No |
| `ApplyParentL1OriginIfChanged` | Parent Anchor projection, authentication uses the current EL image → one setter or zero calls; outputs a real image | Only NORMAL BeginBlock isolation for EL |
| Decision Conditions | Allowed Processing | Forbidden Handling |
| --- | --- | --- |
| The true finalized successor, a complete and legitimate preimage | Freeze UPDATE, Legal NORMAL release | Use new candidates for the same block EL |
| No new certification materials | Before signing the Open, select INHERIT; the parent cost is calculated based on the H parameter. | Forged new anchor, zero price, signed UPDATE for anchor replacement |
| The independent local view cannot confirm or there is disagreement. | Do not participate before bidding; those who have bid shall be reinstated in accordance with §2. | New Consensus Veto or Automatic Slash/Jail |
| Updated auxiliary witness not found for signing | Obtain or rebuild valid material for an authenticated and signed Anchor; wait or stop safely when verification is not possible | Replace Anchor, actual specification input, alternative winner, or penalize for missing documentation |
| True finality/signing conflict or pre-submission identity conflict | SAFETY_HALT, maintain original responsibility | Automatically select branch, overwrite original history |
| Public release plan error | Reject corresponding Open/results | Due to input errors in Validator, the Sequencer has been penalized. |
| The selected candidate has objectively illegal factors that can be attributed to them | Verify illegal predicates according to §2.3/§7.5 | Treat local IO/ synchronization delay/verification timeout as objectively invalid |

If the Attempt option is selected, the re-planning must meet the §2.8 safety shutdown criteria; the Selection option does not allow re-bidding due to ordinary synchronization issues.

### 1.7 L1/L2 System Contract List, Responsibilities Address Partition, and Deployment Upgrade Baseline

The address table is listed according to **physical deployment responsibilities**. The logical contract names do not correspond to independent deployments. For L1 regular deployments, the addresses are based on the historical Manifest/code, without the `0x42` reserved area. For L2 candidate Predeploy, the `0x4200000000000000000000000000000000000000` address namespace, the last four hexadecimal digits for partitioning, are used for address verification. Code/Nonce/Storage and protocol activation authentication are not based on prefixes or privileges. The only frozen specific L2 Predeploy asset address is L2ETH=`0x420000000000000000000000000000000000000A`. Other suffixes are only candidates.

#### 1.7.1 Physical Deployment and Identity

Address type: PREDEPLOY (Genesis/Protocol activation), DEPLOYED (deployment on a specified chain), CREATE2 (derivation from Factory/Salt/InitCode), DYNAMIC (derived from the source identity), EXTERNAL (external assets), NATIVE (client capabilities). All activated identities are bound to chain domains, addresses, historical implementations, and effective boundaries.

#### 1.7.2 Ethereum L1 Physical Deployment Units

| Ethereum L1 Physical Unit (V1) | Included logical responsibilities | Physical Boundary / Requirements for Activation |
| --- | --- | --- |
| `L1Settlement` | Manifest registration and Blob publication via `publishBatch` and `publishDA`, complete Batch verification and continuous acceptance via `acceptRange` | **Same physical contract**; minimum immutable Batch/Publication registration, unique Accepted Cursor/history record; check separately authorizedDAPublishers / authorizedProvers, complete KZG Opening, History checkpoint and aggregated proof passed, atomic acceptance achieved |
| `L1StateProofVerifier[v]` | Final aggregated ZK Verifier for the corresponding version | **Independent versioning implementation**; Historical routes are frozen according to the Activated Profile, and protected emergency deactivation cannot overwrite historical Accepted settings |
| `L1HistoryRegistry` | EIP-4788 → Actual Finalized Beacon Checkpoint | **Independent P0 Contract**; anyone can submit valid credentials for permanent on-demand registration. No L1Anchor is saved, and admin setRoot is not allowed. |
| `L1AcceptedFinalityVerifier` | Specified Accepted and the protected verification entry/permanent cache of real Ethereum Finality | **Independent P0 Contract and Versioned Proof Verifier**; reuse the History Registry to verify the actual historical Settlement MPT status; anyone can submit valid historical fact verification, which cannot replace acceptRange; must be available before M→E payment |
| `L1BridgeHub` | E→M Gateway, **the only active** L1 SourceLogOutbox, global SourceNonce within the instance, and Epoch IMT | **Co-location**: A single certified Outbox StorageRoot; the source lock fee and additional operations are part of the same atomic operation. The Owner manages the local source rate and the sending lifecycle, without requiring a separate Root Oracle. |
| `L1BridgeEscrow` | L1 ETH/ERC20/METIS ERC20 true custody, ETH service fee liability isolation | **Independent Funding Contract** can only be used according to the inspection-related permissions for Hub/Dispatcher/Refund; it is not allowed to be pooled with governance and operational funds |
| `L1BridgeDispatcher` | M→E made public `executeMessage(s)`, unique consumption/end state, refund shared paid protection | **Independent**, the source refund remains irreversibly exclusive from the target final state and actual payment. |
| `L1AssetMappingRegistry` + tested Adapter implementation | Historical AssetID/MappingVersion and asset type compatibility | Registry **Independent Mapping Authority**; the Adapter can be deployed in different versions based on the asset direction, and the meaning of the frozen mappings must not be modified |
| `L1CallerFactory` + Dynamic Caller | Generic Caller creation and source identity | Factory is **independent**; Caller is dynamically generated based on the historical CREATE2/Factory rules of SourceKey, and does not occupy any reserved address ranges |
| `L1NativeTransfer` / EIP-7997 Factory | Native ETH payment without callback / CREATE2 deployment environment | **Independent, immutable auxiliary code**; when using the native ETH Bridge payment method, the code must be actually deployed and CodeHash verified before the first payment; Factory exists before NativeTransfer |

Each L1 business contract with a management entry possesses its own Owner and applicable Pauser; Owner can be an EOA or a legitimate EVM contract. The separation of management and upgrade authority is handled per entry according to §5.1/§5.4/§6.9. No independent governance or contract suspension is required. L1Settlement handles both the official DA publication and continuous Accepted acceptance; `publishBatch` registers the typed Manifest on first publication. Both `publishBatch` and `publishDA` read the real BLOBHASH and register the immutable Publication. Incorrect or competing publications do not consume Accepted height; the complete single Batch's KZG Opening, History checkpoint, and aggregated Proof are validated atomically via the acceptRange. Existing L1METIS ERC20 and supported tokens are EXTERNAL; registration includes actual address/code/issuance and upgrade permissions. The old bridge is not covered by this table. L1HistoryRegistry and L1AcceptedFinalityVerifier are deployed independently on P0, and the entry to authenticate historical facts is publicly available.

#### 1.7.3 Metis L2 Physical Deployment Units and Addresses

| L2 Address Segment (Candidate) | Responsibilities | Allocation Principles |
| --- | --- | --- |
| `0x0000–0x00ff` | Compatible with fixed base asset addresses | `0x000A = L2ETH` Fixed; the rest must check historical usage and compatible semantics, and assumptions of idle state are not valid |
| `0x1000–0x10ff` | L1 Source Snapshot | Consensus trust boundary, protected by Protocol Upgrade, no arbitrary modifications `setRoot` |
| `0x1100–0x11ff` | Native requests, fund inflow, Treasury, DA finance, and core business permissions | Uniform request sequence number/EndBlock authentication entry and fund custody identity; RequestHub authentication core is classified as P0, while fund custody and withdrawal core are classified as P1. Only operational logic that does not interact with the aforementioned cores can be upgraded under controlled conditions as P2 |
| `0x2000–0x20ff` | Bridge Source/Execution Core, Outbox | Permanent message consumption and root authority; upgrades must ensure that historical messages/RootIdentity/asset responsibilities remain unchanged |
| `0x2100–0x21ff` | Bridge asset reserves, mapping, and Adapter | Fund isolation, actual balance, and 1:1 supply responsibility |
| `0x2200–0x22ff` | Generic Caller Factory and Identity Resolution | Factory: Fixed identity; **The generated Caller does not occupy a fixed system slot** |
| `0x2300–0x23ff` | Bridge Service Fees Journal and Vault | Distributed among DA Operating Funds and Consensus Custody; only E→M ETH debt is recorded on a unified ledger |
| `0x3000–0x30ff` | Reserved for new basic features activated through agreement | We do not assign specific identities at this time, so the reserved range cannot be considered available on its own. |

| Metis L2 Fixed Physical Unit (V1) | Responsibilities Group | Suggested domain suffix | Physical boundaries / Initial state |
| --- | --- | --- | --- |
| `L1Origin` | P0 Source | `0x1000` | **Independent**: General projection and single copy latest/historical records initialized by the Anchor of Genesis authentication; the setter is called once per NORMAL BeginBlock before user transaction, zero calls/zero writes if a match exists; the current new L1Anchor only writes CL |
| `L2DARegistry` | **P1 Core DA Permissions** | `0x1105` (collision check pending) | **Independent**; Initial state of Genesis for valid non-zero Owner and pendingOwner (zero indicates no nomination), with only two-stage management; Query owner() for two operational Vaults, independent of Executor or bridge activation; Cannot occupy reserved empty slots |
| `L2ExecutorRegistry` | **P1 E→M Execution Permissions** | `0x1106` (collision check pending) | **Independent**; Genesis initializes Registry Owner and initial execution address (which can be zero), bridge execution remains disabled; manages execution address and cumulative ETH claims, but does not manage DA/M→E Vault; the address is frozen after verification through the actual deployment matrix |
| `L2RequestHub` (including native character request logic) | **P0 Queue Access Authentication/Request Sorting/Queue Dequeue Core** | `0x1100` | **Co-location**; self-owner authentication management request, unique global request ID and exported EndBlock continuous prefix; the entire core implementation is upgraded to P0; `0x1104` is not allocated in V1 |
| `L2DepositEscrow` | **P1 Deposit Amount** | `0x1101` | **Independent**: Holds real pending payment inputs/refundable principal; does not assign sequence numbers/queues autonomously, uses the unique RequestHub for atomic registration in source transactions; the real asset disposition code only allows protocol-level activation |
| `L2Treasury` | **P1 Fiscal Funds** | `0x1102` | **Independently**, it receives the actual EVM funds from BaseFee/confirmed Slash; protected transactions/upgrades comply with P1, and the Owner can only use §3.5 to use its actual balance and inject funds into the public RewardPool |
| `L2DAFeeVault` | **P1 DA Operating Funds** | `0x1103` | **Independent**: The actual METIS balance can only be withdrawn upon authorization by the current DA Owner of L2DARegistry; core funds only allow protocol-level upgrades |
| `L2BridgeDispatcher` | P1 Bridge Execution | `0x2000` | **Independence**, E→M Verified Solidity Proof, Final State/Unique Consumption, Refund Entry Shared Core |
| `L2Outbox` (including L2BridgeGateway) | P1 M→E Source | `0x2001` | **Co-located**, the sole L2 outbound IMT/SourceNonce authority, where the Owner manages local fixed bridge fees and the inspected lifecycle; EndBlock is a read-only checkpoint |
| `L2NativeReserve` | P1 Asset Reserves | `0x2100` | **Independent**: Genesis installation is protected with disabled code and certified actual reserves; METIS bridging requires sufficient and verified issuance/upgrade permissions, with Release/Lock initially set to Disabled; without legitimate funding sources, do not fabricate balances. |
| `L2AssetAdapterRegistry` | P1 Asset Mapping | `0x2101` | **Independent** mapping authority; bound to an external verified Adapter via MappingVersion |
| `L2ETH` | P1 ETH stands for | **`0x000A`** | **The complete address has been fixed** `0x420000000000000000000000000000000000000A`, independent Token and dedicated bridge fee Mint permissions |
| `L2CallerFactory` + Dynamic Caller | P1 Generic | `0x2200` | Factory **is independent**, and Caller is a dynamic identity; it does not reserve the 0x42 address for each SourceKey |
| `L2FeeLedger` | P1 E→M ETH Service Fee Benefits | `0x2300` | **Independent** ETH Wei debt; T17 main implementation, deployment, CodeHash/Storage Layout, P1 upgrade, historical debts and anti-duplication core |
| `L2BridgeFeeVault` | P1 M→E METIS Operating Fund | `0x2301` | **Independent and genuine METIS funding contract**, authorized for withdrawal by the current DA Owner of L2DARegistry; isolated from DA Vault, FeeLedger, and bridge funds; under the responsibility of T18 |
| EIP-7997 Factory / `NativeTransfer` | P3 Infrastructure | Not `0x42` XZ | Factory: Fixed standard address; NativeTransfer is generated by fixed Salt/complete InitCode CREATE2, and does not use a proxy. |

`0x2102` (optional TokenFactory) and `0x1104` are not allocated in V1; ERC20 indicates that the token is registered independently via mapping. The EIP-7997 Factory uses a fixed standard address, `0x4e59b44847b379578588920cA78FbF26c0B4956C`, and NativeTransfer does not use 0x42.

#### 1.7.4 System Calls and Permission Boundaries

| Relationship | Unreplaceable authority and invocation paths |
| --- | --- |
| Native Consensus State ↔ L2 Request Contract | Bond/Reward/Jail/Slash/Matured FIFO belongs to `NATIVE`; `L2RequestHub` is the unique allocation request number and the prefix for output bounded specifications; `L2DepositEscrow` only holds the actual principal/refund that is queued by the Hub; EndBlock, SubBalance/AddBalance, and result synchronization follow §3.12/§4, without creating a Solidity Bond mirror fund authority |
| Ethereum L1SourceLog ↔ Metis L1Origin ↔ L2BridgeDispatcher | CL certification unique L1Anchor; L1Origin only provides a generic projection for parent history StateRoot; Dispatcher for ordinary transactions verifies complete Account/Storage MPT, historical Outbox code/implementation, and IMT members, with the authenticated RootIdentity cached; no independent Root Oracle |
| L2Outbox ↔ L1Settlement ↔ L1BridgeDispatcher | L2 Source Tree: EndBlock checkpoint and EVM state have reached full DA/ZK Acceptance; Ethereum M→E public consumption must be proven as **specific** Accepted-finalized, and the corresponding RootIdentity must be verified; Settlement accepted does not equal Finalized status. |
| L1 ETH Escrow ↔ L2ETH/L2FeeLedger | L1 actual ETH principal and source service fees are separated by historical liabilities; E→M Executor fees are earned at the L2 state, while Owner Claim usage is restricted `mintL1BridgeFee` mint L2ETH; the actual ETH unlocking in L1 still requires a target Accepted-finalized proof |
| L1 METIS ERC20 Escrow ↔ L2NativeReserve | Minimum unit: 1:1, actual balance, target delivery/refund final state exclusivity and source refunds. `paid`: anti-duplication; Bridge Reserve **cannot** be merged with Consensus Bond, DA Fee Vault, and Treasury to form a discretionary funds pool |
| L1/L2 Generic Factory ↔ Caller | Both chains derive Caller based on their respective historical SourceKey. Across chains, it is not required that the Caller addresses be identical. A shared Dispatcher or Executor cannot replace the actual target. `msg.sender` |
| NativeTransfer ↔ Bridge Asset/Refund | The authority of actual payments is on the bridge; NativeTransfer is a native balance transfer helper contract that can be called by **any caller** without callbacks, and does not verify bridge permissions or message identity. Only the actual payments of bridge funds contracts that are subject to verification can form protocol deliveries, consumption positions, and fee recording. |

For standard management paths, use the direct `msg.sender` for actual business contracts; L2ExecutorRegistry provides execution and historical Owner queries to Dispatcher/FeeLedger, while L2DARegistry offers independent DA Owner queries to both Vaults. Hub management requests are authenticated by the protected queue entry owner; CL does not have a separate Hub Owner status.

Fixed `SYSTEM_ADDRESS = 0xfffffffffffffffffffffffffffffffffffffffe` is the direct caller, not a pre-deployed target; only the target and selector of Metis BeginBlock/EndBlock can be used, and ordinary transactions and L1 do not have this identity.

#### 1.7.5 NativeTransfer and Dual-Chain Deployment

The Native Bridge payment uses §6.6.5 the permanent and immutable NativeTransfer. Each chain uses separate authentication mechanisms for Factory, CREATE2, complete InitCode, Runtime CodeHash, and the activated Fork. It serves only as an auxiliary payment method without callbacks and does not possess Bridge permissions.

#### 1.7.6 Hierarchical upgrades and Contract Registry

| Security Level / Upgrade Path | Applicable Component | Rules |
| --- | --- | --- |
| **P0: Protocol Consensus Trust Boundary** | L1Origin, **L2RequestHub’s management queue entry authorization/unique ID/specification queue exit/EndBlock output core**, two operation authorization sets of L1Settlement, `publishBatch`/`publishDA`/`acceptRange` direct authorization, internal official DA registration, complete proof verification and Accepted atomic submission as well as historical Verifier routing, L1HistoryRegistry, L1AcceptedFinalityVerifier and its historical authentication cache, Verifier protocol identity, side-by-side Root/message identity rules | It can only be activated forward according to the inspected Protocol/Execution/Settlement Profile; the normal business Owner shall not modify codes, rearrange requests, replace the real source, or bypass the historical Finality, signed historical records, and version certifications. The Hub, Settlement, and the physical implementation that actually supports the above authentication or verification processes are all classified as P0; the verification path for protocol-level emergency deactivation vulnerabilities shall not modify the historical Accepted; each Owner shall update the operation authorization set, transfer management rights, or submit restricted native management requests according to the activated business entry, which does not fall under code upgrade. |
| **P1: Fund Security and Irreversible Consumption** | L1/L2 Dispatcher, Source Log/Outbox, Bridge Reserve/Escrow, Asset Registry on both sides/Immutable Adapter rules and fixed core asset disposition permissions, FeeLedger, L2ETH, Factory, refunds, as well as permissions for **L2DARegistry, L2ExecutorRegistry, L2DepositEscrow, L2DAFeeVault, L2BridgeFeeVault, L2Treasury**/real assets/loans and core assets | The fixed L2 system contract can only be upgraded via the native STF during a hard fork, without using a proxy; the designated L1 core Transparent Proxy is upgraded through an independent external protocol, with the Owner controlling ProxyAdmin; ordinary business owners do not automatically have the right to upgrade; the immutable implementation is versioned according to a new address. Upgrading requires authentication of the old and new code/layout, historical liabilities and payments, DA Registry Owner/PendingOwner, Executor Registry management Owner/PendingOwner, execution address and cumulative claims; bridge consumed/outcome, RootIdentity, Caller, supply and refund exclusivity, and the balance of the real pool and authorization remain unchanged. |
| **P2: Non-privileged Operations and General Business Configurations** | Daily parameter submission, public query, indexing, and auxiliary entry points that do not hold or dispose of funds, nor determine Hub sorting/system queuing/signing and settlement permissions | The L2 fixed system contract still only supports code updates during hard fork periods; only auxiliary contracts that are not part of the system and are outside the P0/P1 core boundaries can use normal controlled Proxy/Timelock; normal Owners can modify configurations or submit native management requests within the established business allowed domain, but must not use delegation, routing, or Proxy upgrades to modify `RequestHub` specification queues, `DepositEscrow/DAFeeVault/BridgeFeeVault/Treasury` funding rules, or protection statuses. If the code is located at the same level as the P0/P1 core and the upgrade scope cannot be physically isolated, **the upgrade will be performed at the highest level**. |
| **P3: Immutable/Dynamic Assistance** | EIP-7997 Factory, NativeTransfer, Historical Generic Caller | There are no upgrade coding entry points; changing the code or using a CREATE2-derived identity with a new version address/historical rules cannot reset existing source authorizations, message consumption, or acquired rights. |

**The address registration content must include at least:** `logicalContractId`, `chainId`, `networkGenesis/instanceId`, `address`, `addressClass` (PREDEPLOY/DEPLOYED/CREATE2/DYNAMIC/EXTERNAL/NATIVE), `contractRole`, `physicalImplementationGroup`, `deploymentMethod`, `factory/salt/initCodeHash` (if applicable), `runtimeCodeHash`, `proxyAddress/implementationAddress/implementationCodeHash` (if applicable), `proxyAdmin/upgradeAuthority`, `storageLayoutVersion`, `genesisOrActivationBoundary`, `owner/pendingOwner/pauser` (applicable), `trustedCallers/selectors`, `counterpartContractId/sourceDomain`, `historicalVersion`, and `verificationEvidence`. For fields not applicable, it should be clearly indicated as "none" or "not applicable" instead of fabricated addresses.

The registry can be a **verifiable declaration** of the signable Genesis/Activated Deployment Manifest along with the on-chain code/Storage, **without the requirement to create a separate on-chain Registry contract that can be arbitrarily `setAddress` by administrators**. It should interpret results solely based on the activated Profile and verified historical addresses/CodeHash/permissions; if the deployment changes the address/Proxy implementation/Storage, clear boundaries for distinguishing old messages/code from new messages/code must be defined, along with mechanisms for forward migration. Undeployed, deployed but inactive, activated, and retired states must be registered separately.

**An executable authority for funding upgrade.** The L2 fixed system’s Predeploy (including all P0/P1) directly installs the Runtime Code; there is no Proxy, ProxyAdmin, or ordinary upgrade entry for transactions. Only the native STF in the reviewed hard fork under §5.6 undergoes actual updates at the approved boundary. The L1 designated core components—Transparent Proxy (Settlement, HistoryRegistry, AcceptedFinalityVerifier, BridgeHub, BridgeEscrow, BridgeDispatcher, AssetMappingRegistry)—are upgraded by the Owner controlled by an independent external protocol and managing the actual ProxyAdmin. Immutable Proof Verifier, historical L1 CallerFactory, Adapter, GenericCaller, BridgedERC20, and NativeTransfer do not undergo in-place upgrade. The business Owner only holds the business management permissions defined for each; no dedicated governance contract is developed, and the external Owner decides on the implementation of governance. The L1 Upgrade Owner actually has the ability to replace all implementation code and may change funding/verification rules. Protocol-level approval, preservation of historical responsibilities, and auditing are part of the external governance and the trust boundary, which is not a semantic guarantee that standard Transparent Proxy can enforce automatically. Common multi-signatures, Timelock, and CodeHash verification do not prove the safety of the new implementation. Any code/address change must first complete the verification of affected funding/Claims, permissions, historical evidence, code/layout, and real debts; upgrading first and then acceptance is not allowed. Actual governance, Upgrade Owner/ProxyAdmin, business Owner, and their delegation must be registered. For detailed physical deployment and permissions, see §1.2, §19, and Appendix A/B of the smart contract section.

#### 1.7.7 Physical Deployment Matrix, Genesis/Activation Order, and Address Protection

The physical split and merge matrix is described in §1.7.2 (Ethereum L1) and §1.7.3 (Metis L2); these two tables define the physical deployment baseline. Any changes must be approved by the protocol design and Profile, and must undergo verification of funding, permissions, and historical identity differentials.

1. Before construction: Two-chain Deployment Manifest, full address verification, historical code/permissions, NativeTransfer dependencies, P0–P3 protection and Disabled status. For L2, all V1 addresses must have assigned Predeploy, and actual installed code is required, or (only if the feature is not enabled) protected disabled placeholders and necessary nonce; L2DARegistry, L2ExecutorRegistry, Hub, Treasury, L1Origin, and enabled core entry points must install legal code and initial state according to §5.5.1; an empty address declaration does not prevent preemption, and the entire 0x42 cannot be converted into a special EVM address. All accounts in the legacy section must have their writes completed by l2state before startup.
2. Genesis: Real initial L1Anchor and L1Origin authentication projections, CL native configuration and benefit ledger, two actual code versions of the Registry, DA Owner and legal Executor Operator, permissions and funds for Hub/DepositEscrow/Treasury/DAFeeVault, actual legal balance of L2NativeReserve (Release Disabled), initial supply of L2ETH and actual ETH support; respective Owners/Pausers (applicable), independent upgrade authority registrations, and two set of authorization collections for L1Settlement are configured independently. For each affected legacy accounts, a LegacyStateDispositionRef is provided; rejection is applied if there are no approved differentials or a clear no-change conclusion.
3. Every NORMAL: Execute all due unapplied EL hard fork transformations in order per §5.6, followed by preprocessing of standard blocks; then BeginBlock applies L1Origin based on the parent L1Anchor projection conditions; no change in zero calls/writes. Further process Treasury and user transactions; two registries, source rates, and business permissions take effect in the order of real EVM calls. Blocks dedicated to consensus are not written in EVM format.
4. Qiqiao: There are real deployment evidence for both source/target, Escrow/Reserve, mapping, Factory, FeeLedger, Vault, L2ETH, and Finality. The fund entry was previously disabled. NativeTransfer is deployed first. Specifically, BootstrapProof, all access controls, and the RECEIVE_ENABLED and source SEND_ENABLED settings are set before the source SEND_ENABLED setting. METIS is issued independently with a fund access control (§5.5.3, §6.1.2).
5. Upgrade: The level is determined based on the highest security responsibilities; the effective boundaries of the inspected agreement, old/new code, and Storage Layout, as well as the original debt/consumer/Caller/Root/permissions/balance proof, must remain intact.

Double-chain output: `ContractDeploymentMatrix.{chainId,genesis,logicalId,physicalGroup,address,kind,initCodeHash,runtimeCodeHash,proxyAdmin,implementationCodeHash,storageLayoutVersion,activation,status}`, which is associated with a complete Contract Registry (deployment identity and historical Manifest) as well as evidence. It rejects cross-chain mismatches, empty slot occupation, old address collisions, unapproved L1 upgrade permissions, unauthorized access by ordinary business owners, illegal code changes in L2, false capital injections by Genesis, initial state or permission errors for Registry/Owner, incorrect parent projection in L1Origin, historical code mismatches, undeployed payment assistants and double payments for cross-chain refunds.

---
