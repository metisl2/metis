# `metis-da-fees`

Implements DA metering and unit pricing under the V1 protocol rules. The native protocol derives the DA unit price from parent-state fee parameters and authenticated L1 fees. The execution STF meters each transaction and applies that unit price. [Native Protocol](../protocol/README.md) / [Execution STF](../execution-stf/README.md)

- `meter` computes DA gas from the authenticated transaction envelope. It supports Legacy, EIP-2930, EIP-1559, and EIP-7702 and meters fixed units, calldata, access lists, and authorization lists.
- `price` weights the L1 execution base fee and Blob base fee, applies the rate, rounds up, and clamps the unit price to the configured bounds.

Run `cargo test --locked -p metis-da-fees` from the repository root to check the shared metering and price vectors. [Implementation](src/lib.rs) / [Main Specification Fee Section](../../docs/design/protocol/execution.md#37-independent-da-gas-prices-and-billing-objects) / [Shared Fee Vectors](../../spec/testvectors/da-fees.json)
