# System Contract Specification

Article numbers are sequential within this specification.

This specification defines the permissions, funds, historical layout, and deployment of the L1/L2 contracts. SC01–SC16 apply to fresh and legacy networks according to the features enabled. SC17 applies only to legacy asset continuity. The closure of old bridges, liquidation, and fund migration are subject to the on-site evidence provided by the [Cutover Plan](../../legacy-cutover.md). [Design Audit Index](../README.md) / [Specification Responsibilities](../protocol/architecture.md#04-implementation-and-document-boundaries).

## [Permissions, Pre-deployment, and Native Requests](system.md)

- [0. Specification level, design boundaries, and implementation baseline](system.md#sc-0)
- [1. Dual-chain system contract architecture and physical deployment](system.md#sc-1)
- [2. Common Authorization, Types, and Cryptography Library](system.md#sc-2)
- [3. L2 Core System Contract](system.md#sc-3)
- [4. Native requests, fund custody, and system calls](system.md#sc-4)

## [Settlement, Historical Authentication, and Verifier](settlement.md)

- [5. L1 Settlement and DA Publication](settlement.md#sc-5)
- [6. Ethereum Historical Authentication and Accepted Finality](settlement.md#sc-6)
- [7. Versioned ZK Verifier](settlement.md#sc-7)

## [Bridge Messages, Historical Evidence, and Execution](messages.md)

- [8. Bridge Envelope and Canonical Commitments](messages.md#sc-8)
- [9. Epoch IMT and RangeProof](messages.md#sc-9)
- [10. Historical MPT and RootIdentity Authentication](messages.md#sc-10)
- [11. Bidirectional Bridge Execution and Batch ABI](messages.md#sc-11)

## [Assets, Expenses, Refunds, and Payments](assets.md)

- [12. Asset Mapping, Adapter, Escrow, and Reserve](assets.md#sc-12)
- [13. L2ETH and Token Representation](assets.md#sc-13)
- [14. Guarantees provided by GenericCaller, CREATE2, and Gas](assets.md#sc-14)
- [15. Bridge Fees, Fee Ledger and Operating Funds](assets.md#sc-15)
- [16. Bootstrap, Lifecycle, and Pause](assets.md#sc-16)
- [17. Permanent decommissioning of assets and refunds](assets.md#sc-17)
- [18. Conservation of Funds and Cross-Chain Solvency](assets.md#sc-18)

## [Deployment Upgrade, Old Bridge and Contract Acceptance](deployment.md)

- [19. Genesis, Contract Deployment, and Protocol Upgrades](deployment.md#sc-19)
- [20. Engineering Implementation, Testing, and Release Gates](deployment.md#sc-20)
- [21. Migration of Old Asset Bridge](deployment.md#sc-21)
- [Appendix A. Contract Addresses and Deployment Matrix](deployment.md#sc-a)
- [Appendix B. Permissions and Contract Invocation Matrix](deployment.md#sc-b)
- [Appendix C. ABI, Events, and Storage Layout](deployment.md#sc-c)
- [Appendix D. Special Acceptance for SC01–SC17](deployment.md#sc-d)
- [Appendix E. Materials to be Frozen for Implementation](deployment.md#sc-e)
- [Appendix F. Cross-specification interfaces and work package mappings](deployment.md#sc-f)
- [Reference Specifications and Engineering Materials](deployment.md#reference-specifications-and-engineering-documents)
