# `metis-da-blob`

Processes Ethereum Blobs carrying Canonical Replay Records under the development Profile. Given a frozen Batch Manifest and Blobs in position order, this crate recovers the Record byte stream, verifies the order within the batch and the Replay Commitment, and computes the `(z, y)` values for Ethereum KZG Opening verification for each Blob.

- `Position::bind` computes the Opening evaluation point and value from the Blob bytes and checks the field element layout and padding. `decode_segment` decodes NONE or Zstd Segments within resource limits. [Blob Binding and Segment Decoding](src/lib.rs)
- `BatchManifest::bind_replay` checks the BatchID, ordered versioned-hash index against the Manifest’s Blob Merkle root, carrier length, record continuity, ReplayCommitment and AuthListCommitment. Callers verify each returned KZG evaluation claim against the versioned hash at the corresponding position. [Manifest and ReplayAccumulator](src/manifest.rs)
- `settlement` defines the development settlement `StateAnchor`, `SettlementPublicValues`, `AcceptedID`, and Opening digest for range settlement and independent Accepted record verification. [Settlement ABI](src/settlement.rs)

Run `cargo test --locked -p metis-da-blob` from the repository root to check Segment public values, batch recovery, and settlement encoding against shared vectors. [DA / ZK Specification](../../docs/design/da-settlement/README.md) / [Shared DA Vectors](../../spec/testvectors/da)
