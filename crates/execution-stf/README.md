# `metis-execution-stf`

Independently replays execution-layer state transitions under the V1 Amsterdam rules using evm2 and authenticated Witness data. Full-block replay starts at the parent execution root. The transaction interval starts at the authenticated post-BeginBlock root. Both open the required accounts, storage and code and recompute the state root, receipts and gas. Full-block replay also checks the results against the execution header commitments. [Transaction Range Entry Point](src/lib.rs) / [Full-Block Range Acceptance](../../docs/plans/m0.md#m08-full-block-trading-interval-vector)

- `normal` replays the NORMAL execution path, including Hub code hash verification, the parent `L1Origin` projection, user transactions, principal withdrawals, and end-of-block Hub requests. After dequeue it credits the parent Sequencer beneficiary with the covered fixed reward and the parent Validator beneficiary with the actual bid. It then resolves deposits and key fees and synchronizes the changed Hub identities in ascending index order. The same sequence applies with an empty prefix. `origin` provides a separate entry point to check the `L1Origin` system call. [NORMAL](src/normal.rs) / [L1Origin](src/origin.rs)
- `replay` verifies the signed Record and Witness against the joint parent head, calls the protocol crate to advance CL, and recomputes EL for NORMAL. NO_REVEAL and INVALID_PAYLOAD advance CL and inherit the parent execution anchor. `RangeReplay` applies this process to contiguous signed history. It opens the actual parent EL header to recompute each Open’s execution time. CL-only results leave that EL cursor unchanged. A new L1 publication uses the successful attempt’s authentication version, while the parent projection keeps its original version. [Joint Replay](src/replay.rs) / [Native Protocol](../protocol/README.md)

For an invalid transaction, `replay::verify_signed` and `replay::verify_unsigned` expose the first failing transaction index and reason in `transaction_failure`. This diagnostic is derived locally from the original candidate and its witness. The signed decision carries the protocol predicate. Public journals bind it through commitments and have no separate predicate field.

An `IntervalAnchor` binds the network, protocol version and execution time from the authenticated NORMAL Open. The execution interval starts at its post-BeginBlock root. Replay checks the declared block timestamp and version against the anchor and approved schedule.

For native replay, `ReplaySchedule::client(network)` selects the registered release. For a State proof, verify the exact Witness prefix against the independent fourth public word with [`SettlementPublicValues::witness_schedule`](../da-blob/src/settlement.rs). For a single step pass it as `ReplayContext.schedule` to `replay::verify_unsigned`. For a range open `StateParent::from_witness_genesis` with the independently approved Genesis BlockID or `StateParent::from_approved` with the full approved parent and its CL, EL and publication openings. A cold restart must provide any reused UPDATE again. In exported JSONL, every UPDATE row carries its own `Source`, including repetitions on a warm cursor. `RangeReplay::into_state` selects the registered client plan and consumes the signed cursor.

`StateParent::batch` fixes the full Batch end and version. Advance once per unsigned record with that height’s Witness. Supply Header and ordered requests for NORMAL, candidate Header and requests for an execution hash or size penalty, and neither for an inherited execution without such a penalty. `seal_shard` returns the conditional post, initial and cumulative folds and the drained History set. Continue in place or use `resume` with the approved preceding output and matching parent. `finish_batch` permits another Batch only after sealing the last height. Only independent aggregation can establish the Signature, DA and History relations.

Pass the same verified prefix to `normal::Context.schedule` and to `execute_with_schedule` for transaction and Origin subproofs. It selects historical Hub decoders at enqueue time and every ordered EL transition since the parent execution, including activations during CL-only outcomes.

During signed replay, use `RangeReplay::take_history_facts` to collect the authenticated parent and all UPDATE candidates used during replay. This drains the fact set while retaining the replay cursor. The [settlement aggregator](../da-blob/src/settlement/aggregation.rs) checks the union across Batches against one shared History statement.

Run `cargo test --locked -p metis-execution-stf` from the repository root to verify replay results against the bundled range, signed archive, and settlement vectors. [Archive Replay Cases](tests/normal.rs) / [Signed Range Acceptance](../../docs/plans/m5.md#native-replay-of-a-signed-range)

## Reproduction

The [scheduled backlog check](../../docs/plans/m5.md#conditional-replay-from-installed-inputs) uses an isolated debug build with synthetic V2 and V3 rules. Run its command separately from the standard V1 tests. Regenerate the shared transitions with the [history refresh procedure](../../docs/development.md) after a Genesis change.

Run `cargo test --locked -p metis-execution-stf --test normal capacity_batch` with `METIS_CAPACITY_RUN` unset to verify both bundled two-Batch archives. Both use the current 254-bit packing. The tests verify the full Blob streams and transaction and event encodings, compare each decoded record with the signed source’s public projection, and use `advance_signed` to replay state through the accepted endpoints. Run `cargo test --locked -p metis-execution-stf --test normal request_histories -- --exact` for separate signed and unsigned state replay.

For a [live run](../../docs/development.md#da-packing-and-settlement-fixtures), set `RUN` to its export directory. Run `METIS_CAPACITY_RUN="$RUN" cargo test --locked -p metis-execution-stf --test normal` with the matching arguments below. Each live directory contains one scenario.

| Settlement scenario | Blob counts | Test arguments |
|---|---|---|
| `capacity-range 133` | 133 + 1 in one acceptance | `capacity_batch_133 -- --exact` |
| `capacity-range` | 256 + 1 in one acceptance | `capacity_batch -- --exact` |
| `capacity` | 256 and 1 in separate acceptances | `capacity_single_batch -- --ignored --exact` |

- Run `cargo test --release --locked -p metis-execution-stf --test normal request_histories` for archived joint replay. Executed transactions, the EIP-7928 block access list, receipt and withdrawal roots, request commitments, balances, state root and block hash must agree with the Go archive.
- Run `cargo test --release --locked -p metis-execution-stf --lib maximum_funded_prefix` to check the 17 individual calls against the captured pre- and post-roots. Credits are applied after dequeue and before the first deposit resolution.
- Run `cargo test --release --locked -p metis-execution-stf --lib maximum_identity_sync` to replay the 48-item call using the approved Hub code in the queue witness.

Unsigned replay is conditional on a matching authenticated Signature journal. These native Rust tests exercise the transition and its public commitments. The [proof integration gate](../../docs/design/da-settlement/proven-replay.md) covers the external prover and its approved program and key.
