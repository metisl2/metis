# `metis-da-blob`

This crate authenticates complete Ethereum Blobs, recovers DA codec V1 Canonical Replay Records and verifies ordered range commitments for one to 64 Batches.

- [Blob authentication](src/lib.rs) recomputes the Ethereum KZG commitment to all 4,096 field elements with the standard trusted setup. It checks the resulting versioned hash at the assigned position, the two reserved high bits of each element and all [decoded padding](../../docs/design/da-settlement/publication.md#41-254-bit-blob-packing).
- [Stream recovery](src/manifest.rs) uses `visit_proven_stream` with the authenticated Published root at the original Batch parent. NONE and Zstd Segments decompress independently. Carry Published across Segments to locate each [conditional Anchor](../../docs/design/da-settlement/publication.md#35-conditional-l1anchor). The visitor receives the canonical unsigned input and optional UPDATE bytes. The caller authenticates the carrier and keeps visitor effects provisional until the complete stream and its evidence pass.
- [Batch replay](src/manifest.rs) checks BatchID, ordered Blob hashes against the Manifest’s Merkle root, exact extents, record continuity, execution times and versions, ReplayCommitment and AuthListCommitment. Supply one private `PublishedOpening` per Batch, including all-INHERIT Batches. `BatchManifest::bind_replay` uses the client schedule. With KZG enabled, a Guest passes the opening and the schedule from `SettlementPublicValues::witness_schedule` to `bind_replay_with`, `segment_public_values` or `pair::public_values`. A Guest that authenticates its own Blobs passes the opening and schedule to `bind_stream_with`, then calls `available` with the expected BatchID and ordered hashes. Keep visitor effects isolated until these checks succeed.
- [Settlement encoding](src/settlement.rs) binds the selected ProofConfigHash, schedule prefix, BatchCommitment, ordered replay fold and range publication commitment in words three through seven of the 896-byte journal. The 384-byte AcceptedRecord retains BatchCommitment, the actual ProofConfigHash and the post anchor for historical AcceptedID verification.
- [Aggregation](src/settlement/aggregation.rs) checks one ordered State, DA and Signature triple per Batch followed by one shared History proof over the union of the State facts. Authenticate each child proof and its program route before relying on its public fields. The caller supplies the trusted deployment, approved program table, protocol schedule and registered checkpoint version.

`BatchManifest` keeps the codec, stream length, heights and execution times separate. In its 256-byte ABI, bytes `[32,52)` are zero, `[52,56)` hold the big-endian uint32 codec and `[56,64)` hold the big-endian uint64 length. Bytes `[96,128)` contain four big-endian uint64 values in order, first height, last height, first Open execution time and last Open execution time. Hash the first seven words under `METIS_BATCH_METADATA_V1`, then hash that digest and the last word under `METIS_BATCH_V2`. The [boundary vectors](../../spec/testvectors/da/manifest-abi.json) cover integer widths, padding and field order.

## Reproduction

Reconstruct the Manifest root from groups of six ordered versioned hashes including a short final group. Publication proofs open one group using up to six siblings in leaf-to-root order. Archived registration values are the raw 256-byte Manifest. Replay checks exact group extents and Blob gas against the frozen calls.

Run `cargo test --locked -p metis-da-blob` from the repository root to check the [shared DA vectors](../../spec/testvectors/da). For a development settlement export, run the following command with its JSON inputs and the concatenated full Blobs in Batch and position order.

```sh
cargo run --locked -p metis-da-blob --bin verify-da -- name.inputs.json name.blobs
```

Compare the emitted JSON with the approved network, ordered publication bitmaps and settlement journal. Missing or extra bytes, inconsistent endpoints, incorrect KZG commitments and mismatched folds fail the command. This native check covers DA inputs. The [proof specification](../../docs/design/da-settlement/proof.md) describes the additional State, Signature, History and production proof requirements.
