# `metis-execution-stf`

Independently replays execution-layer state transitions for the Amsterdam development Profile using evm2 and authenticated Witness data. Both transaction-range and full-block replay open the required accounts, storage, and code from the parent execution root and recompute the state root, receipts, and gas. Full-block replay also checks the recomputed results against the execution header commitments. [Transaction Range Entry Point](src/lib.rs) / [Full-Block Range Acceptance](../../docs/plans/m0.md#m08-full-block-trading-interval-vector)

- `normal` replays the NORMAL execution path, including parent Hub runtime and layout authentication, the parent `L1Origin` projection, user transactions, principal withdrawals, and end-of-block Hub requests. After dequeue it credits the parent Sequencer beneficiary with the covered fixed reward and the parent Validator beneficiary with the actual bid. It then resolves deposits and key fees and synchronizes the changed Hub identities in ascending index order. The same sequence applies with an empty prefix. `origin` provides a separate entry point to check the `L1Origin` system call. [NORMAL](src/normal.rs) / [L1Origin](src/origin.rs)
- `replay` verifies the signed Record and Witness against the joint parent head, calls the protocol crate to advance CL, and recomputes EL for NORMAL. NO_REVEAL and INVALID_PAYLOAD advance CL and inherit the parent execution anchor. `RangeReplay` applies this process to contiguous signed history. [Joint Replay](src/replay.rs) / [Native Protocol](../protocol/README.md)

Run `cargo test --locked -p metis-execution-stf` from the repository root to verify replay results against the bundled range, signed archive, and settlement vectors. [Archive Replay Cases](tests/normal.rs) / [Signed Range Acceptance](../../docs/plans/m5.md#native-replay-of-a-signed-range)

## Reproduction

- Run `cargo test --release --locked -p metis-execution-stf --test normal request_histories` for archived joint replay. Executed transactions, the EIP-7928 block access list, receipt and withdrawal roots, request commitments, balances, state root and block hash must agree with the Go archive.
- Run `cargo test --release --locked -p metis-execution-stf --lib maximum_funded_prefix` to check the 17 individual calls against the captured pre- and post-roots. Credits are applied after dequeue and before the first deposit resolution.
- Run `cargo test --release --locked -p metis-execution-stf --lib maximum_identity_sync` to replay the 48-item call using the approved Hub code in the queue witness.

Unsigned replay is conditional on a matching authenticated Signature journal. These native Rust tests exercise the transition and its public commitments. The [proof integration gate](../../docs/design/da-settlement/proven-replay.md) covers the external prover and its approved program and key.
