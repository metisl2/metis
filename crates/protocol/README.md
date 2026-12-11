# `metis-protocol`

Provides Rust types, canonical encodings, commitments, and validation rules for independent replay of the Metis native protocol. Core types cover network identity, Protocol and Execution Profiles, consensus and execution heights, block IDs, and signature domains. [Core Types](src/lib.rs) / [Height and Identity Acceptance](../../docs/plans/m1.md#m11-native-basic-type-validation)

- `normal`, `payload`, and the recovery types define signed Records, auctions, selection, Payload commitments, and recovery materials. They provide the checks required for replay. [Replay Record](src/normal.rs) / [Payload Commitment](src/payload.rs) / [Recovery Notice](src/signed_recovery.rs)
- `native` authenticates native state from the parent Witness, applies the signed result and Hub requests, and derives the successor CL root and the results of withdrawal and deposit processing. State reads and writes use the SMT interface from the native state crate. [Native State Transition](src/native.rs) / [Hub Requests](src/hub.rs) / [Native State Crate](../native-state/README.md)
- `l1` authenticates Fulu/Gloas Ethereum sources and execution anchors for the development Profile. `Finality::External` leaves the finality of a source to the caller and keeps only the association of its finalized header with an execution header. `bridge` handles bridge ABIs, message commitments, and Outbox Checkpoints. [L1 Sources](src/l1.rs) / [Bridge Commitments](src/bridge.rs)

Run `cargo test --locked -p metis-protocol` from the repository root to reproduce the shared Go/Rust cases for encoding, commitments, signed history, and source verification. [Shared Vectors](../../spec/testvectors) / [Signed Range Acceptance](../../docs/plans/m5.md#native-replay-of-a-signed-range)
