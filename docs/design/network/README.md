# P2P Network Specification

Version V1.1.6 (2026-11-28). Article numbers are sequential throughout this specification.

This specification applies to both fresh-genesis and legacy-migrate new networks. The network layer is responsible for identity, document delivery, and history synchronization; the validity after receipt is determined by [native consensus](../protocol/consensus.md) and [execution replay](../protocol/execution.md). The network acceptance numbers are V82–V91. [Design audit index](../README.md) / [specification version and responsibilities](../protocol/architecture.md#04-implementation-and-document-boundaries).

## [Network Identity, Connections, and Wire](transport.md)

- [0. Specification level, design boundaries, and terminology](transport.md#0-specification-level-design-boundaries-and-terms)
- [1. Technical Baseline and Overall Architecture](transport.md#1-technical-baseline-and-overall-architecture)
- [2. Network instances, node discovery, and connection topology](transport.md#2-network-instances-node-discovery-and-connection-topology)
- [3. Network Identity, Role Routing, and Service Access](transport.md#3-network-identity-role-routing-and-service-access)
- [4. Transmission, Status, and Wire Protocol](transport.md#4-transmission-status-and-wire-protocol)

## [Candidate Preimages and Bidding Delivery](auction.md)

- [5. Native Candidate Commitments, Preimages, and Large Objects](auction.md#5-native-candidate-commitment-preimage-and-large-objects)
- [6. GossipSub and Real-time Message Propagation](auction.md#6-gossipsub-and-real-time-message-propagation)
- [KeyReveal propagation](auction.md#keyreveal-propagation)
- [7. Bidding Network Delivery and Signing Recovery](auction.md#7-bidding-network-delivery-and-signing-recovery)

## [Synchronization, Archive, and Trading Dissemination](sync.md)

- [8. SignedHeader, PBTS and Continuous H Synchronization](sync.md#8-signedheader-pbts-and-continuous-h-synchronization)
- [9. Historical Data, Archive, and Snapshot](sync.md#9-historical-data-archive-and-snapshot)
- [10. General Transaction Distribution and Unified TxPool](sync.md#10-general-transaction-distribution-and-unified-txpool)

## [Resources, Execution, and Network Acceptance](operations.md)

- [11. Network Resources, Security, and Operations](operations.md#11-network-resources-security-and-operations)
- [12. Startup, Stopping, and Version Upgrades](operations.md#12-launching-stopping-and-version-upgrades)
- [13. Module Interface, Implementation Phase, and Release Restrictions](operations.md#13-module-interface-implementation-phase-and-release-access-control)
- [14. Pending Frozen Implementation Materials](operations.md#14-material-for-pending-freezing-implementation)
- [Appendix A. Non-degradable safety invariants](operations.md#appendix-a-non-degradable-safety-invariants)
- [Appendix B. P2P Special Inspection Examples](operations.md#appendix-b-p2p-special-inspection-test-cases)
- [Appendix C. Cross-module Interfaces and Acceptance Criteria](operations.md#appendix-c-cross-module-interfaces-and-acceptance-criteria)
- [Reference Standards and Engineering Materials](operations.md#reference-standards-and-engineering-documents)
