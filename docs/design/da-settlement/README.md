# DA, Proof, and Settlement Specification

Version V2.0.13 (2026-12-06). Article numbers are sequential within this specification.

This repository delivers Replay DA, shared Rust STF, historical authentication, and settlement interfaces. The production proof and verification backend are provided by an external Prover project. For interfaces, inputs, and expected outputs, refer to [External Prover Delivery](proof.md#external-prover-delivery). The development evidence and items pending release for DZ01–DZ13 are available in [M5](../../plans/m5.md) and [Release Plan](../../release.md). [Design Audit Index](../README.md) / [Specification Version and Responsibilities](../protocol/architecture.md#04-implementation-and-document-boundaries).

## [Replay, Blob Binding, and Publishing](publication.md)

- [1. Objectives, Terminology, and Trust Model](publication.md#1-objectives-terminology-and-trust-model)
- [2. System Architecture and Workflow](publication.md#2-system-architecture-and-workflow)
- [3. Canonical Replay Record](publication.md#3-canonical-replay-record)
- [4. Segment, Compression, and Blob Packing](publication.md#4-segment-compression-and-blob-packing)
- [5. Batch Manifest and Replay Commitment](publication.md#5-batch-manifest-and-replay-commitment)
- [6. Blob Binding and DA Guest](publication.md#6-blob-binding-and-da-guest)
- [7. DA Tool and Publication Protocol](publication.md#7-da-tool-and-publication-protocol)
- [Proven Replay and Detached Authentication](proven-replay.md)

## [State Transition Proofs and Ethereum History](proof.md)

- [8. Stateless Witness and Complete CL/EL STF](proof.md#8-stateless-witness-and-complete-clel-stf)
- [9. ZK Guest, Recursive Aggregation, and Public Outputs](proof.md#9-zk-guest-recursive-aggregation-and-public-outputs)
- [10. Ethereum History Proof](proof.md#10-ethereum-history-proof)

## [Settlement, Finality and Recovery](finality.md)

- [11. L1Settlement Contract Specification](finality.md#11-l1settlement-contract-specification)
- [12. Accepted Finality Verification](finality.md#12-accepted-finality-verification)
- [13. Node synchronization, Safe Head and FinalityTracker](finality.md#13-node-synchronization-safe-head-and-finalitytracker)
- [14. Archive, Snapshot, and Recovery](finality.md#14-archive-snapshot-and-recovery)

## [Profile, Interfaces, and Joint Acceptance](verification.md)

- [15. Profile, Resource Constraints, and Security Upgrades](verification.md#15-profile-resource-constraints-and-security-upgrades)
- [16. Code Modules and Engineering Implementation Plan](verification.md#16-code-modules-and-engineering-implementation-plan)
- [17. Executable Acceptance and Production Gates](verification.md#17-executable-acceptance-and-production-gates)
- [Appendix A. Implementation Interface Index](verification.md#appendix-a-implementation-interface-index)
- [Appendix B. Implementation Freeze Checklist](verification.md#appendix-b-implementation-freeze-checklist)
- [Appendix C. Mapping of the Main Specification Interface](verification.md#appendix-c-main-specification-interface-mapping)
- [Reference Standards and Prototype Engineering](verification.md#reference-standards-and-prototype-project)
