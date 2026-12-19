# Native Protocol Specification

Article numbers are sequential within this specification.

The definition of the joint transformation of consensus and execution, role permissions, funding, and cross-component agreements under the native protocol. Production activation is verified based on the [protocol rules for the authenticated execution time](versions.md) and the [independent release access control](verification.md#104-independent-publishing-access-control). [Design audit index](../README.md) / [Specification Responsibilities](../protocol/architecture.md#04-implementation-and-document-boundaries).

## [Protocol versions and historical execution](versions.md)

Follow the approved Genesis, signed execution time, per-Attempt rules, historical authorization and ordered EL transitions.

## [Architecture and Trust Boundaries](architecture.md)

- [0. Reading rules, specification hierarchy, and design boundaries](architecture.md#0-read-the-rules-specification-hierarchy-and-design-boundaries)
- [1. System Architecture and Trust Model](architecture.md#1-system-architecture-and-trust-model)

## [Bidding, Fault Attribution, and Signing Recovery](consensus.md)

- [2. Slot, Bidding, and Independent Consensus State Transitions](consensus.md#2-slots-auctions-and-independent-consensus-state-transitions)

## [Execution, System Calls, and Costs](execution.md)

- [3. Executable Semantics, EVM Compatibility, and Deterministic Input Closures](execution.md#3-executable-semantics-evm-compatibility-and-deterministic-input-closures)

## [Rights, Rewards, and Cross-domain Funds](accounting.md)

- [4. Consensus state, principal and rewards](accounting.md#4-consensus-state-principal-and-rewards)

## [Characters, Genesis and Upgrades](governance.md)

- [5. Governance, Roles, Genesis, and Version Activation](governance.md#5-governance-roles-genesis-and-version-activation)

## [Cross-chain Messages and Capital Consumption](bridge.md)

- [6. Ethereum ↔ Metis Cross-chain Protocol](bridge.md#6-ethereum--metis-cross-chain-protocol)

## [DA and Settlement Agreement Boundaries](settlement.md)

- [7. DA, Complete ZK, and Ethereum Settlement](settlement.md#7-da-complete-zk-and-ethereum-settlement)

## [Common Installation, Recovery, and RPC](node.md)

- [8. Node operation, P2P, storage recovery, and RPC](node.md#8-node-operation-p2p-storage-recovery-and-rpc)

## [Old Chain State Migration](legacy.md)

- [11. State migration for the old chain and Genesis for the new chain (only for `legacy-migrate`)](legacy.md#11-state-migration-for-the-old-chain-and-genesis-for-the-new-chain-only-for-legacy-migrate)

## [Technical Baseline, Work Package, and Acceptance](verification.md)

- [9. Technical Baseline and Implementation Specification](verification.md#9-technical-baseline-and-implementation-specification)
- [10. Code Execution Plan, Executable Acceptance and Release Gate](verification.md#10-implementation-plan-executable-acceptance-and-release-gates)
- [Appendix A. Formalized State Relations and Scenario Examples (Specification Semantics)](verification.md#appendix-a-formalized-state-relations-and-scenario-examples-specified-semantics)
- [Appendix B. Registration Rules for Unfrozen Implementation Materials](verification.md#appendix-b-unfrozen-implementation-material-registration-rules)
- [Appendix C. Consistency Review and Mandatory Acceptance Criteria](verification.md#appendix-c-consistency-review-and-mandatory-acceptance-criteria)
- [Appendix D. Full Acceptance Examples](verification.md#appendix-d-complete-acceptance-test-cases)
- [Reference Standards and Engineering Materials](verification.md#reference-standards-and-engineering-documents)
