# Proven Replay

DA carries canonical unsigned ReplayRecords. Both carriers share the ResultHeader, BuildContext, production union and original input. Auction results preserve the selected Bid, descriptor, Selection and decision window. Validator results preserve the context-bound payload. The signed archive adds exactly the required signatures, keys and reveal witnesses. Auction participants retain the active delivery authorization.

Native and Accepted replay persist the same canonical SSZ ReplayRecord at each installed height. Native installation retains a RecordHash-bound signature sidecar. Signed exports reconstruct the original wire bytes from the replay inputs, ordered signatures, historical role public keys and required KeyReveal openings. A NORMAL record references its separately retained key and PoP. Fault evidence retains malformed preimages when required by the signed Candidate. The common commit publishes the history after the execution and consensus writes are durable.

## Native and execution obligations

The approved schedule and authenticated parent headers determine the execution rules at each height. Recompute `BuildContext.ExecutionTime` from the last real EL timestamp and the signed BuildContext.OpenTime. Verify the scheduled `ProtocolVersion`, the signed header’s matching execution time and the consensus decision time. CL-only results advance consensus while preserving the EL cursor. The next NORMAL applies all intervening EL transitions in order. See [State obligations](proof.md#82-state-guest-obligations).

The State relation authenticates the parent configuration and the complete SSZ `List[uint64, 64]` of registered permanent indices. It checks the last assigned index or authenticated absence before the first activation, registration order, every registered role, bond, discipline and KeyID binding, and the additional historical members needed by payments and request targets. It derives eligibility at the signed BuildContext.OpenTime. Validator production requires empty eligibility and a NORMAL result. For an auction the winning Bid must be signed by the active member and fit both the parent MaxBid and the member’s BidBalance. Signed auction records contain one selected Bid. Determining the maximum over all locally available bids requires the validator’s frozen set.

For a Validator NORMAL, State uses the parent Validator beneficiary as Coinbase and sets the winning price and fixed reward to zero. For an auction NORMAL, State binds the Sequencer and Validator payment addresses to the parent roles, debits the winning price from the winner’s BidBalance and reserves the fixed reward only when the parent pool covers it in full. EL credits both amounts after dequeue, including on an empty prefix.

For either NORMAL, State independently recomputes custody changes, principal-only withdrawals, Hub request consumption and the ordered identity delta. EL resolves member refunds without invoking the recipient. The system then settles key fees and applies the identity delta before finalizing execution commitments. The State relation checks the CL and EL roots, BAL, receipts, requests, withdrawals and execution hash.

Both CL-only outcomes retain the parent execution anchor and pay no reward. They move the winning price from BidBalance to PendingPenalty. INVALID_PAYLOAD also adds the bond penalty. The next NORMAL releases the accumulated penalties to Treasury before user transactions. See [Penalties](../protocol/accounting.md#44-penalties).

Signature obligations use purpose to distinguish a Validator result from a Bid by Sequencer zero. An auction requires Bid then Result. Validator production requires Result with attempt zero. Append the required KeyReveal openings in either case. A proof must bind the same ordered obligations as the State relation. The [Rust transition](../../../crates/execution-stf/src/replay.rs) and [signature checks](../../../crates/protocol/src/signature_batch.rs) implement native replay. Deployment requires separate approved Guest binaries, program commitments, verification keys and proof verification evidence.

## Publication and proof inputs

The [machine specification](../../../spec/da-proven-replay.json) fixes the target layouts. BatchStream is `LE32(segmentStreamLength) || segmentStream || publicKeyDictionary`. The extent selects a nonempty segment stream. The dictionary starts with LE32(count). Each entry is LE16(algorithm), KeyID, LE32(publicKeyLength), and the canonical key bytes. KeyIDs increase strictly and cover exactly the NORMAL Candidate reveals, including business rejections. For each record, verify the Open version at `BuildContext.ExecutionTime` before applying its enrollment policy to every reveal. The same check applies during construction and recovery, whether a key comes from a peer, the range cache or the local store. Eligibility to verify an existing signature does not authorize a new binding.

Each Batch carries its own complete dictionary. Encode [CompactRecord](publication.md#34-compactrecord-da-codec-1) within each Segment; reconstruct canonical SSZ before deriving commitments. The encoded, compact expanded and canonical expanded budgets (L, Q and R) each include the extent and complete dictionary and each have a 31.75 MiB limit. Both forms of expansion are limited to 16 MiB per Segment. Each ReplayRecord is at most 12 MiB. Blob boundaries may split a record. Full-Blob KZG verification, canonical padding and the ordered root bind each position to its exact bytes.

The [Manifest](publication.md#5-batch-manifest-and-replay-commitment) occupies exactly 256 bytes. The eight static ABI words have this order.

| Zero-based word | Solidity type and name | Encoding |
|---|---|---|
| 0 | `bytes32 networkInstanceId` | Metis network identity |
| 1 | `uint96 codecAndLength` | 20 zero bytes, `BE32(daCodecVersion)`, `BE64(encodedLength)` |
| 2 | `bytes32 authListCommitment` | Ordered historical signature obligations |
| 3 | `bytes32 range` | Four consecutive uint64 values in big-endian order, `startHeight`, `endHeight`, `startExecutionTime`, `endExecutionTime` |
| 4 | `bytes32 parentBlockId` | Consensus parent of the first record |
| 5 | `bytes32 lastBlockId` | Last record’s consensus BlockID |
| 6 | `bytes32 replayCommitment` | Ordered unsigned records |
| 7 | `bytes32 blobHashesRoot` | Ordered, position-bound Blob hashes |

The execution times come from the first and last `BuildContext.ExecutionTime` values, including CL-only results. The network and those times select one protocol version from the approved schedule. Every record must match that version and the actual times must be nondecreasing. Reconstruct both endpoints and verify the first BuildContext against the authenticated parent even across Batches. A single-record Batch repeats the same time. Keep the semantic fields separate in replay and JSON. Pack them at the ABI boundary and compute the [two-stage BatchID](publication.md#51-manifest) from the first seven words and the ordered Blob root. Reject incorrect byte lengths and nonzero uint96 padding. Swapping fields can still produce a canonical encoding, so verify the approved BatchID and reconstruct the range, stream extent and commitments independently. The unsigned carrier excludes detached authentication data, proofs and sidecar hashes. Settlement authenticates positions through full or compact publication and reads the actual masks at acceptance. The DA Guest computes the complete Blob commitments and expected masks.

`BatchRegistered` carries a static eight-word tuple. Decode its exact 256 bytes to recompute M and BatchID. `DAPublished` carries one canonical uint32 word for g. Derive the group from g and the registered N. `publishDA` (`0xd1951ee2`) places that payload immediately after the selector. A group proof with `p` siblings gives `356 + 32p` input bytes. Compact continuations use `0xcd12ea18` with `132 + 32p` bytes and require the registered preimage for replay.

[`acceptRange`](../contracts/settlement.md#53-stateanchor-and-atomic-acceptrange) (`0x11b5d767`) takes a ProofConfigHash, a SettlementClaim and an aggregate proof. The claim carries the ordered BatchIDs, packed range, replay fold, History checkpoint ID and final post-anchor. Manifests and KZG point openings are absent from this call. For `n` BatchIDs (1–64) and `s` proof bytes the canonical input length is `4 + 32 × (19 + n + ceil(s / 32))`. With the 32-byte development proof, 1, 2 and 64 Batches require 676, 708 and 2,692 bytes respectively.

Durably archive each full signed record and its history inputs before freezing an unsigned Batch. DA publication can proceed while signature proof work is pending. The prover uses the same frozen interval and maintains independent admission limits for signing work and sidecar bytes. Worker retries reuse the fixed input commitment. Select proof resource limits and backlog thresholds after measuring the approved prover. A proof outage blocks Settlement and accumulates retained witnesses.

For offline input export require the exact finalized AcceptedID at the last selected height, authenticate its full publication prefix and match the requested contiguous Batch suffix by Manifest in publication order. Before opening output files, check every shared AcceptedID in the authenticated prefix against local finality as in [Finality §12.1](finality.md#121-native-endpoint-verification-and-t21), including endpoints before the selected suffix. Match each included endpoint and Outbox against installed state. Preserve a confirmed conflict and halt. A halted node cannot export inputs in either mode. Equal final states with different Batch boundaries do not qualify. By default export reads the live route.

The optional `metis-da inputs export --transitions FILE` stream uses `History.WriteTransition` and `History.TransitionWitness` on each installed unsigned record. The summary and Blob export alone require no retained execution Witness. The [local stream](../../../spec/da-proven-replay.json) contains one JSON object per H in Manifest order. `Replay` is canonical unsigned SSZ, `Witness` is joint RLP, `Header` is the selected execution opening or empty, and `Requests` is the ordered array for that opening, including an explicit empty array. Encode byte strings as `0x`-prefixed hex. Include `BAL` exactly for NORMAL. `Source` carries the JSON History Witness for an UPDATE. `StateReplay::advance_export` consumes one row in the approved Batch context. The caller checks the complete interval, the two folded commitments and the separately authorized signing relation. The exporter binds the height and record before loading the joint Witness and source. NORMAL opens canonical Header, requests and BAL. An execution hash or size penalty opens only its candidate Header and requests. Other CL-only heights supply no execution opening, even when querying their inherited E returns earlier requests. The signed archive additionally requires the corresponding signature sidecar. Missing retained material is a gap at that H.

## Signature journal and aggregation

The 152-byte journal concatenates the fields below with no padding. Both versions and both heights use big-endian encoding.

| Bytes | Field |
|---|---|
| 0–31 | NetworkInstanceID |
| 32–35 | ProtocolVersion |
| 36–39 | SignatureProofVersion |
| 40–47 | StartHeight |
| 48–55 | EndHeight |
| 56–87 | ParentBlockID |
| 88–119 | LastBlockID |
| 120–151 | AuthListCommitment |

`ContextID = keccak256(keccak256("METIS_SIGNATURE_CONTEXT_V1") || journal)`. This statement remains stable across compression, publication retries and replacement proof bytes. The verifier reconstructs the journal from authenticated history, checks both versions, and selects the locally approved program, verification key and format. Only an approved route can verify child or public journals. The protocol version selects the signing and enrollment algorithms separately. The signature proof version selects the proof relation and journal schema.

Within each height, append Bid when present, then Result. KeyReveal PoPs follow in Candidate order. Their statement embeds the same AuthStatement context with purpose 6, request sequence as the entity and the production PayloadCommitment as the object. The maximum is eighteen statements per height. Predicate 3 retains the successful prefix and adds a failing reveal statement only at the public-key or PoP stage. The Signature and State relations agree on the ordered roots and `AuthListCommitment`. The State relation validates `DecisionWindowStart` and the Result time gate before applying the state transition.

The node's local `GET /archive/{height}` export includes `KeyRevealWitnesses` as a base64-encoded SSZ `List[KeyRevealSidecar,16]` for heights with PoP obligations. Sidecars follow obligation order. A public-key failure requires only its public-key opening. The native archive also supplies the exact historical Bid and Validator public keys as independent openings. The DA and State relations derive the same ordered obligations from Candidate commitments. State authenticates each request opening and the first-fault position before applying the deterministic state effects. The resulting conditional State journal requires a Signature journal with the same ordered outcomes. Verified finalized replay can use those authenticated outcomes with the full state transition and endpoint checks.

For predicates 2 and 5, `GET /archive/{height}` returns a separate `Candidate` object. Its `Header` is the base64-encoded RLP header and `Requests` carries the ordered execution requests as base64 strings. During installation the node derives both from the isolated execution against the authenticated parent and source. It stores them atomically with the Witness under the same height and removes them when that Witness is pruned. Export reads the published history directly and requires no historical state. Unsigned DA replay derives the same inputs under the Signature journal requirement. The candidate is never installed. The top-level `Header` and `BAL` remain reserved for NORMAL.

For KeyReveal fees, State also authenticates the pending-request indexes, complete sequence vector, count, admission heights, deadlines and the Escrow code, storage and balance at the applicable roots. It derives fee actions by expiring due parent requests, activating the parent reveals and then consuming the Hub prefix, including fee settlement for a legal reveal with a rejected business outcome. EVM transaction replay includes the Hub’s direct DA fee payment to the Vault. The post-transaction Escrow resolution uses the final Tip for the Coinbase payout or fixed-recipient refund. Execution and native replay bind both successor roots. The unsigned carrier and Signature journal retain the same field encodings and obligation order. [KeyReveal state and fee rules](../../../spec/state/key-reveal.json)

The commitment folds standard SSZ tree roots of the ordered statements. The opening hash binds the protocol version and exact range. Individual AuthStatements omit the version.

```text
A0 = Keccak256(Keccak256("METIS_AUTH_LIST") || NetworkInstanceID ||
               BE32(ProtocolVersion) || BE64(StartHeight) || BE64(EndHeight) || ParentBlockID)
A_h = Keccak256(A_previous || BE64(Height) || uint8(StatementCount) ||
                Root_0 || ... || Root_(StatementCount-1))
AuthListCommitment = A_EndHeight
```

A signature sub-range uses the same journal and seeds its own list fold with its own endpoints and range. Given ordered per-height obligation roots, the recursive Guest first verifies each approved child proof, matches those roots against the child's commitment, and folds them into the parent range's commitment. It checks the exact range coverage, adjacent parent and last BlockIDs, network, `ProtocolVersion` and `SignatureProofVersion`. The final fold is independent of how the child ranges were split.

## External signature verifier

The external prover supplies the approved standalone verification binary and proof. `metis-node proof verify CONFIG JOURNAL ARTIFACT` audits a candidate against an independently reconstructed 152-byte journal. CONFIG is local JSON containing Executable (absolute path), ExecutableSHA256, NetworkInstanceID, ProtocolVersion, SignatureProofVersion, ProgramID, VerifyingKeyID, FormatID, MaxProofBytes, MaxConcurrent and TimeoutMillis. Install the pinned binary in a deployment-controlled immutable location. It reads the [canonical SSZ envelope](../../../spec/da-proven-replay.json) from stdin, verifies the proof using its approved program and VK, and returns exactly the raw 32-byte ArtifactID on success. Failures exit nonzero. The command prints the verified ArtifactID. Historical installation additionally requires authenticated parent roles, recomputed obligation roots and complete CL/EL execution.

## Canonical record transport

Archive history peers serve one-height discovery pages via `history/availability`. The first page selects a Common Head, and subsequent requests pin that height and BlockID. A page includes the retained replay bounds, the requested record identity when available and whether the complete native signed record can be reconstructed. For a covered height the page also advertises the complete signature interval and ArtifactID, or the finalized interval and BatchCommitment, when the endpoint fits the pinned view. Peers then serve `history/replay-records` for one exact height, parent BlockID, result BlockID and RecordHash. The SSZ response is a history object manifest, followed by the existing bounded chunk transport using content kind 3. The receiver checks chunk and object integrity, canonical RecordHash, height, network, header identity and BodyRoot. An Accepted-only peer can serve these bytes; the caller supplies its historical evidence and executes the record before installation.

## Authentication of retained history

For [rotated observers](../protocol/node.md#831-materials-required-for-the-recovery-closure-must-be-included),
authenticate historical inputs before trusting them in queries, conflict
decisions, Builder and proof inputs, archive recovery, export or release.
An original record binds the canonical input, signer openings and signatures
to the installed historical roles. A signed Header authenticates its
Validator. A standalone proof binds the verified artifact and journal to
its complete installed obligations. A finalized certificate or offline
publication binds the Accepted endpoint, Outbox and every ordered Batch
commitment to the same records. Reconcile all retained references. A valid
alternative can supply missing permission within its actual coverage.
It cannot excuse a corrupt bound certificate. An approved certificate
remains usable when the standalone artifact is unavailable and its
reference agrees.

Reuse only successful interval checks in bounded process memory for the
same installed history, generation, kind and evidence identity. Check the
requested row, references and current purpose-specific approval on use.
Invalidate affected results on repair, replacement, binding or custody
changes. Coalesce concurrent work and honor cancellation. Pin history for
verification outside the installation lock and recheck publication
conditions under that lock. Never persist a cache grant. Signer approval,
journal retirement, two independent archive checks and Prepared custody
release retain their separate requirements, including partial overlaps.

## Online range installation

Use the [history source selection rules](../network/sync.md#scheduling-history-from-remote-progress) for auxiliary records, chunks, witnesses, relays and public keys. A transaction inventory advertisement alone supplies none of these capabilities. Independent key providers remain eligible even if they hold no replay records.

A peer can offer an SSZ Signature Proof covering the next missing height through `history/authentication-evidence`. The response identifies the entire journal interval, ArtifactID and chunk manifest (content kind 4). The receiver checks its locally approved verifier route, downloads canonical records and witnesses, and resolves every NORMAL reveal opening by its network-bound KeyID. A history bundle may carry an empty signed-record field when the canonical record is separately addressed. For a finalized range, the local Settlement verifier supplies AcceptedID, RegisteredID, ProofConfigHash, BatchCommitment, Head and Outbox. Fetch `<BatchCommitment>.manifest.abi` locally or via `history/finalized-manifest`. It concatenates 1–64 canonical 256-byte Manifests in order (256–16,384 bytes). Recompute every BatchID, the list commitment and the height, time and parent links. Reject an empty, truncated, reordered or extra list. Recompute each Batch’s replay and authentication commitments. The independent signature service request limit does not restrict the finalized height span.

Retain the native L1 finality, registration, Registry and Accepted openings
with the ordered Manifests in the local installation certificate. The node
authenticates them under the deployment and historical program for that
interval before publication, on intent recovery and when reopening installed
coverage. Recompute the commitments from the canonical records, including
the staged successors of a pending intent. A peer advertisement, cached
RecordHash or recovery cursor grants no authority. An observer may have
permission to replay without permission to sign. Recheck every dependency
of a signing journal, including retired intervals before its latest fence.
Keep native UPDATE Witnesses for both roles.

An installed prefix contributes its original canonical inputs. For a Genesis-starting interval crossing a local snapshot, recover the prefix with canonical records, parent-state witnesses and source evidence. Match the entire reconstructed Common Head to the authenticated snapshot before downloading or executing a missing successor. Preserve a CL-only source observation above the installed publication across this handoff. A different reconstructed Head alone invalidates the attempt. Independently authenticated contradictory finality still requires a halt. An interval whose earlier parent cannot be authenticated requires alternate evidence or a different complete interval. Starting at the installed head, the node executes the missing suffix against each authenticated parent in isolated witness databases. It checks source succession, historical roles, ordered obligations, finalized anchors and all required openings before writing an installation intent. The intent retains the exact inputs, source histories, expected heads and evidence identity. A per-height progress row tracks durable CL/EL preparation. One final CL batch publishes Common Head and proof coverage. On restart the node completes the selected intent before serving the recovered head. An independent signature proof contributes historical authentication only. Settlement labels continue to derive from the local L1 view.

An observed uninstalled header, pending native commit, or observed auction must resolve before proof installation. Signing nodes hold the journal lock across publication and require the missing suffix to be free of local signing or delivery responsibilities. Where responsibilities exist, native replay applies the signer's reconciliation rules. Replacement evidence and the per-height proof references for its verified overlap publish in the same CL batch. Uncovered heights retain their prior references. Native sidecars in an installed prefix retain their independent custody and GC rules.

## Recovery

Published DA alone allows downloads and isolated replay. For an unsettled Batch, authenticate each original signature using a complete off-chain sidecar and historical roles, or independently verify an approved Signature Proof against the obligation list derived from the same historical roles. Absence of both leaves signature authentication pending.

A complete signed archive record authenticates the Validator opening against the historical KeyRecord. An auction record also authenticates the winning Sequencer opening. Signed catch-up can therefore extend an unsigned restore whose public-key store is still incomplete, and it persists authenticated signer openings before installing the record. Revalidation binds the openings required for that production source and each required KeyReveal witness to the installed replay inputs. During startup after an unsigned restore, recover missing registered keys in bounded batches from connected key sources, including retired keys required by historical verification and snapshot export. Live auction participation still checks the availability of the currently authorized role keys.

For an Accepted endpoint in the common Ethereum Safe view, bind both non-optimistic CL/EL references to the approved Genesis and their common finalized execution anchor. Verify the approved Settlement code, proxy route and exact AcceptedID under that Safe header's state root. Verify the canonical ancestry and the transaction and receipt tries for its ordered RangeAccepted, registration and publication events. The verified storage and authenticated events select the exact Batch prefix. Before each acceptance, the authenticated type-3 transactions must cover every Manifest position. Repeated positions must agree, and the reconstructed ordered hashes must match the Blob root. Replay the canonical carriers from the approved Metis Genesis in temporary CL/EL databases, using the same full state transition and endpoint checks as finalized recovery.

The Safe replay command rechecks the sampled L1 block in both references' common Safe prefix after replay. The original block must remain in that prefix when it advances. A retreat, replacement or unavailable confirmation discards the view and returns an error. A successful report binds the provisional Metis head to the sampled L1 hash and exact AcceptedID. It is a point-in-time observation. The temporary databases are discarded. This path has no writable destination, finalized cursor, RPC tag, snapshot or signer state. `metis-node` continues to derive its settlement RPC tags from Ethereum and its own independently installed history.

For finalized recovery, authenticate the specific Accepted record and its Ethereum finality, bind it to the entire ordered list and anchors, and replay the canonical DA from an independently authenticated parent. Verify the required historical facts, derive the same obligations and compare the full post-anchor before installing the entire range atomically. Finalized recovery uses the accepted aggregate proof through its Settlement evidence and can proceed after the intermediate signing material is pruned. Recover each NORMAL reveal public key from its Batch dictionary and persist the validated openings before publishing the recovered generation. Preserve independent slashing evidence and require verified DA archive recoverability before pruning signing witnesses.

Codec 1 commits to the original `PublicationPlan`. An UPDATE still needs the native History Witness that authenticates the successor and opens that exact commitment. An inherited publication uses its verified parent. The Blob, an Accepted cursor and an exported range summary cannot supply a missing UPDATE opening. Recovering it from DA alone would require a separately specified carrier and historical activation rules.

A resumed interval can skip Blob retrieval after its evidence and installed
commitments reopen. Authenticate any supplied UPDATE against its original
parent. Read the publication committed by the installed execution header
at H−1, including inheritance across CL-only results. Retained records
before the state rotation anchor remain checkable without reconstructing
ledger state. A failed match to the publication plan can still disclose a
contradiction with a retained L1 observation, including a CL-only candidate.
Reauthenticate both openings before preserving the evidence and halting.
A malformed substitute alone leaves the previous checkpoint retryable.

The Go node installs finalized unsigned replay into an isolated offline workspace. After the full requested prefix matches its specific Accepted checkpoints, the CLI publishes the closed databases and cursor with an atomic workspace switch. A failed run leaves the previous Common Head installed. An authenticated conflict remains durable across restart. The recovered workspace can start as an observer, and it can export snapshots from its retained replay inputs and historical source Witnesses. Production integration of the approved Signature and aggregation Guests, verification keys, verifier and resource limits remains a release gate.

Reopen the published descriptor and reauthenticate its complete L1 evidence. For intervals eligible for deferral, an authenticated identity permits endpoint comparison only. Before reporting recovery, skipping a resumed interval or publishing a recovered prefix, authenticate every required installed interval, including its local Manifest commitments and record bindings. Live authorization checks retain the verified deployment, interval identities and the first use and approval of each historical program. A policy change affects checks from that program’s first interval onward. Keep the complete proof on disk.

For a confirmed settlement conflict, encode the proof against pinned history outside the installation lock. Recheck the conflicting checkpoint identity or anchor under the lock. Publish the halt marker only after writing all required evidence. Register and sync a complete offline workspace before opening it for replay. Under the destination lock, replay and observer adoption must inspect any interrupted generation. An unreadable CL blocks use. A clean interruption permits retry. An authenticated halt blocks adoption and remains discoverable until transfer succeeds. Offline maintenance checks the same evidence under the installed CL lock before opening the node.

Transfer the evidence to the retained CL or to the fresh destination before emitting the replay report. Keep the previous Common Head installed. In a fresh destination, register the closed generation for retry and sync the directory before reopening the staged CL. Write the complete evidence to a temporary file in the destination, sync and close it, rename it atomically and sync the destination directory. Retry pending publication under the destination lock before accepting another replay.

The Prepared archive stores the canonical replay, complete signature sidecar and ordered signer openings as three immutable SSZ objects per height. A Batch and height pin each object by its kind and content digest. Freeze commits these references and their objects before publishing the Prepared index. Check the height on read, bind the sidecar to the replay RecordHash and signature count, and match the ordered signer keys to the role KeyIDs. Before counting a Batch as usable, compare each pinned replay with the corresponding record recovered from its Blobs.

Equivalent inputs shared by Batches have the same object address. Each settlement target retains a separate custody claim and independent consumers can register durable Batch pins. Closing a completed target requires the locally matched finalized signature-GC checkpoint, fresh recovery from both domains, the retention window and identical canonical replay at every Prepared height. Closing the last target permanently retires the signing witness for that BatchID in this archive, including for future targets. A different BatchID may independently pin the same bytes. Delete the shared signing object only after its last live Batch reference closes. Replay inputs, verification keys and official carriers remain available.


## Finalized signature reclamation

The eligible boundary is the last complete Accepted range ending at or below the minimum of the locally matched finalized prefix, the independently recoverable prefix in both configured failure domains, the released-duty prefix, and the local head less the signature window (saturating at zero). Recovery authenticates publication transactions, exact Blob positions and KZG hashes, all Manifests and dictionaries in list order, source transitions and the recovered Accepted head and Outbox. Each source supplies every required object. Maintenance persists the matching finalized certificate before replacing the native authentication rows. The CL commit removes eligible raw sidecars and exact last-use PoPs, retains public keys and records the continuous cursor and actual released bytes. A durable range pin or safety halt blocks release.

The exclusive signer journal separately commits a network/key-scoped retirement fence, its exact AcceptedID and terminal BlockID, and deletion of reconciled height-specific material. Height-based reservations and dispatches share the fence. Original-journal restart must authenticate the fence and active duties before further consensus signing. An operator restoring an old backup must keep the old signing key disabled. See the [retention and restart procedures](../../guides/full-and-archive.md#finalized-signature-retention).
