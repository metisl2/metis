# Executor and Proof Data Service Specification

[The bridge wire profile](../../../spec/protocol/bridge.json) fixes the V1 message, proof and publication boundaries. Publisher and Worker are independent capabilities. Either direction is self-service. Permanent publication requires authenticated Metis history and a finalized Accepted endpoint.

Article numbers are sequential within this specification.

The default worker schedules E→M deliveries. M→E publication works without a signing key. Users can send, execute, cancel an asset and submit a refund in either direction with their own wallets. Separate the signing account, nonce journal and spending limits of each enabled worker. EX01–EX16 apply to fresh networks and networks initialized from legacy state. Follow the [contract migration specification](../contracts/deployment.md#sc-21) for historical liabilities and the [specification hierarchy](../protocol/architecture.md#02-specification-level-and-conflict-priority) for cross-component requirements.

## [Index, Proof Construction, and Publication](indexing.md)

- [0. Specification boundaries and implementation baseline](indexing.md#0-specification-boundaries-and-implementation-baseline)
- [1. Overall Architecture and Operation Mode](indexing.md#1-overall-architecture-and-operation-mode)
- [2. Data Sources and Incremental Indexing Across Both Chains](indexing.md#2-data-sources-and-incremental-indexing-across-both-chains)
- [3. Incremental IMT and Permanent Nodes](indexing.md#3-incremental-imt-and-permanent-nodes)
- [4. Immutable Merkle Tiles](indexing.md#4-immutable-merkle-tiles)
- [5. RootRef,Authentication Materials and Root Selection](indexing.md#5-rootref-authentication-materials-and-root-selection)
- [6. Incremental Release, Object Storage, and CDN](indexing.md#6-incremental-releases-object-storage-and-cdn)
- [7. Client-side Proof Construction](indexing.md#7-client-side-proof-construction)

## [Scheduling, Signing, and Reconciliation](transactions.md)

- [8. Message scheduling and adaptive batching](transactions.md#8-message-scheduling-and-adaptive-batching)
- [9. Dual-Chain Transaction Manager](transactions.md#9-dual-chain-transaction-manager)
- [10. Signing, Deployment, and Budget](transactions.md#10-signatures-deployment-and-budget)
- [11. Cancellation, refunds and operating income](transactions.md#11-cancellation-refunds-and-operating-income)

## [Recovery, Service Interfaces, and Acceptance Criteria](operations.md)

- [12. Persistence, Disaster Recovery, and High Availability](operations.md#12-persistence-disaster-recovery-and-high-availability)
- [13. Service Interfaces, Security, and Monitoring](operations.md#13-service-interface-security-and-monitoring)
- [14. Code Organization and Implementation Phase](operations.md#14-code-organization-and-implementation-phase)
- [15. Dedicated Acceptance and Release Gates](operations.md#15-dedicated-acceptance-and-release-gates)
- [Appendix A. Implementation Freeze Checklist](operations.md#appendix-a-implementation-freeze-checklist)
- [Appendix B. Cross-specification Interface](operations.md#appendix-b-cross-standard-interfaces)
- [Reference Standards and Engineering Materials](operations.md#reference-standards-and-engineering-documents)
