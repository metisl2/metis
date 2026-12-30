# Persistent KV and CL/EL Storage Design

This document describes the custom persistent KV data in each database in the repository. The key layout helps explain the local databases and recovery procedures. The relevant specifications define protocol state keys, roots, signatures, and network encodings. The contracts specification defines Solidity slots, and the Executor specification defines the paths for objects the Executor publishes. [Main Specification §8.2](../docs/design/protocol/node.md#82-cross-domain-atomic-storage-and-local-state-progress) / [Contract Specification](../docs/design/contracts/README.md) / [Executor Static Objects](../docs/design/executor/indexing.md#develop-static-object-encoding)

## Node Databases and geth Reuse

| Path in the node data directory | Content | Source Code |
| --- | --- | --- |
| `genesis/cl` | CL history database. Pebble v2 stores the Genesis preimages, signed history, Witness data, CommonHead, recovery records, and Metis indexes. | [Genesis](../genesis/build.go) / [Node Database Opening](../node/node.go) |
| `genesis/el` | EL history database. geth `rawdb` stores the Genesis configuration, execution headers and bodies, raw receipts, BAL, contract code, canonical chain mappings, execution head pointers, and transaction indexes. geth FilterMaps maintains a derived log search index in the same database. | [Execution Genesis](../genesis/nonzero.go) / [Block Installation](execution.go) / [Log Index](../node/log_index.go) / [Transaction Index Retention](../node/retention.go) |
| `genesis/<state directory>/kv` | Rotatable state database. geth PathDB stores the path-based MPT, flat state, and historical read indexes. Metis stores native CL snapshots under `native/` in the same Pebble instance. | [PathDB Opening](state.go) / [Native Snapshot](../node/witness.go) |
| `genesis/<state directory>/ancient` | geth state diff and trie node history freezers serve historical state and proofs. | [State Directory and Freezers](state.go) |
| `signer` | Separate signer log used by node roles. It persists signing intents, signature responses, and records of bids and receipts. Signing obligations survive node state recovery and rotation. | [Node Role Assembly](../internal/noderun/run.go) / [Signer](../signer/signer.go) |

The node starts with `genesis/state`. After state rotation, `metis/state-generation` in the CL database selects a `genesis/state-checkpoint-*` directory. Both history databases persist across rotations. Keeping them separate from the state directory allows state reclamation to preserve signed records, execution blocks, and receipts. Execution state and history reuse the geth v1.17.12 keys and encodings, maintained by `rawdb`, `triedb`, `pathdb`, and `filtermaps`. The node enables only the state-related freezers. The geth chain history freezer expects contiguous history starting at height zero. Metis supports starting from Genesis at a nonzero E or from a snapshot with limited history, so it manages execution block history through `rawdb`. FilterMaps builds from the locally available receipt range and updates its target with CommonHead. Log queries outside index coverage scan receipts in the same view. [Pinned Dependency](../go.mod) / [geth Key Definitions](https://github.com/ethereum/go-ethereum/blob/v1.17.12/core/rawdb/schema.go) / [geth freezer](https://github.com/ethereum/go-ethereum/blob/v1.17.12/core/rawdb/ancient_scheme.go) / [geth PathDB](https://github.com/ethereum/go-ethereum/tree/v1.17.12/triedb/pathdb) / [geth FilterMaps](https://github.com/ethereum/go-ethereum/tree/v1.17.12/core/filtermaps) / [Retention Policy](../node/state_rotation.go)

The [Metis geth fork](https://github.com/metisl2/go-ethereum/commit/e9e3c4c163480ecb11df6053d34657f7f6cc7532) applies `NoHistoryIndexDelay` before the first indexing heartbeat. Before committing a new state root, the [installer](../node/node.go) still waits for the [historical state and trie node readers](state.go) to become ready.

CL height H counts native results. EL height E is the actual execution block height. Metis stores raw execution requests, historical DA unit prices, and Vault fund flows in CL from verified joint transitions and links them to geth blocks by execution block hash. This supports recovering the requests, historical fee parameters, and fund flows for each inclusion block and allows multiple CL heights to inherit one execution anchor. EL block headers store the standard request commitment. geth defines the EL history database keys. [Execution History Access](execution.go) / [Vault Funding Flow](../chainview/vault.go)

### Joint Installation, Recovery, and Reads

1. Verify the signed Record, replay the transition, and write and sync the original Record as `pending` together with the replay-derived execution state root in CL. For NORMAL, commit geth state. Sync EL contract code before state paths reference it, then batch and sync the execution block, receipts, BAL, indexes, and head pointers in EL using geth formats. Consensus-only results verify and inherit the parent execution anchor and write only CL data, including the native snapshot in the shared state database.
2. Sync the new native snapshot in the state database and the CL history archive. Check the installed execution head and state, then commit `common-head`, the `commit/` height entry, and source indexes committed with the head in one CL batch. Clear `pending`, `pending-execution-root` and the applicable next-header observation in that batch, then sync the CL database. Publish the complete in-memory CommonHead and native state handle together. This durability order establishes joint visibility across the databases.
3. On restart, rebuild from Genesis or the state baseline to the durable CommonHead. If `pending` exists, finish installation idempotently from the original signed bytes. If PathDB is ahead, require the published parent and the pending execution root to match the recovery record. Replay from the historical parent and reuse the durable successor only when its root matches the re-executed block. A staged evidence range uses the last synced height as its parent and checks the entire replayed Head against the next staged step. Startup fails if the parent is unavailable or the outstanding installation cannot account for the durable state.
4. Each RPC request pins one published view. H bounds consensus history and E bounds canonical execution history. During installation, reads can still use the previous view. Successor blocks already persisted in EL become visible only after joint publication. The settlement index reports observed Accepted records and projects authenticated Safe and Finalized Accepted records onto installed history.

[Installation and Restart](../node/node.go) / [CL Batches and Synchronization](archive.go) / [Pinned RPC View](../docs/design/protocol/node.md#822-report-local-state-and-external-settlement-progress-separately) / [M2 / T12 Interruption Recovery and Common Visibility Evidence](../docs/plans/m2.md#acceptance-evidence)

## Key Encoding

In the tables, `+` denotes byte concatenation, double quotes enclose literal ASCII bytes, and slashes take a byte only inside literals. `BE64`, `BE32`, `LE64`, and `LE16` denote fixed-width unsigned integers in the indicated byte order. `u8` takes one byte. Hashes, roots, IDs, source domains, and other fixed-length fields are stored directly as 32 bytes, and addresses as 20 bytes. `hex(x)` denotes lowercase hexadecimal text with a `0x` prefix, `dec(x)` denotes decimal text, and `dec20(x)` pads decimal text with leading zeros to 20 digits. `SSZ(T)`, `RLP(T)`, and `JSON(T)` denote the serialized bytes of the corresponding type.

### CL History Database / `genesis/cl`

| Key Bytes | Value Encoding and Use | Source Code |
| --- | --- | --- |
| `"genesis"` | `JSON(genesis.Commitments)`. Stores the Genesis dual roots, BlockID, and execution block hash for verification at startup. | [Genesis](../genesis/build.go) |
| `StateKey` | 32-byte native SMT path `Keccak256(pad32("METIS_STATE_KEY") + NetworkInstanceID + LE16(namespace) + logicalKey)`. `pad32` pads with zeros on the right. The value is the SSZ preimage of its Genesis type. Genesis construction and verification read and write these values individually. | [Genesis Preimage](../genesis/native.go) / [Tree path and domain](../state/tree.go) |
| `"public-key/" + NetworkInstanceID + KeyID` | Raw canonical public key. Install authenticated keys from Genesis, admitted Sidecars, verified NORMAL, and authenticated snapshots. At read time the caller supplies the historical algorithm and the store recomputes the KeyID. | [Public-key store](public_keys.go) |
| `"key-reveal-pop/" + NetworkInstanceID + LE64(sequence) + LE16(algorithm) + KeyID + PoPCommitment` | `LE64(H) + raw PoP`. A verified NORMAL appends the row to its CL archive batch. Reads check the exact PoP commitment and the published height. The PublicKeyStore supplies the matching key separately. | [PoP archive](public_keys.go) / [Archive batch](../node/node.go) |
| `"common-head"` | `SSZ(protocol.Head)`, containing H, E, Time, BlockID, ConsensusRoot, ExecutionHash, and ExecutionRoot. Published during joint installation and verified at startup. | [Archive](archive.go) / [Head](../protocol/auction.go) |
| `"pending-execution-root"` | Verified successor execution state root, written and cleared atomically with the pending Record. Identifies a durable PathDB successor during crash recovery. | [Recovery](../node/node.go) |
| `"pending"` | Verified canonical SSZ Record bytes. Synced before installation and removed after successful publication. Restart reads the same bytes. | [Archive](archive.go) / [Recovery](../node/node.go) |
| `"commit/" + BE64(H)` | 32-byte `BlockID` at H. Written during joint publication. Reads identify the installed result and allow comparison against replay. | [Archive](archive.go) / [Install](../node/node.go) |
| `"replay/" + BE64(H)` | Canonical SSZ ReplayRecord for every installed height. | [History reads](../chainview/history.go) |
| `"sig-sidecar/" + BE64(H)` | RecordHash, ordered native signatures and historical role algorithm selectors. NORMAL reveal openings use the Candidate references into the public-key and PoP stores. Fault records retain their exact detached witnesses. | [Signed reconstruction](replay.go) |
| `"accepted-replay/" + BE64(H)` | RecordHash for a height installed through the authenticated Accepted replay workflow. | [Finalized replay](../node/finalized_replay.go) |
| `"signature-artifact/" + ArtifactID` | Canonical SSZ proof verified against the entire historical journal. | [Range installation](../node/signature_range.go) |
| `"signature-replay/" + BE64(H)`, `"finalized-replay-ref/" + BE64(H)` | ArtifactID or AcceptedID followed by the canonical RecordHash for a range-installed height. | [Verified replay](../node/finalized_replay.go) |
| `"installed-finality/" + AcceptedID`, `"finalized-manifest/" + BatchCommitment` | JSON certificate with the verified route, Accepted endpoint, registration and ordered Manifests. The serving key stores their concatenated 256-byte ABI encodings. | [Range installation](../node/signature_range.go) |
| `"signature-coverage/" + BE64(H)`, `"finalized-coverage/" + BE64(H)` | SSZ full interval and ArtifactID or BatchCommitment for public history discovery. | [Range installation](../node/signature_range.go) |
| `"metis/pending-evidence-step/" + BE64(H)` | Private JSON replay step with the record, source, resulting head and Outbox. Rows without a synced intent are discarded on restart. | [Range staging](../node/signature_range.go) |
| `"metis/pending-evidence-range"`, `"metis/pending-evidence-height"` | Verified installation intent and last prepared height as BE64. The final write deletes the intent, cursor and staged steps together and publishes one Common Head for the whole interval. | [Range recovery](../node/signature_range.go) |
| `"live-header-receipt/" + BE64(H) + Keccak256(signedHeaderSSZ)` | First authenticated local arrival as BE64 Unix nanoseconds, or a single zero byte when the first receipt time was unavailable. Live observation and replay installation sync this evidence first. Repeated signed bytes reuse it across restart. | [Local receipts](archive.go) |
| `"observed-next-header"` | `SSZ(protocol.SignedHeader)`. The first authenticated header at the next height, used for conflict detection and restart recovery. This includes a header from an authenticated Record awaiting reconciliation with an unsigned local duty, even if the separate public key row is missing. Cleared when that height is installed. | [Archive](archive.go) / [Head Observation](../node/history.go) |
| `"conflicting-signed-result"` | Original conflict evidence. Signing conflicts retain the SSZ Record or SignedHeader. For signer reconciliation, the local decision evidence also retains the conflicting result bytes, available signing slots and any authenticated delivery authorization, including a winner’s received Open and Selection signatures. Source and settlement conflicts store the corresponding History or SettlementView as JSON. Startup checks this entry to restore the safety halt. Offline replay preserves conflicts in the previous installed generation. A fresh destination with no installed generation retains the evidence in `.da-replay-conflict` and refuses startup. | [Archive](archive.go) / [Signing Conflict](../node/history.go) / [Source](../node/source.go) / [Settlement](../node/settlement.go) |
| `"witness/" + BE64(H)` | The whole Witness if at most 8 MiB, or segment 0 otherwise. The whole Witness is `RLP(witness)`, containing the parent Head, native values, SMT Frontier, and geth execution Witness. | [Segmentation](archive.go) / [Witness Encoding](../node/witness.go) |
| `"witness/" + BE64(H) + BE64(part)`, `part ≥ 1` | Subsequent raw byte segments, with a maximum size of 8 MiB per segment, are concatenated using zero-based segment numbers. | [Segmentation](archive.go) |
| `"witness/" + BE64(H) + "i"` | `BE64(total byte length) + Keccak256(complete Witness)`. Written only for segmented Witnesses to determine segment boundaries and verify the original bytes. | [Segmentation](archive.go) |
| `"metis/witness-prune-progress"` | `JSON(WitnessPruneProgress)`. Stores Genesis and the contiguous pruning endpoint in the same batch that deletes the first segment, index, and subsequent segments. Public pruning records both verified Archive cursors. A signing node can persist its local Witness eviction cursor with an absent Archives field. | [Pruning Batch](archive.go) / [Dual Archive Cursors](../node/witness_prune.go) |
| `"metis/finalized-snapshot"` | `JSON(durableSnapshot)`, containing the snapshot baseline and trust material that determine the history boundary when starting from a snapshot. | [Snapshot Installation](../node/snapshot.go) |
| `"metis/state-generation"` | `JSON(stateGeneration)`. Stores the current state directory name and the authenticated snapshot baseline. Startup uses it to open the state database after rotation. | [State Rotation](../node/state_rotation.go) |
| `"metis/state-accepted/commit/" + BE64(H)` | 32-byte `AcceptedID`, published in the same batch as the state directory selection. Used to verify the settlement identity of the rotated checkpoint. | [State Rotation](../node/state_rotation.go) / [Settlement Verification](../node/settlement.go) |
| `"l1-input/" + anchorRoot` | `SSZ(anchorValue)`, the canonical signing preimage of the L1 Anchor. Retrieved by root to verify and construct public Open messages. | [Source Storage](source.go) / [Anchor Encoding](../genesis/build.go) |
| `"l1-history/" + parentRoot + childRoot` | `JSON(l1source.History)`, the original history evidence from the authenticated parent source to the observed successor. | [Source Storage](source.go) / [Source Import](../node/source.go) |
| `"l1-history-ref/" + parentRoot + childRoot` | Full key bytes of the target `l1-history/` entry. Advancing the source can let the new parent reuse verified evidence while the roots in the target key retain their original values. | [Source Storage](source.go) |
| `"l1-proposal/" + parentRoot` | 32-byte Anchor root of the preferred observation under the current parent source. Used for the next proposal, conflict checks within the same interval, and resuming source capture. | [Source Storage](source.go) / [Source Selection](../node/source.go) |
| `"l1-published-slot/" + BE64(beaconSlot)` | Full key bytes of the target `l1-history/` entry. Select the first published endpoint at or after the queried slot and read the evidence covering that slot. | [Source Storage](source.go) / [Historical Verification](../node/source.go) |
| `"l1-rolling-history/" + record key` | JSON records for the embedded collector's authority, cursor, checkpoints and rolling evidence. The same namespace holds candidate indexes, signing pins, delayed observations and verified conflicts. | [L1 Rolling Archive](../l1source/archive.go) |
| `"replay-source/" + parentRoot + childRoot` | `JSON(l1source.History)`, replay evidence for an installed source change, reused by parent and child roots. | [Source Storage](source.go) / [Common Archive](../node/node.go) |
| `"record-source/" + BE64(H)` | Full key bytes of the target `replay-source/` entry. Written only when the source root changes and retrieved by H during archive export. | [Archive Read](archive.go) / [Common Archive](../node/node.go) |
| `"metis/requests/" + executionHash` | `RLP([][]byte)`, the original execution request bytes. NORMAL writes these requests, and a snapshot can install the requests the Outbox needs. Reads check the canonical execution chain and published E. | [Execution Archive](execution.go) / [Snapshot Installation](../node/snapshot.go) |
| `"metis/da-price/" + executionHash` | `BE64(historical DA unit price)`. Written for NORMAL blocks with transactions and used for historical receipts and fund flow accounting. | [Execution Archive](execution.go) |
| `"vault-flow/" + executionHash` | `RLP(execution.VaultFlows)`. Archived when installing NORMAL. Queries recompute missing entries from authenticated history. | [Common Archive](../node/node.go) / [Fund Flow Index](../chainview/vault.go) |

### Shared State Database / `genesis/<state directory>/kv`

| Key Bytes | Value Encoding and Use | Source Code |
| --- | --- | --- |
| `"native/" + consensusRoot` | `RLP(nativeSnapshot)`, containing a list of RLP bytes for the native configuration and ordered members, plus the SMT Frontier. Written at installation and rotation. Open and verify historical native state by CL root. | [Key](archive.go) / [Snapshot Encoding](../node/witness.go) / [Historical Reads](../node/node.go) |

### Independent Signer Log / `signer`

The signing-slot key starts with `u8(purpose) + BE64(H) + scope`. Each scope field is `BE64`, concatenated in table order. Within a slot, `0x00` stores the intent as `requestID[32] + LE64(body byte count) + SSZ(body) + original recovery material`. The request ID commits the network-bound KeyID and signing digest. `0x01` stores the original algorithm-specific signature bytes up to the native signature limit. For a newly reserved remote Selection, `0x02` is an empty value that proves it is unsigned when the global dispatch record is absent. Successful remote completion, local retry and atomic closure clear this evidence. Sync the intent before signing. On restart, use the same slot to restore the original input or retrieve the signature. [Signing Slot](signing.go) / [Signing Process](../signer/signer.go)

| Purpose Byte | scope | SSZ signing object | Recovery Material | Source Code |
| --- | --- | --- | --- | --- |
| `0x01` Open | `attempt` | `Open` | Original public L1 PublicationPlan bytes. | [Signing Purpose IDs](../protocol/signing.go) / [Signing Call Site](../node/auction.go) |
| `0x02` Bid | `attempt + quoteGwei` | `Bid` | Original `CandidateDelivery` bytes, including detached witnesses. All quote revisions share the stored Open and public plan for their Attempt. | [Signing Call Site](../consensus/auction.go) / [Quote Iteration](signing.go) |
| `0x03` Selection | Empty | `Selection` | SSZ Record used for recovery. | [Signing Call Site](../node/auction.go) |
| `0x04` Result | Empty | `ResultHeader` | SSZ ResultMaterials containing the durable delivery authorization and exact unsigned Record with witnesses. All result types share one signing obligation at H. | [Signing Call Site](../node/auction.go) |
| `0x05` Notice | `recoveryRound` | `RecoveryNotice` | Empty. | [Signing Call Site](../consensus/recovery.go) |

The table entry `deliveryKey` is expanded to `"received/" + BE64(H) + 0x03 + BE64(recoveryRound)`, where `0x03` corresponds to `SelectionSigning`. In the table, `gatewayBytes` represents the original bytes of the relay `peer.ID`.

The CL database stores the strongest authenticated next-height auction observation at `observed-next-auction` as an SSZ `PublicAuction`. This includes a direct SignedOpen received before its plan and a signed Selection admitted for delivery without a public announcement. A repeated Open cannot replace its Selection. Check the stored Open and delivery authorizations against the installed schedule at their execution times before deciding a conflict. A version mismatch preserves the observation and blocks progress without writing a conflict marker. Resuming production requires a matching local signing journal. Signed imports and verified ranges compare the observation before atomically deleting it with the new CommonHead. Incomplete or unverified ranges leave it in place. A conflict retains the previous head and evidence.

The CL database also uses the delivery authorization key layout to retain authenticated Notices and their signed Open and Selection. These local observations survive installation and restart, including Notices produced locally or received over direct delivery. Signed history export, unsigned Replay and proof inputs omit this journal.

| Key Bytes | Value Encoding and Use | Source Code |
| --- | --- | --- |
| `"pending-remote-signing"` | `LE64(slot key length) + slot key without suffix + requestID[32] + optional withheld signature`. Sync before remote dispatch. On success, the same batch writes the slot response and clears this key. A retained entry fences further signing and Attempt closure across operator restart. | [Signing Slot](signing.go) |
| `"attempt/" + BE64(H)` | `BE64(activeAttempt)`. Persists the current auction round. Advancing through the signing workflow can delete a Selection intent confirmed to be unsigned in the same batch. | [Auction Log](auction.go) |
| `"bid-open/" + BE64(H) + BE64(attempt)` | `SSZ(BidOpen{Open, Plan})` with the original Open and both public L1 anchor preimages. The Sequencer writes these bytes atomically with the first Bid intent. Every quote at the same Attempt must match. Recovery checks each outstanding Attempt at its own execution time against the installed schedule before signing. A conflict retains the original evidence. Journal retirement removes the row with its reconciled Bids. | [Signing Slot](signing.go) / [Recovery](../signer/signer.go) |
| `"bids/" + BE64(H) + BE64(attempt) + BE64(sequence)` | `SSZ(BidReceipt{At, Bid, Peer})`. Iterate by receipt sequence. | [Auction Log](auction.go) |
| `"bid-work/" + BE64(H) + BE64(attempt) + BE64(memberIndex)` | `BE64(used)`. Written atomically with each distinct receipt. Restores the used proposal quota after signer restart. | [Auction Log](auction.go) |
| `"delivery-authorization/" + BE64(H) + BE64(^recoveryRound)` | `SSZ(protocol.DeliveryAuthorization)`. Complementing the uint64 round puts the highest round first in prefix iteration. | [Delivery Authorization](authorization.go) |
| `"prepared-delivery/" + BE64(H)` | `LE64(local observation time) + SSZ(CandidateDelivery)`. The receiver stages input it already has that has yet to be recorded in an effective delivery round. | [Delivery Log](delivery.go) |
| `deliveryKey` | `LE64(local observation time) + kind[1] + LE64(payload bytes) + payload`. Kind 1 requires a nonempty SSZ CandidateDelivery. Kinds 2 (local absence) and 3 (Direct absence) require zero bytes. The declared length must match exactly. A missing key means the round left no receipt. Untagged receipts are invalid. | [Delivery Log](delivery.go) |
| `"circuit-start/" + deliveryKey` | `SSZ({Auction, Selection, Recovery, At})`. Records the beginning of the service window so restart can identify interrupted windows. | [Delivery Log](delivery.go) |
| `"circuit/" + deliveryKey` | `SSZ(CircuitJudgment)`. Stores evidence of an empty window bound to the signing obligation, committed in the same batch as the empty receipt. | [Delivery Log](delivery.go) |
| `"circuit-transmission/" + deliveryKey + gatewayBytes` | SSZ-encoded time of first transmission, counts of transmissions and interruptions, and latest `CircuitWindow`. Records transmission attempts per relay. | [Delivery Log](delivery.go) / [Timing Structure](../protocol/delivery_window.go) / [Relay Identifier](../p2p/delivery.go) |

### Settlement observations

The node opens Pebble at `<data-dir>/l1-settlement` with its approved route and Ethereum fork settings. The [publication index](../internal/l1sync/da_index.go) uses the following derived keys.

| Key | Contents |
| --- | --- |
| `da/head` | Local Genesis, network, instance, complete installed Head and finalized execution observation or AcceptedID |
| `da/work` | Prefix BlockID, candidate count, inclusive main cursor, fixed repair target, progress and optional BatchID lookup |
| `da/batch/` + BatchID | Latest L1 discovery block while awaiting registration or a complete proof, plus the Manifest, proof work, authenticated coverage and matched local endpoint when available |

The single worker commits changed rows, progress and Head in one batch and syncs before publication. Restart validates the domain and installed Head before serving. Missing work or a count mismatch discards the suffix and reopens the inclusive scan at the valid prefix. An invalid prefix also invalidates its cursors. A lower installation never truncates a prior Batch. A pending interval must match the installed lineage before reuse. Only candidates ending at or below the prefix can be removed solely on height.

An interrupted publication retries the committed endpoint before further DA log or proof queries. A completed BatchID search can drop an unresolved lookup hint. A full repair sweep retires unresolved hints through its fixed target and keeps hints from later blocks. An authenticated zero bitmap retires a candidate once the proof covers its latest discovery block. Known nonzero partial publications remain available for later events or repair. A failed proof group persists its split into individual requests. Retry timers are process-local.

This local cache is trusted after verification. It cannot supply an external proof. Rebuilding it preserves `route`, `final:`, `proof:` and finality conflict evidence. Retain the original DA archive and Settlement evidence independently.

### DA Preparation Archive / Directory Opened by `da.OpenArchive`

| Key Bytes | Value Encoding and Use | Source Code |
| --- | --- | --- |
| `"deployment"` | The 32-byte Metis NetworkInstanceID shared by all tasks in this archive. | [Archive](../da/archive.go) |
| `"active"` | `JSON(collection)`, containing the parent, target, end height, start time, deadline and compression settings for recovery after interruption. | [Collect](../da/collect.go) |
| `"r" + BE64(H)` | Original signed Record being collected. Synced with `active` and cleared after publishing the prepared job. | [Collect](../da/collect.go) / [Archive](../da/archive.go) |
| `"c" + batchID` | One byte recording the original Builder compression preference. `0` forces NONE and `1` allows Zstd. NONE can still win on size. Keep this value across duplicate freezes and use it for exact repair. | [Archive](../da/archive.go) |
| `"sealing"` | `JSON(pendingFreeze)`, containing the Prepared Batch, target, `Compress` and `KeepSelection`. `Compress` must match the stored original preference. `KeepSelection` preserves the previous target-specific task while retaining custody of the locally sealed replacement. | [Archive](../da/archive.go) |
| `"b" + batchID + BE32(blobIndex)` | 131,072 raw Blob bytes, indexed from zero. Written when frozen and read by batch and shard when preparing submission material. | [Archive](../da/archive.go) |
| `"m" + batchID` | `JSON(Prepared)`, contains the batch metadata for the locally published read API. | [Archive](../da/archive.go) |
| `"s" + BE64(startH)` | 32-byte `BatchID` of the selected prepared batch for the given starting height. | [Archive](../da/archive.go) |
| `"t" + BE64(startH) + targetKey` | Selected 32-byte BatchID for this destination and start height. | [Archive](../da/archive.go) |
| `"u" + batchID + targetKey` | Empty while this target retains the Prepared witness. A 32-byte AcceptedID records its release. | [Prepared custody](../da/input_retirement.go) |
| `"sequence"` | `BE64(seq)`, the last allocated local publication sequence number. | [Archive](../da/archive.go) |
| `"l" + BE64(seq)` | 32-byte `BatchID`. Consumers resume reading pages in local publication order. | [Archive](../da/archive.go) |

Sync the intent, Blobs, compression preference and pinned inputs together. The live writer compares the exact serialized intent and Blob bytes after sync. Writable reopen reads the durable intent and verifies the ordered Blob hashes. Both paths check the preference and pinned inputs before one write publishes metadata, pagination, the general starting point and custody, updates the target selection when allowed and clears the collected Records, `active` and `sealing`. Readback failure stops collection until writable reopen. [Archive Publication](../da/archive.go)

### DA submission journal

The Builder and Publisher share the [target encoding](../spec/da-proven-replay.json). Join the decimal Ethereum chain ID, Ethereum genesis hash, checksummed Settlement proxy address and SettlementInstanceID with `/` to form `targetKey`. Use geth `Hex()` for the hashes and address. A new proof route or later schedule entry preserves the same target and the original BatchID.

The [account journal](#executor-scheduling-database-and-transaction-log) owns the sender nonce across all targets. Each publication observation uses `publication/<network>/<targetKey>/<batchID>/group/<three-digit zero-padded decimal group index>` under `task/` and, while active, `watch/`. The shared `task/batch-index/<BatchID.Hex()>` record holds the immutable ordered hash array. Persist it before committing dependent watches. Each observation references the validated Batch index and tracks its group, carriers and local signing rounds. The [publication intent](../txmanager/policy.go) binds the authorization, network, target, BatchID, offset and ordered list of Blob commitments. The nonce record owns all signing requests, sidecars, reservations and charges for that interval.

Persist provisional ownership of a group before signing. Adopt a nonce only for an exact match of the network, target, BatchID, derived offset and all ordered group hashes. Otherwise preserve the previous round. Retirement writes the detached group, watch, retired digests and nonce release atomically. One peer carrier must cover the complete group. Its inclusion alone never releases the local reservation. Check the frozen transaction and its sidecar before replay. [Publication observation](../internal/dapublisher/status.go) and [account recovery](../internal/dapublisher/account.go) reconcile canonical inclusion and nonce ownership independently.

### Executor Index Database / Directory Opened by `indexer.Open`

The tree index uses a 32-byte SourceDomain ID for `sourceDomain`. On the Metis→Ethereum path, `sourceHeight` is Metis H. On the Ethereum→Metis path, it is the Ethereum execution block height. Each side advances its position with its processed block materials and derived indexes. [Metis Index](../executor/indexer/index.go) / [Ethereum Index](../executor/indexer/ethereum.go)

| Key Bytes | Value Encoding and Use | Source Code |
| --- | --- | --- |
| `"m2e/cursor"` | `JSON(position)`, containing the Metis Snapshot and IMT Frontier for resuming indexing. | [Metis Index](../executor/indexer/index.go) |
| `"m2e/height/" + BE64(H)` | `JSON(Snapshot)`, storing the CommonHead, Outbox checkpoint, and RootIdentity at H. | [Metis Index](../executor/indexer/index.go) |
| `"m2e/block/" + executionHash` | `RLP({Header, Receipts, Transactions, Requests})`, storing authenticated Metis execution materials. Receipts, transactions, and requests retain their original bytes. | [Metis Index](../executor/indexer/index.go) |
| `"e2m/cursor"` | `JSON(ethereumPosition)`, containing EthereumSnapshot, Genesis, finalized source, and IMT Frontier. | [Ethereum Index](../executor/indexer/ethereum.go) |
| `"e2m/height/" + BE64(ethereumNumber)` | `JSON(EthereumSnapshot)`, used to select the historical Outbox anchor based on height. | [Ethereum Index](../executor/indexer/ethereum.go) |
| `"e2m/block/" + ethereumHash` | `JSON(ethereumBlock)`, storing the authenticated Ethereum execution header, receipts, required transactions, and contract proof material. | [Ethereum Index](../executor/indexer/ethereum.go) |
| `"e2m/finality/" + ethereumHash` | `JSON(l1source.History)`, storing Ethereum finalized history evidence by execution block hash at the authenticated endpoint. | [Ethereum Index](../executor/indexer/ethereum.go) |
| `"e2m/opening/" + sourceDomain + BE64(epoch) + ethereumHash` | `JSON(HubOpening)`, caching authenticated Hub root opening material at that historical anchor. | [Historical Root Opening](../executor/indexer/opening.go) |
| `"tree/epoch/" + sourceDomain + BE64(epoch) + BE64(sourceHeight)` | `JSON(bridge.RootIdentity)`, storing the Epoch’s append result at the specified height for historical root queries. | [Tree Index](../executor/indexer/index.go) |
| `"tree/envelope/" + sourceDomain + BE64(sourceNonce)` | Original Envelope bytes from the Outbox event, for reading messages and proof material. | [Tree Index](../executor/indexer/index.go) |
| `"tree/message-id/" + messageID` | `sourceDomain + BE64(sourceNonce)`, locating a `tree/envelope/` entry by MessageID. | [Tree Index](../executor/indexer/index.go) / [Refund Reads](../executor/indexer/refund.go) |
| `"tree/tile/" + sourceDomain + BE64(epoch) + u8(level) + BE64(tileIndex)` | Concatenated 32-byte IMT nodes in order. Pebble Merge appends nodes. Historical reads take the prefix matching the authenticated count. | [Tree Index](../executor/indexer/index.go) |
| `"bridge/refund/" + messageID` | `JSON(RefundCandidate)`, storing refund events and their transaction and log positions from successful receipts in authenticated execution blocks. | [Refund Index](../executor/indexer/refund.go) |

### Executor Scheduling Database and Transaction Log

The scheduling database uses the account directory `<queue>/<Genesis.Hex()>/<decimal ChainID>/<Sender.Hex()>`. Publisher and Executor use `<JournalRoot>/<Genesis.Hex()>/<decimal ChainID>/<Sender.Hex()>` for the account journal. Only `tx init` creates the domain and starting nonce. Opening an existing account verifies the stored identity, cursors and unresolved versions. The databases retain scheduling obligations and actual signed transactions, respectively. [Scheduler Initialization](../executor/scheduler/queue.go) / [Transaction Log Initialization](../txmanager/manager.go)

| Database | Key Bytes | Value Encoding and Use | Source Code |
| --- | --- | --- | --- |
| Scheduling | `"discovered/" + sourceDomain` | `BE64(nextSourceNonce)`, the next unregistered message. Registers a bounded prefix from the authenticated source count. | [Scheduling](../executor/scheduler/queue.go) |
| Scheduling | `"due/" + sourceDomain + BE64(unixMillis) + BE64(sourceNonce)` | Empty for a newly discovered row. On retry, one failure-count byte. A binding appends `BE64(transactionNonce)` and a provisional binding also appends the 32-byte proposed MessageID. A bare `BE64(transactionNonce)` is also readable. Iterate by due time. | [Scheduling](../executor/scheduler/queue.go) |
| Scheduling | `"early/" + sourceDomain + BE64(sourceNonce)` | Empty marker for a restored position beyond the discovery cursor. Discovery removes it instead of creating another due row. | [Scheduling](../executor/scheduler/queue.go) |
| Scheduling | `"receipt/" + transactionHash + messageID` | `JSON(Settlement)`, recording the outcome, execution fees, DA fees, and revenue by destination transaction and message. | [Scheduling](../executor/scheduler/queue.go) |
| Scheduling | `"reserved-batch"` | `JSON([]Reservation)`, storing ordered scheduling items bound to the same pending transaction. Written in the same batch as the pending item bindings. | [Scheduling](../executor/scheduler/queue.go) |
| Transaction | `"domain"` | `JSON(txmanager.Domain)`, persisting the log identity including its chain, account, and initial nonce. | [Transaction Log](../txmanager/manager.go) |
| Transaction | `"next"` | `BE64(nextNonce)`, updated in the same batch as the transaction log advances. | [Transaction Log](../txmanager/manager.go) |
| Transaction | `"nonce/" + BE64(nonce)` | `JSON(txmanager.Record)`, containing transaction intent, signed versions, and inclusion facts, for recovery and replacement purposes. | [Transaction Log](../txmanager/manager.go) |
| Transaction | `"publication-sources"` | Byte `1` after classifying legacy publications per nonce. Until completion read missing DA sources as Explicit. Resume by skipping labeled records. | [Source upgrade](../txmanager/manager.go) |
| Transaction | `"orphan/" + transactionHash + blockHash` | `JSON(txmanager.Inclusion)` for every rolled-back external inclusion, including nonces with local versions. Both hashes are raw 32-byte values. The pair prevents duplicate cumulative charges when a block returns. | [Transaction Log](../txmanager/manager.go) |
| Transaction | `"da-overrun/" + authorizationID + BE64(nonce)` | 32-byte hash of the included transaction. Records transactions whose DA spending exceeds the reservation under an authorization. | [Transaction Log](../txmanager/manager.go) / [Fee Authorization](../txmanager/fees.go) |
| Transaction | `"ethereum-finalized"` | `BE64(ethereumNumber) + ethereumHash`, the Ethereum finalized checkpoint durably checked by the transaction log. | [Transaction Log](../txmanager/manager.go) |
| Transaction | `spending/through`, `spending/day/` + BE64(day), `spending/permit/` + authorization | BE64 cursor and unsigned big-endian wei totals. Canonical settlement and reorg reversal update the cursor and fees together. | [Budget](../txmanager/budget.go) |
| Transaction | `task/` + task key, `watch/` + task key | JSON publication observations or settled reports and the active observation index. The final publication observation and watch deletion share one synced batch. | [Tasks](../txmanager/operations.go) |
| Transaction | `unsettled/` + BE64(nonce) | IntentID awaiting business reconciliation. The synced report write removes the entry. | [Settlement](../txmanager/operations.go) |
| Transaction | `retired/` + signing digest | Public versions, operator action ID and verified carrier. Retirement deletes active ownership and detaches the task in the same batch. | [DA retirement](../txmanager/operations.go) |
| Transaction | `operation/` + operation ID | Request binding, start time, completion and public result or failure class. | [Manual operations](../txmanager/operations.go) |
| Transaction | `frozen`, `counters` | JSON freeze evidence and account counters. | [Account state](../txmanager/snapshot.go) |

### Executor Publication Ledger / `<index directory>.publication`

Publication progress keys share the prefix `P`, defined as `hex(profile) + "/" + hex(tree) + "/" + dec(epoch) + "/"`. The ledger stores contiguous progress through complete Tiles and the exact widths of published partial Tiles separately. The static object specification defines public paths and the S3 discovery catalog. [Publication Cursor](../executor/publication/publish.go) / [Static Object Layout](../docs/design/executor/indexing.md#develop-static-object-encoding)

| Key Bytes | Value Encoding and Use | Source Code |
| --- | --- | --- |
| `"stores"` | `JSON(storeConfig)` binding the S3 region, endpoint and bucket. | [Open Database](../internal/executorrun/publish.go) |
| `"catalog-page/" + digest` | Exact JSON bytes keyed by their 32-byte Keccak digest. Sync before uploading the page and verify the digest before repair. | [Catalog](../executor/publication/store.go) / [Repair](../executor/publication/repair.go) |
| `"collect/" + hex(profile) + "/" + hex(tree) + "/" + dec20(epoch)` | `JSON(candidate)`, containing the mergeable Task and freeze deadline. | [Publication Queue](../executor/publication/queue.go) |
| `"frozen/" + hex(rootRef)` | `JSON(Task)` for an exact, frozen RootRef awaiting processing. | [Publication Queue](../executor/publication/queue.go) |
| `"done/" + hex(rootRef)` | `JSON(Task)`, persisted once discovery indexes are complete in S3. Used to skip completed jobs after restart and to rebuild publication. | [Publication Queue](../executor/publication/queue.go) / [Rebuild](../executor/publication/rebuild.go) |
| `"live/" + hex(rootRef)` | JSON intent with observation block, AcceptedID, immutable task and readiness. Persist before PUT and recheck the branch on restart. | [Live publication](../internal/executorrun/live.go) |
| `"promote/" + hex(rootRef)` | Original JSON live intent, synced before PUT. Keep it across withdrawal until native evidence at its height freezes the matching task or rules it out. | [Promotion](../executor/publication/live.go) |
| `"live-repair/" + hex(rootRef)` | Empty marker for the highest still-canonical `Ready` predecessor at a live path. If restoration is pending, rewind syncs this marker before deleting displaced intents. | [Rewind and retry](../executor/publication/live.go) |
| `"material/" + hex(rootRef)` | JSON live intent with the original stage path and Accepted post-anchor, synced before uploading. Keep it after withdrawal for immutable object repair. | [Repair](../internal/executorrun/rebuild.go) |
| `"live-upload/" + P + suffix` | Same envelope, level and exact partial-width counters as below. Live uploads use separate counters and never advance permanent coverage. | [Publication Cursor](../executor/publication/publish.go) |
| `"live-staged/" + hex(acceptedID) + "/" + hex(domain)` | Next Epoch staged for this live observation, as BE64. | [Staging](../internal/executorrun/demands.go) |
| `"first-cursor"`, `"first/" + hex(rootIdentityID)` | JSON scan point and the canonical 32-byte block hash followed by the 32-byte digest. Rebuild the branch associations after a reorg. | [First proofs](../internal/executorrun/live.go) |
| `"first-bytes/" + hex(digest)` | Exact ABI proof from the first cache insertion. Sync it before uploading it and retain it after a branch change. | [First proofs](../internal/executorrun/live.go) |
| `"native-staged/" + filename`, `"native-height/" + dec20(H)` | Verified AcceptedID per native opening staged and per authenticated height. A different independently verified ID at that height records `native-conflict` and stops publication. | [Endpoint verification](../internal/executorrun/demands.go) |
| `"staged-epochs/" + sourceDomain` | `BE64(nextEpoch)` for permanent sealed Epoch staging. Discovery completion is tracked separately by RootRef. | [Staging](../internal/executorrun/demands.go) |
| `P + "envelopes"` | `BE64(nextIndex)`, the contiguous prefix of published messages in this Epoch. | [Publication Cursor](../executor/publication/publish.go) |
| `P + "level/" + dec(level)` | `BE64(nextTileIndex)`, the contiguous prefix of complete published Tiles at this level. | [Publication Cursor](../executor/publication/publish.go) |
| `P + "v1/tiles/" + hex(profile) + "/" + hex(tree) + "/" + dec(epoch) + "/" + dec(level) + "/" + dec(tileIndex) + ".p/" + dec(width)` | `BE64(width)`, the exact width of this partial Tile. The full object path follows `P`, so profile, tree, and Epoch each appear twice. | [Publication Cursor](../executor/publication/publish.go) / [Tile Path](../executor/imt/tiles.go) |

On a [verified branch extension](../internal/executorrun/live.go), including after restart, each repair marker must resolve to a ready `live/` intent or reconciliation stops. A retry rechecks the staged proof and remote RootRef before [conditionally replacing](../executor/publication/store.go) an explicit JSON `null` in `live.json`. A missing pointer or unavailable proof keeps the repair pending. Successful restoration or an existing non-null pointer clears the marker without overwriting another writer's publication. A new rewind rebuilds the markers from the surviving intents.

Back up the entire `.publication` ledger with its index and the staged files referenced by `live/` and `material/`. The marker contains no proof bytes. For missing objects in the bound bucket, follow [Recover Live Discovery](../cmd/metis-executor/publication.md#recover-live-discovery).

Signature retirement stores the CL cursor at `signature-prune-progress`. Every reclaimed height retains its canonical record and a finalized replay identity. The CL batch releases sidecars and eligible PoPs together with its cursor and one `"signature-archive-coverage/" + BatchCommitment` receipt recording both verified failure domains, the interval and AcceptedID. A range of several Batches has no per-Batch receipt. `signature-pin/<owner>` stores two big-endian uint64 heights, inclusive. The local Signer Journal atomically seals `signing-retirement` and removes reconciled rows for completed heights. Active height duties bind their parent BlockID under `signing-parent/<H>`. Its retirement SSZ fields are defined in the [DA and replay specification](../spec/da-proven-replay.json). See [signer restart requirements](../docs/guides/full-and-archive.md#restarting-a-retired-signer).
