# Node RPC capabilities

Use `rpc_modules` on the connection you intend to use. It lists namespaces. Check the method table below for the calls in each namespace. For local sync progress, use [node status](node-observability.md#read-local-status). The node does **not** implement `eth_syncing`, `net_peerCount` or `net_listening`. Each returns `-32601` even when its namespace is enabled.

## Roles and transports

| Role | Node RPC | `metis_submitKeyPreimage` with `metis` enabled |
| --- | --- | --- |
| Public Observer, Full or Archive | IPC and configured HTTP / WS | Yes |
| Private Gateway | IPC and configured HTTP / WS on a numeric loopback IP | Yes |
| Public Gateway | IPC and configured HTTP / WS | No |
| Sequencer | IPC and configured HTTP / WS | Yes |
| Validator | None | No |

`metis-node run` starts an Observer. The member rows describe launcher-managed services. Hidden Validator and Sequencer nodes have no P2P listener. Keep any Sequencer RPC access restricted. All roles have a separate loopback management endpoint for status and metrics.

- IPC exposes the role's full method set by default. `--ipcdisable` turns it off.
- HTTP and WS start disabled. Each defaults to `eth,net,web3` when enabled. Configure them independently with [the endpoint flags](full-and-archive.md#json-rpc-endpoints). The server provides `rpc_modules` on each enabled endpoint.
- Only WS and IPC carry subscriptions. The ordinary methods below work on any enabled transport with the required namespace and role.

## Native replay availability

`metis_getReplayRecord` returns full unsigned native bytes. A finalized height recovered from public DA may lack the original invalid candidate. In that case the call reports missing candidate data. [Restore the native candidate](full-and-archive.md#restore-a-native-candidate) before requesting the full record. `metis_getSignedRecord` also requires retained signatures. For INVALID_PAYLOAD, derive the [public projection](../design/da-settlement/proven-replay.md) before computing the DA RecordHash.

## Method coverage

| Namespace | Methods, without the namespace prefix | Read or operation |
| --- | --- | --- |
| `net`, `web3` | `net_version`, `web3_clientVersion` (full names) | Network and client identity |
| `eth` | `chainId`, `blockNumber`, `getBlockByNumber`, `getBlockByHash`, `getBlockTransactionCountByNumber`, `getBlockTransactionCountByHash`, `getBlockAccessList`, `getBlockAccessListRaw` | Installed execution history |
| `eth` | `getTransactionByHash`, `getRawTransactionByHash`, `getTransactionByBlockHashAndIndex`, `getTransactionByBlockNumberAndIndex`, `getRawTransactionByBlockHashAndIndex`, `getRawTransactionByBlockNumberAndIndex`, `getTransactionReceipt`, `getBlockReceipts`, `getLogs` | Transaction, receipt and log history. Transaction lookup by hash also checks the local pool |
| `eth` | `getBalance`, `getCode`, `getStorageAt`, `getTransactionCount`, `getProof`, `call`, `estimateGas`, `createAccessList` | Execution state at E. A pending account nonce includes pool state |
| `eth` | `gasPrice`, `maxPriorityFeePerGas`, `feeHistory`, `sendRawTransaction` | Fee information and local transaction admission |
| `eth` | `subscribe`, `unsubscribe` | Live `newHeads` and `logs` over WS or IPC |
| `txpool` | `contentFrom` | Local pending and queued transactions for one account |
| `debug` | `traceTransaction`, `traceBlockByNumber`, `traceBlockByHash`, `traceCall`, `executionWitness`, `transactionPrefixWitness` | Retained trace, parent state or Witness material, depending on the method |
| `metis` | `getCommonHead`, `getSettlementHeads`, `getSignedRecord`, `getReplayRecord`, `getPublishedAnchor`, `getOutboxBlock`, `getOutboxHistoryHeader` | Installed history and locally authenticated settlement. Signed records also require retained signatures |
| `metis` | `getNativeConfig`, `getSequencer`, `getCustody`, `getDAFeeConfig`, `getFeeVaults`, `getAppliedOrigin`, `getRequestQueue`, `getSystemCalls` | Native or contract state. Vaults take an execution reference. A retired member or a NORMAL block's system calls can require ledger replay |
| `metis` | `getRequest`, `getKeyUsage`, `getKeyRevealAdmission`, `getKeyRevealFee` | Request disposition, bindings including exited members, pending admission and Escrow status |
| `metis` | `estimateTransactionFees`, `submitKeyPreimage` | Transaction budget and role-restricted KeyReveal submission |

## Pinning a read

`eth_blockNumber` returns the hexadecimal **execution height E**. A consensus-only result advances **H** with E unchanged. For example, [the shared native responses](../../spec/testvectors/native-rpc.json) have H7/E6. The corresponding `eth_blockNumber` is `0x6`.

1. Read `metis_getCommonHead`. Its flat object has numeric `H`, `E` and `Time`, four hashes (`BlockID`, `ConsensusRoot`, `ExecutionHash`, `ExecutionRoot`), and the full-width hexadecimal `height` for H.
2. Supply that H to height-based native methods and the corresponding E or execution hash to execution queries. `getNativeConfig`, `getRequestQueue` and `getRequest` nest the head under `Head`. `getSequencer`, `getKeyUsage`, `getKeyRevealAdmission` and `getKeyRevealFee` use `head`. Check H, E and BlockID together. Use a lossless decoder for large numeric heights.
3. For a decision requiring the current head, read it again. The SDK retries the entire key preflight once on a head change. A JSON-RPC batch alone does not pin one head.

## Missing results and recovery

| Observation | Meaning and next action |
| --- | --- |
| `null` | A future H for `getCommonHead`, `getOutboxBlock`, `getAppliedOrigin` or `getSystemCalls`, an unassigned Sequencer, or an unallocated request can return `null`. A queued request has `Status: null`. Check `phase` before treating it as consumed. State methods can instead return an error for a future H. |
| `executionTags.safe` or `executionTags.finalized` is `null` | No applicable authenticated anchor. A block query using the missing tag fails. Poll `metis_getSettlementHeads` before relying on that tag. |
| `-32000` on a record read | For `native invalid candidate required`, [restore the candidate](full-and-archive.md#restore-a-native-candidate) at the requested H. For `original signed record unavailable`, request the original from a peer or archive that retains signatures. Public DA alone cannot reconstruct either missing input. |
| `-32001` | Required local history is unavailable. Inspect `Ranges` in `metis-node status` for CL state (H), EL state, proofs, traces and indexes (E), first record and Witness pruning. Check signature retention separately. Retry the same target on a node with [the required history](full-and-archive.md#history-retention). |
| `-32601` / `-32602` | Check the role, method and transport namespace for a missing method. Check argument encoding and limits for invalid parameters. |

The [WS and IPC delivery budget](full-and-archive.md#json-rpc-endpoints) counts pending execution heights per connection. It excludes the interval being written. If 128 or more heights are pending when the next execution interval is published, the node disconnects the client.

Save the last fully processed E per stream. After a disconnect or slow-reader eviction, resubscribe first and buffer new notifications. Read the present E, then fetch the missing blocks or `eth_getLogs` through that E, starting at the next unprocessed height. Merge buffered events in order and deduplicate by block hash and, for logs, log index. An atomic range installation can deliver several consecutive execution blocks. A consensus-only height produces no execution event.
