# Bridge messages, historical proofs and execution

[Contract index](README.md) · [Protocol §6](../protocol/bridge.md) · [ABI](../../../contracts/contracts/shared/bridge/Bridge.sol) · [Machine profile](../../../spec/protocol/bridge.json)

<a id="sc-8"></a>
## 8. Bridge Envelope and Canonical Commitments

Use Keccak-256 over standard expanded ABI arguments for H. T hashes the ASCII bytes of a label. The exact types, enum order, indexed event fields and method signatures are in the ABI. The source chain pair is ordered by direction, 0 for deposit and 1 for withdrawal. Use the Ethereum execution genesis hash and Metis network instance. V1 requires bridgeVersion 1. Both message types share the global uint64 nonce starting at zero. The Outbox captures `msg.sender` at the entry.

```text
S = H(T("METIS_SOURCE_DOMAIN_V1"), sourceChainId, sourceNetworkInstanceId,
      targetChainId, targetNetworkInstanceId, outboxInstanceId, bridgeVersion, uint8(direction))
asset = abi.encode(mappingCommitment, amount, recipient, refundRecipient)
generic = abi.encode(target, data, uint64(targetGas))
archive = abi.encode(sourceSender, uint8(messageType), payload)
id = H(T("METIS_MESSAGE_ID_V1"), S, uint64(nonce), sourceSender, uint8(messageType), payload)
SourceKey = H(T("METIS_SOURCE_KEY_V1"), S, sourceSender)
```

Message types 1 and 2 select asset and generic respectively. Require a nonzero sender, valid payload, canonical offsets, lengths, padding and narrow values. Reject trailing bytes and an extra dynamic tuple offset. Keep S and nonce with the archive. Fee version and amount belong to `MessageAppended` alongside the actual fields. Authenticate the emitting deployment, canonical receipt, transaction and log position. SourceKey identifies the Generic authority. The leaf is id itself.

<a id="sc-9"></a>
## 9. Epoch IMT and RangeProof

Each S fixes capacity K from 1 through 2^32. At global count g=0 the root is zero. Otherwise the checkpoint exposes Epoch `(g-1)/K` rounded down. Reject append at uint64.max. The next append uses epoch `g/K` and local index `n=g%K`. When n=0 and g>0, emit `EpochSealed` for the preceding root before `MessageAppended`. Only previous Epochs are available via `sealedRoot`.

Pair by Keccak-256 of left then right, each 32 bytes. Promote a lone node unchanged. On append fold the trailing ones of n from low to high with the corresponding frontier nodes on the left. Save the result at the first clear bit only if `n+1<K`. Fold the remaining set bits from low to high on the left. Write this Epoch’s root and increment g. Frontier entries for clear bits are irrelevant. A singleton root equals its leaf. A full tree needs no frontier write, including K=1 and the carry to level 32.

For R>0 derive `e=floor((R-1)/K)`, base=eK and n=R-base. Require `base <= start < R` and `0 < length <= R-start` before adding. Recover the consecutive IDs with S and their actual nonces. For local interval [a,b) while n>1, prepend a sibling if a is odd, then append one if b is odd and b<n. Pair the row, promoting the last singleton. Halve a rounding down and b,n rounding up. Require one root and exact proof consumption. At most 64 auxiliaries are possible. At n=2^32 the two central leaves require 62. Tiles at levels 0,8,16,24 retain only aligned complete nodes and exact immutable prefixes. Compute partial right subtrees at the historical count.

<a id="sc-10"></a>
## 10. Historical authentication and storage

Use the raw slot for RPC. Hash the raw 20-byte address and raw 32-byte slot respectively for trie walks. Keep canonical RLP, bounded complete paths, compact paths, branches, extensions, embedded children, existence and verified absence. Require exact node consumption. Unknown accounts, missing RPC entries and partial proofs fail. A valid absence is zero only where permitted. Check the fixed historical address, actual approved runtime hash and storage root. The operation determines all keys and their order. In a multi-opening keep the entire account and first storage path. Omit exactly the shared first node from every subsequent storage path, even for an empty tail. Reconstruct before enforcing logical bounds.

Let `m(k,p)=H(k,uint256(p))`, `t=m(S,0)`. Slot arithmetic wraps at 256 bits. Widen values before shifting. Validate reserved bits and enum ranges before narrowing. Outbox and Dispatcher have distinct storage, including when proxied.

| Slot | Outbox | Dispatcher |
| --- | --- | --- |
| t | K + (g << 64), upper 128 bits zero | — |
| m(uint64(e),t+1) | Epoch root, current or sealed | — |
| t+2 through t+33 | frontier | — |
| m(C,m(S,1)) | sendRoute | receiveRoute |
| m(S,2) | genericEnabled | genericPrepared |
| m(id,3) | debit | — |
| m(id,0) | — | result |
| m(root,m(uint64(R),3)) | — | first proof digest |

Booleans are exactly 0 or 1. Route and result words are `code + (cutoff << 8)` with uint64 cutoff. Only Closed, Retired and CancelledByRetirement may carry a cutoff. Closed(42) and Retired(42) encode 0x2a02. Retirement cancellation encodes 0x2a03. Recipient cancellation is exactly 2. A zero cutoff cannot cover any nonce.

Reconstruct membership first. On a nonzero digest hit for R and that root ignore any supplied proof, preserving the first digest. Otherwise require the canonical expanded encoding below. Each proof array is `bytes[]`. Authenticate the specified Approved account when present.

| Destination | rootProof | Conditions |
| --- | --- | --- |
| Metis | originID, account, header, epochRoot | Retained Applied root, L1 Outbox proxy. Match K and root, g=R or g>R and R divisible by K |
| Ethereum, exact | uint64 H, acceptedID | Specific record with present checkpoint, same S, count R and matching root |
| Ethereum, historical | uint64 H, acceptedID, account, header, epochRoot | Same S and present checkpoint with count g>R, full Epoch boundary, L2 Outbox storage matches g, K and root |

Store Keccak-256 of the proof bytes once. Ethereum logs the bytes. Metis logs the digest and retains traceable transaction and replay material. A cache authenticates only a message root. Prepared, Closed and cancellation require independent account and storage openings.

<a id="sc-11"></a>
## 11. Bidirectional Bridge Execution and Batch ABI

`executeMessages(ranges,gasFloor,requireAll)` validates all 1–32 nonempty ranges including every encoding, mapping, direction, proof, membership and cutoff before acting. All global nonce intervals must be disjoint, even with different R. Reuse the first authentication for subsequent ranges. Process in input order. Re-read eligibility, code and pause at each action. A preceding action may deploy the next target.

| Observed state | Ordinary | Strict |
| --- | --- | --- |
| Successful or cancelled | Skip | Revert |
| Legal retired asset, even disabled or paused | Cancel by retirement | Revert |
| Disabled, paused or no executable code | Skip | Revert |
| Successful CALL or verified payment | Commit Succeeded | Commit Succeeded |
| Invalid input, failed CALL, insufficient gas or failed payment | Revert all | Revert all |

A revert unwinds previous external effects, logs, Caller creation and caches in this invocation. All-skipped ordinary execution can still cache a root. Only None and Disabled can be toggled. Emit `MessageExecuted` on a new success, `AssetCancelled` on a new cancellation and `PrincipalRefunded` on actual repayment. No completion event on skip. Attribute a result to a transaction using canonical logs from the matching contract or verified traces. Receipt status alone gives no per-message attribution.
