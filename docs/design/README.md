# Metis L2 Design and Code Audit

Start with the behavior under audit. Each chapter identifies implementation entry points and milestone acceptance records. Cite the owning specification in this checkout by section number or acceptance ID. See the [shared vectors](../../spec/testvectors) for machine inputs and independent expectations. See the [Development Plan](../plans.md) for current delivery scope, the [Release Plan](../release.md) for target-network approval, and the [Cutover Plan](../legacy-cutover.md) for the formal legacy cutover.

## Which source answers the question?

| Question | Where to look |
| --- | --- |
| What behavior is required at this height? | Read the owning chapter and the [rules at the signed execution time](protocol/versions.md). Apply the [specification hierarchy](protocol/architecture.md#02-specification-level-and-conflict-priority) and [implementation boundaries](protocol/architecture.md#04-implementation-and-document-boundaries). |
| What data should an implementation consume? | Use the applicable [schemas and inputs](../../spec/) and compare outputs against [shared vectors](../../spec/testvectors). |
| What does the node or contract actually do? | Follow the chapter's implementation links from the input through validation and the state transition to the observable result. Report discrepancies against the applicable rule. |
| What has been verified? | Follow the [milestone evidence](../plans.md#development-stages) for the tested version and network, inputs and limitations. Check [release](../release.md#release-gates) and [cutover](../legacy-cutover.md#before-the-formal-cutover) approvals separately. |
| How do I operate the system? | Choose a [scenario](../../README.md#running-and-operating-metis) or find a [development check](../development.md#verification-strategy). |

## Cross-Component Audit Paths

| Observable Result and Questions to Trace | Specifications and Evidence |
| --- | --- |
| RPC has returned a new execution block. Was the corresponding NORMAL replayed? If the process exits between the two database commits, when does the block become visible? | [Auctions and Signing](protocol/consensus.md) → [Execution and EndBlock](protocol/execution.md) → [Joint Installation and RPC](protocol/node.md) / [M2 Consensus Transition and Node Installation](../plans/m2.md#consensus-conversion-and-node-installation) |
| The node reports finalized. Which Ethereum history confirmed which AcceptedID? Does that record map to locally installed CL/EL history? | [Blob and Publication](da-settlement/publication.md) → [Settlement Contracts](contracts/settlement.md) → [Finality Derivation](da-settlement/finality.md) / [M5 Continuous Settlement and Record-Specific Finality](../plans/m5.md#continuous-settlement-and-record-specific-finality) |
| A user consumes an M→E message on L1. Which historical root does the client use to construct the proof? How does the destination contract identify repeated consumption, and how much of the asset does it release? | [Indexing and Client Proofs](executor/indexing.md) → [Historical Roots and Destination Execution](contracts/messages.md) → [Assets and Solvency](contracts/assets.md) / [M6 Bidirectional Native-Asset Messages and Refunds](../plans/m6.md#native-asset-two-way-messages-and-refunds) |

The [Metis Keystore V1 specification](keystore-v1.md) covers local consensus and transaction key files.

## Native Protocol

[Specification Index](protocol/README.md)

| Chapter | Audit Scope |
| --- | --- |
| [Protocol Versions](protocol/versions.md) | Check registration, activation, historical responsibility and ordered EL transitions. |
| [Architecture and Trust Boundaries](protocol/architecture.md) | Confirm instance identity, CL and EL state authority, and the authentication boundary for L1 facts entering the chain. |
| [Auctions, Fault Attribution, and Signing Recovery](protocol/consensus.md) | Trace the unique decision at a height through parent-state eligibility, Selection, delivery windows, and the signing journal. |
| [Execution, System Calls, and Fees](protocol/execution.md) | Check pre-execution and replay in NORMAL dependency order. Verify that fees come from the parent state and that EndBlock requests are consumed exactly once. |
| [Stake, Rewards, and Cross-Domain Funds](protocol/accounting.md) | Track principal, rewards, and payment queues. Reconcile actual fund changes on each side and the heights at which they take effect. |
| [Roles, Genesis, and Upgrades](protocol/governance.md) | Identify authorized parties, roles, and active versions from the initial commitments or historical parent state. |
| [Cross-Chain Messages and Fund Consumption](protocol/bridge.md) | Trace source messages, authenticated roots, and the mutually exclusive terminal states for destination consumption and refunds. |
| [Protocol Boundaries for DA and Settlement](protocol/settlement.md) | Verify the binding between native heights, execution heights, and acceptance records. |
| [Joint Installation, Recovery, and RPC](protocol/node.md) | Trace the jointly visible head from the cross-database commit. Check actual coverage for RPC tags and historical data. |
| [Legacy Chain State Migration](protocol/legacy.md) | Use offline state and asset manifests to verify the new dual roots, retained identities, and first block of the new chain. |
| [Technical Baseline, Work Packages, and Acceptance](protocol/verification.md) | Locate protocol acceptance criteria and applicable release gates by work package and V ID. |

## P2P Network

[Specification Index](network/README.md)

| Chapter | Audit Scope |
| --- | --- |
| [Network Identity, Connections, and Wire Protocol](network/transport.md) | Verify instance isolation, role admission, and message encoding. |
| [Candidate Preimages and Auction Delivery](network/auction.md) | Distinguish announcements, complete original objects, and attributable delivery facts. |
| [Synchronization, Archiving, and Transaction Propagation](network/sync.md) | Check imports over contiguous heights, availability of historical materials, and admission boundaries for ordinary transactions. |
| [Resources, Operations, and Network Acceptance](network/operations.md) | Check background budgets, recovery paths, and network acceptance criteria V82–V91. |

## DA, Proof, and Settlement

[Specification Index](da-settlement/README.md)

| Chapter | Audit Scope |
| --- | --- |
| [Replay, Blob Binding, and Publication](da-settlement/publication.md) | Trace canonical unsigned replay inputs and their ordered authentication obligations to Blob positions and Publication. Check the data needed for independent recovery. |
| [State Transition Proofs and Ethereum History](da-settlement/proof.md) | Check authenticated Witness reads, state roots, and public outputs from the external Prover. |
| [Settlement, Finality, and Recovery](da-settlement/finality.md) | Trace finality, node tags, and dual-root recovery from a specific Accepted record. |
| [Versioned Rules, Interfaces, and Joint Acceptance](da-settlement/verification.md) | Check resource limits, proof delivery, and production gates by DZ ID. |

## System Contracts

[Specification Index](contracts/README.md)

| Chapter | Audit Scope |
| --- | --- |
| [Authorization, Predeploys, and Native Requests](contracts/system.md) | Check system callers, request sources, and actual fund transfers. |
| [Settlement, Historical Authentication, and Verifiers](contracts/settlement.md) | Check batches, historical facts, verifier programs, and public inputs from the contract entry points. |
| [Bridge Messages, Historical Proofs, and Execution](contracts/messages.md) | Check message domains, historical layouts, range proofs, and one-time consumption at the destination. |
| [Assets, Fees, Refunds, and Solvency](contracts/assets.md) | Track locking, minting and burning, payments, and refunds by asset. Reconcile accounting after failed calls. |
| [Deployment, Upgrades, Legacy Bridge, and Contract Acceptance](contracts/deployment.md) | Check the deployment matrix, historical ABIs and layouts, and locate SC acceptance by asset scope. |

## Executor and Proof Data Service

[Specification Index](executor/README.md)

| Chapter | Audit Scope |
| --- | --- |
| [Indexing, Proof Construction, and Publication](executor/indexing.md) | Rebuild the IMT from source events. Follow RootRef to check authentication materials, static objects, and client proofs. |
| [Scheduling, Signing, and Reconciliation](executor/transactions.md) | Track worker accounts, nonces, replacements, and final fee attribution for transactions on both chains. |
| [Recovery, Service Interfaces, and Acceptance](executor/operations.md) | Check service recovery, publication visibility, and EX acceptance criteria. |
