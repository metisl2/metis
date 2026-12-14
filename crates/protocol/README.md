# `metis-protocol`

Provides Rust types, canonical encodings, commitments, and validation rules for independent replay of the Metis native protocol. Core types cover network identity, Protocol and Execution Profiles, consensus and execution heights, block IDs, and signature domains. [Core Types](src/lib.rs) / [Height and Identity Acceptance](../../docs/plans/m1.md#m11-native-basic-type-validation)

- `normal`, `payload`, and the recovery types define signed Records, auctions, selection, Payload commitments, and recovery materials. They provide the checks required for replay. [Replay Record](src/normal.rs) / [Payload Commitment](src/payload.rs) / [Recovery Notice](src/signed_recovery.rs)
- `native` authenticates native state from the parent Witness, applies the signed result and Hub requests, and derives the successor CL root and the results of withdrawal and deposit processing. The authenticated configuration commits to all registered indices, the last assigned index, auction parameters, and five custody balances. The Witness includes all registered members and only the historical rows needed for the transition. Each member binds its permanent index to a KeyID in both directions. NORMAL emits principal withdrawals, direct reward amounts and recipients, deposit outcomes, and ordered Hub identity changes. CL-only outcomes preserve execution and bid balances. [Native State Transition](src/native.rs) / [Hub Requests](src/hub.rs) / [Native State Crate](../native-state/README.md)
- `l1` authenticates Fulu/Gloas Ethereum sources and execution anchors for the development Profile. `bridge` handles bridge ABIs, message commitments, and Outbox Checkpoints. [L1 Sources](src/l1.rs) / [Bridge Commitments](src/bridge.rs)

Run `cargo test --locked -p metis-protocol` from the repository root to reproduce the shared Go/Rust cases for encoding, commitments, signed history, and source verification. [Shared Vectors](../../spec/testvectors) / [Signed Range Acceptance](../../docs/plans/m5.md#native-replay-of-a-signed-range)

## Auction and replay checks

Run `node spec/testvectors/scripts/weighted-bids.mjs` to regenerate the [independent bid sets](../../spec/testvectors/weighted-bids.json). Run `cargo test --locked -p metis-protocol --test weighted_bids` to verify integer scores and tie ordering, including 64 valid offers with 63 comparisons. Only the winner appears in signed archives. Replay authenticates that winner against the parent membership, budget, key and Selection. Verification of the local optimum needs the complete frozen bid set.

Run `cargo test --release --locked -p metis-protocol --test consensus request_histories` for the independent CL model. The model reconstructs the registered set, current and historical role bindings, custody, pending key requests and principal queues. Each height must reproduce the signed CL root.
