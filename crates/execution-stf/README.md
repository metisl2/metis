# `metis-execution-stf`

Independently replays execution-layer state transitions under the V1 Amsterdam rules using evm2 and authenticated Witness data. Both transaction-range and full-block replay open the required accounts, storage, and code from the parent execution root and recompute the state root, receipts, and gas. Full-block replay also checks the recomputed results against the execution header commitments. [Transaction Range Entry Point](src/lib.rs) / [Full-Block Range Acceptance](../../docs/plans/m0.md#m08-full-block-trading-interval-vector)

- `normal` replays the NORMAL execution path, including Hub code hash verification, the parent `L1Origin` projection, user transactions, principal withdrawals, and end-of-block Hub requests. After dequeue it credits the parent Sequencer beneficiary with the covered fixed reward and the parent Validator beneficiary with the actual bid. It then resolves deposits and key fees and synchronizes the changed Hub identities in ascending index order. The same sequence applies with an empty prefix. `origin` provides a separate entry point to check the `L1Origin` system call. [NORMAL](src/normal.rs) / [L1Origin](src/origin.rs)
- [Transaction admission](src/admission.rs) is shared by NORMAL and the isolated predicate 6 trial. Use the complete original candidate and a Witness covering the prefix through the first fault. Leave the execution opening empty. Replay reports the index and reason locally, discards the trial and applies discipline to the original parent. Missing reads or a successful transaction list cannot justify the penalty.
- `replay` verifies the signed Record and Witness against the joint parent head, calls the protocol crate to advance CL, and recomputes EL for NORMAL. NO_REVEAL and INVALID_PAYLOAD advance CL and inherit the parent execution anchor. `RangeReplay` applies this process to contiguous signed history, starting at Genesis (`from_genesis`) or after an approved parent (`from_approved`). `open_parent` reads the parent of `from_approved` from openings; `OpenedParent::approve` binds the result to the BlockID the caller expects, and the caller must authenticate the full parent and network independently before `from_approved` consumes it. `open_parent` reads the openings against the parent's own roots: the common head from the parent's result header and the execution header that header names by hash, its published L1 source and the authentication version it was published under (the `L1_ANCHOR` leaf of the parent CL state), and the storage root of `L1Origin` and whether that source is already projected (the account and its latest record in the parent execution state, read in the layout of the version active at the parent's execution block). The result is consistent with its inputs and not yet approved. `OpenedParent::approve` compares its BlockID with the one the caller expects and takes the Outbox checkpoint, the chain ID and the execution Genesis height from the caller. A parent that has not projected its source is `Applied::Unprojected` at the start of a Batch; a caller that resumes a shard supplies the root of the projected source from the preceding shard, which `resume` checks. It opens the actual parent EL header to recompute each Open’s execution time. CL-only results leave that EL cursor unchanged. A new L1 publication uses the successful attempt’s authentication version, while the parent projection keeps its original version. [Joint Replay](src/replay.rs) / [Native Protocol](../protocol/README.md)

An `IntervalAnchor` binds the network, protocol version and execution time from the authenticated NORMAL Open. The execution interval starts at its post-BeginBlock root. Replay checks the declared block timestamp and version against the anchor and approved schedule.

For native replay, `ReplaySchedule::client(network)` selects the registered release. For a State proof, verify the exact Witness prefix against the independent fourth public word with [`SettlementPublicValues::witness_schedule`](../da-blob/src/settlement.rs). For a single step pass it as `ReplayContext.schedule` to `replay::verify_unsigned`. For a range open `StateParent::from_witness_genesis` with the independently approved Genesis BlockID or `StateParent::from_approved` with the full approved parent and its CL, EL and publication openings. A cold restart must provide any reused UPDATE again. `RangeReplay::into_state` selects the registered client plan and consumes the signed cursor.

`StateParent::batch` fixes the full Batch end and version. Advance once per unsigned record with that height’s Witness. Supply Header and ordered requests for NORMAL, candidate Header and requests for an execution hash or size penalty, and neither for an inherited execution without such a penalty. `seal_shard` returns the conditional post, initial and cumulative folds and the drained History set. Continue in place or use `resume` with the approved preceding output and matching parent. `finish_batch` permits another Batch only after sealing the last height. Only independent aggregation can establish the Signature, DA and History relations.

Pass the same verified prefix to `normal::Context.schedule` and to `execute_with_schedule` for transaction and Origin subproofs. It selects historical Hub decoders at enqueue time and every ordered EL transition since the parent execution, including activations during CL-only outcomes.

During signed replay, use `RangeReplay::take_history_facts` to collect the authenticated parent and all UPDATE candidates used during replay. This drains the fact set while retaining the replay cursor. The [settlement aggregator](../da-blob/src/settlement/aggregation.rs) checks the union across Batches against one shared History statement.

Run `cargo test --locked -p metis-execution-stf` from the repository root to verify replay results against the bundled range, signed archive, and settlement vectors. [Archive Replay Cases](tests/normal.rs) / [Signed Range Acceptance](../../docs/plans/m5.md#native-replay-of-a-signed-range)

## Reproduction

The [scheduled backlog check](../../docs/plans/m5.md#conditional-replay-from-installed-inputs) uses an isolated debug build with synthetic V2 and V3 rules. Run its command separately from the standard V1 tests. Regenerate the shared transitions with the [history refresh procedure](../../docs/development.md) after a Genesis change.

After [bootstrap](../../docs/development.md), run the two bundled replays separately. Each command must select and pass one test.

```sh
unset METIS_CAPACITY_RUN
for name in capacity_batch_133 capacity_batch; do
  bash tools/nextest.sh run --locked -p metis-execution-stf --test normal --no-tests=fail -- --exact "$name" || exit 1
done
```

Both use the current 254-bit packing. The tests verify the full Blob streams, transaction and event encodings, and signed and unsigned replay against the accepted endpoints.

For a [live run](../../docs/development.md#da-packing-and-settlement-fixtures), set `RUN` to its absolute export directory. Run `METIS_CAPACITY_RUN="$RUN" bash tools/nextest.sh run --locked -p metis-execution-stf --test normal --no-tests=fail` with the matching arguments below. Each live directory contains one scenario.

| Settlement scenario | Blob counts | Test arguments |
|---|---|---|
| `capacity-range 133` | 133 + 1 in one acceptance | `-- --exact capacity_batch_133` |
| `capacity-range` | 256 + 1 in one acceptance | `-- --exact capacity_batch` |
| `capacity` | 256 and 1 in separate acceptances | `--run-ignored=only -- --exact capacity_single_batch` |

- Run `cargo test --release --locked -p metis-execution-stf --test normal request_histories` for archived joint replay. Executed transactions, the EIP-7928 block access list, receipt and withdrawal roots, request commitments, balances, state root and block hash must agree with the Go archive.
- Run `bash tools/nextest.sh run --release --locked -p metis-execution-stf --lib --no-tests=fail -- --exact queue::maximum_funded_prefix` to check the 17 individual calls against the captured pre- and post-roots. Credits are applied after dequeue and before the first deposit resolution.
- Run `cargo test --release --locked -p metis-execution-stf --lib maximum_identity_sync` to replay the 48-item call using the approved Hub code in the queue witness.

Unsigned replay is conditional on a matching authenticated Signature journal. These native Rust tests exercise the transition and its public commitments. The [proof integration gate](../../docs/design/da-settlement/proven-replay.md) covers the external prover and its approved program and key.
