# Synchronization, Archiving, and Transaction Propagation

Recover the original signed decision before selecting a source. Synchronize the committed BuildContext and the exact source-specific signer set. A Validator build needs the parent Validator key, all qualification records, and required reveal witnesses. Missing unrelated Sequencer public keys cannot block this branch. Recheck the auction key set when bidding resumes.

[P2P Network Specification](README.md) / [Design Audit Index](../README.md)

Check continuous height import, historical material availability, and normal trade pool entry boundaries.

Implementation entry: [p2p/header_sync.go](../../../p2p/header_sync.go) / [p2p/history.go](../../../p2p/history.go) / [p2p/transactions.go](../../../p2p/transactions.go) / [txpool](../../../txpool). Development evidence: [M4 Public Transactions and Independent Archive Replay](../../plans/m4.md#public-transactions-and-independent-archive-playback) / [M5 Archive Replay and Settlement Tags](../../plans/m5.md#archive-replay-and-settlement-tags).

## 8. SignedHeader, PBTS and continuous H synchronization

### 8.1 SignedHeader and Result Propagation

```text
ResultHeader = (NetworkInstanceID, Kind, Height, Time, ExecutionTime,
                ParentID, ConsensusRoot, ExecutionHash, BodyRoot)
SignedHeader = (ResultHeader, ValidatorSignature)
```

The projection preserves the original HeaderRoot, BodyRoot, BlockID, signing digest and Validator signature. The result signs both consensus completion time (`Time`) and `ExecutionTime`, including CL-only outcomes. The receiver checks `NetworkInstanceID` and height and selects the native rules with `VersionAt(ExecutionTime)`. Verify the signature using the historical Validator's KeyRecord. Recover its algorithm from the authenticated binding or from a canonical key opening whose network-scoped KeyID matches that binding. Missing material leaves the observation unverifiable.

At the same network and H, verify each conflicting header independently, even across parent IDs, Attempts or versions. Retain authenticated observations for equivocation checks. Peer timing hints alone cannot trigger a safety halt. Forwarding and installation require the installed parent. Retrieve the body, sidecars and any missing preimages and verify BodyRoot. Replay must authenticate the Open, check its version, require its execution time to match the signed result, and check the complete state transition. Publish the local Head only after durable joint installation.

After successfully completing its own common Commit, the Validator completes the end-to-end Circuit and delivers the SignedHeader to the core (or the complete result if necessary), and actively provides the Gateway for public Gossip propagation. It does not pre-claim unSigned results as normally submitted Head. UnSigned results that have been signed are only processed through a clearly defined recovery path, and are restored and installed as the same result. The public announcement must include the complete SignedHeader; the BlockID reference cannot replace the observation of its receipt time.

For consecutive signed history, `HeadersByRange` returns the signed headers and signed record coverage. `history/signed-replay` serves a manifest for the requested height, and `history/chunk` serves its bounded fragments under content kind 5. The SSZ object contains the signed Record (up to 12 MiB) and any L1 source proof needed to authenticate its PublicationPlan (up to 4 MiB). SignedReplay is limited to 16 MiB plus 8 offset bytes. ReplayBundle adds up to 8 MiB of inline Witness and uses three offsets, totaling at most 24 MiB plus 12 bytes. The generic history object cap is 32 MiB. Require exactly `ceil(length / 65536)` hashes, at most 512. Core nodes request the same object through their authorized Gateway. Each pull response must contain the requested height. The Validator's `history/publish` request carries its signed PeerRecord route and the same replay inputs for one height. The publication frame limit covers just the maximum encoded route and inputs.

The receiver authenticates the announced header where applicable, matches the signed Record to it, and authenticates the L1 source against the installed parent. It re-executes the Record once against its installed CL and EL state, verifies the signatures and result commitments, and checks local auction observations, signer authorizations and pending commit ownership before advancing the Common Head. Installation stores the state Witness collected during local execution. Retained signed records remain available for synchronization after their state Witnesses are pruned. Callers requiring an archived state Witness request it through the explicit history and Witness page services.

Proof-backed and Accepted-finalized range installation can require archived state Witnesses after the original signatures have been retired. A Full Gateway can relay a missing Witness for an installed height from its pinned Archives whose persisted verification covers that height. The bounded `history/archive-witness-relay` request contains an SSZ `uint8` selector and up to 256 request bytes. Selectors 1, 2, and 3 carry the ordinary replay-bundle manifest, Witness-page manifest, and replay-bundle or Witness-page chunk requests respectively. Bit 7 selects the second configured Archive. Values 129, 130 and 131 have the same payload layouts and select that slot for the entire transfer. Other selectors are invalid. A Gateway forwards only to the requested verified slot. A receiver tries each direct source and then each Gateway slot once. Tag partial files by PeerID and slot. Verify the whole Witness against the tentative parent before advancing. An authenticated contradiction stops retries. Older Gateways may reject the high bit and older receivers cannot request the second slot. Upgrade receivers and Gateways together for reliable fallback. The response carries the matching service response, bounded at 64 KiB. The Gateway makes an ordinary history request to the Archive, and the caller verifies the objects and range evidence before installation. Independent Archive audits use the ordinary history requests and scope partial Witness transfers to the Archive PeerID.

Use the header's signed `ExecutionTime` to select the result-signing rules for both the next height and a potential conflict with installed history. When the activation is known but the local build lacks its rules, ignore the announcement without scoring it as an invalid signature. Do not store it as authenticated evidence, halt for a conflict or advance the head. A synchronization attempt reports the missing version and activation time. A bad signature under supported rules still fails authentication and peer validation.

Keep tentative UPDATE observations with their branch. A CL-only height can authenticate a candidate without advancing the published parent. Once installed, retain the highest such observation for conflict checks across downloads and restarts until a published interval covers it. An earlier publication leaves its remaining suffix in scope. This reference does not select a proposal for signing. Apply the same checks to signed replay, overlapping numbered History, Archive audits and state rotation.

A retained range or evidence advertisement is a discovery hint. Raw
canonical record transport checks encoding, height, network, parent,
BlockID, BodyRoot, RecordHash and chunk binding. Check proof kind, identity
and interval and the ordered finalized Manifest commitment. The receiver
independently authenticates inputs before use. A sender claiming installed
signed history authenticates the requested signatures and historical roles.
After rotation, apply [retained history authentication](../da-settlement/proven-replay.md#authentication-of-retained-history)
to local comparisons as well. Preserve independent Source observations
across failed Witness retrieval on every direct and relayed path.

### 8.2 Real-time PBTS

The real-time received `R` indicates the local observation time when the first complete acquisition of the corresponding accurate SignedHeader original bytes and original signatures is achieved. It is used after verification as an valid historical signing entity:

```text
T_cons - PRECISION <= R <= T_cons + MSGDELAY + PRECISION
```

The public node samples local arrival at GossipSub application ingress, before asynchronous topic validation and the node coordinator lock. A public Gateway orders this ingress with completion of a direct publication frame. The later path uses the earlier observation of the exact signed bytes once authenticated, even if validation callbacks run in the opposite order. The node pins pending receipt times for the installed height and its successor. The Gateway applies the router's payload admission decision and reserves pending capacity before decoding a live header. Graylisted and control-only peers have no payload admission. Public receipt slots are bounded globally and per sending peer. Over-budget block envelopes are discarded before live application ingress. Ingress timestamps candidate envelopes in the current RPC. A receipt slot is charged to an exact envelope when the router requests its block-topic message ID. A duplicate, queue rejection, throttle or completed validation releases that envelope’s slot. A terminal event from an older copy cannot release active work for the same signed bytes. Authenticated headers reuse the durable first receipt after the slot is released. The bounded asynchronous topic validator owns signature checks and durable observation. At direct frame completion the Gateway snapshots the message IDs and arrival times still offered in the current public RPC or pending validation. Only one direct publication is in flight. Its snapshot is bounded by the public admission limit and holds no public slots. An unauthenticated envelope discarded before frame completion contributes no time to the snapshot. Cleanup after that boundary releases public capacity immediately and preserves the matching observation for this frame. After authentication the Gateway uses the captured time for identical signed bytes, or the direct arrival time if no entry matches. An existing durable receipt takes precedence. After authenticating a live header, the node syncs its first receipt or unavailable-time marker before writing the observed header or preparing a replay installation. Retransmission reuses that result after restart. A late next header wakes historical synchronization and receives IGNORE. A valid conflicting signature persists halt evidence and also receives IGNORE, preserving the forwarding peer’s score. Invalid signatures receive REJECT. Historical pulls can install a valid delayed record. Only an authenticated, timely publication can originate live Header gossip at a Gateway.

Do not use announcements containing only the BlockID, other headers, invalid signing targets, or the posterior body verification time; re-transmission of the same preimage does not reset R. Signing variations or other messages cannot serve as a signature for the current preimage; the equivalence of identities with the same legal result cannot obscure the signing conflict between different results. The time comparison between R and T_cons is for real-time timeliness checks; historical complete proof does not independently verify R/absolute UTC.

```mermaid
flowchart LR
    T["Actual T_cons Assignment"] --> F["Finalize / Seal"]
    F --> S["Sign / Verify"]
    S --> C["CL/EL Joint Commit"]
    C --> N["Queue / Circuit or Gateway Public Forwarding / SignedHeader"]
    N --> R["Receiver R"]
```

The current ResultHeader occupies 185 SSZ bytes. A four-byte signature offset and a 3,309-byte V1 signature bring each SignedHeader to 3,498 bytes. A full `HeadersByRange` response carries 16 signed headers and occupies 56,196 bytes including the Head, first height and offsets. It fits the uncompressed 64 KiB control payload. Revalidate this bound when changing a signature algorithm or object schema. Before installation the receiver authenticates ParentID against its installed parent. Historical installation derives the complete execution anchor from the verified NORMAL execution header or inherits it for a CL-only result. The administrative `/committed/{height}` response for a non-Genesis height includes the installed Head, signed Record and the EL header identified by ExecutionHash. The submitter authenticates that header and compares its number and state root to the Head. An unavailable EL header makes the height unavailable for collection.

The production acceptance for MSGDELAY covers the end-to-end actual latency from timing assignment to final sealing, synchronous persistence, signing (including remote signers), verification, joint installation, queuing, relay forwarding within the core Circuit or public dissemination via Gateway, and complete transmission of headers—ruling out the use of only network RTT for measurement. It maintains the PacingGate/ExecutionGate/RecoveryFence, health clock, actual T_cons value, and unchanged Seal value as specified in Main Specification §2.7; when using the recovery window defined in Main Specification §2.9, it additionally requires T_cons >= actual RecoveryNotice.WindowStart, allowing pre-verification before the window starts but prohibiting final sealing of results. The Body can be retrieved later, and the arrival of headers alone cannot be used to claim that the entire Block has been verified. Out-of-window items are not automatically deemed objectively invalid or marked as Slash; legally signed results that arrive late are verified using local history recovery paths based on the original deterministic timing relationship, without re-assigning timing or signing.

### 8.3 Local Synchronization Status and Production Access

Resolve the role, topology, listener set, retention and RPC capabilities before opening the node. A private Gateway with seeds pulls history while one without seeds relies on publication. Hidden cores require one or two distinct Gateways in private mode and two in public mode. Full signing members retain complete CL and EL state. [Offline configuration checks](../../guides/full-and-archive.md#check-the-configuration-offline) report configured Observer capabilities. Live progress, signer duties and fresh-Open eligibility still depend on current evidence.

| Operating status | Permissions and Actions |
| --- | --- |
| `STARTUP_CHECK` | Read-only validation: Genesis, manifest, approved schedule, migration and database conditions; business will not be enabled if failed. |
| `LOCAL_RECOVERY_CHECK` | Verify common Head, WAL, Signer, installation and existing responsibilities |
| `RECOVERY_NETWORK` | Only after the startup check passes will restricted connections/discovery be enabled to obtain the required image for recovery, and services will be prepared for delivery in the same round via the original responsible entry point; no new Attempts/Bids will be initiated. |
| `RECOVERING` | Restore the same selection/locked results; continue to receive the original candidates, verification, and adjudication in the current authorized window when it is available, without requiring LIVE or a new notice. If further modification is required, a new window shall be created in accordance with the main specification §2.9. Closed results will only be reinstalled/re-sent with the original value, and no half-installed Head will be published. |
| `QUIESCING` | Stop new production tasks during planned shutdowns/restarts/upgrades, and try to drain existing responsibilities and preserve them durably. |
| `STOPPED` | Service has been stopped; responsibility records, preimages, and non-rollback signer are retained. Restarting will trigger the required checks and recovery procedures. |
| `CATCHING_UP` | Obtain/Authenticate continuous H, co-installation, re-testing based on historical time relationships |
| `LIVE` | Real-time dissemination and local applicable production access requirements; if any gap is identified, efforts can be made to fill it. |
| `SAFETY_HALT` | Material conflict or inability to determine established responsibilities due to actual signing/finality; retain evidence, prohibit advancing with unsafe signing |

The decision on historical synchronization, real-time reception, and responsibility recovery is made by the local coordinator, and is not determined by the peer, `Historical=true`, self-report Head, quantity, or Peer Score switching. The real-time PBTS inspection results and corresponding precise R must be retained independently. If historical authentication passes, a real-time failure cannot be reclassified as timely.

| Local Observation | Local processing path |
| --- | --- |
| LIVE, Complete SignedHeader, timely and necessary parent verifiable history | Ensuring real-time timeliness is achieved by independently replaying after adding the Body/verified preimage and Commit. |
| Missing consecutive parent history or starting pursuit | Enter CATCHING_UP, obtain consecutive parent anchors and the actual H, authenticate according to the source history rules |
| Real-time delayed signed objects (including disconnections, backlogs, and Validator recovery) | Record the original R, reasons for delay/local catch-up, and target parent anchor; the local synchronization coordinator shall disable the corresponding new production access to proceed with continuous historical retrieval, certification, and installation processes |
| Local known responsibilities for signing/delivery recovery | RECOVERING: Restore the original input and all durable signing intentions; only the original values are restored for sealed results. When not sealed, continue with reliable adjudication per the current responsibility round or deliver in the same round in a reliable and available manner; the next recovery round is authorized only if the current round to be recovered cannot be reliably adjudicated and meets Main Specification §2.9. |
| T_cons exceeds the future deviation allowed by the healthy local clock, or the clock is unhealthy | Keep the original signing parties and the independent verification results; no new real-time production should be started until the health clock and the original operating thresholds are met; falsification, rescheduling, or claims of mode switching are not allowed. |
| True Signature/Finality Conflict | SAFETY_HALT; Preserve Evidence |

If PBTS fails, historical verification is not called directly, and signing continues within the original LIVE process; the local coordinator must explicitly record the operation mode, reason, and parent anchor, perform independent and complete historical/responsibility verification, while keeping the real-time verification results unchanged. Authenticated late historical records are not invalidated due to today’s R; no new temporal predicates for historical validity are added. Before resuming LIVE, verify continuous co-installation of Head, original responsibility, valid historical permissions, healthy clock, and applicable production thresholds; if confirmation is not possible, wait or safely stop. Only when the original responsibility, current authorization window, and necessary delivery services have been reliably restored and meet network readiness conditions can LIVE be resumed, without the need to generate results for pending Selections; new Attempts, Bids, or alternative winners that conflict with the original responsibility must not be created while there are pending Selections. The originally signed value cannot be reinterpreted.

Before the Validator prepares a new Attempt and the Sequencer signs a new Bid: the local parent CL/EL has been installed jointly, the responsibility for signing recovery is completed, the version for the proposed Open is supported, the current H permissions and necessary economic eligibility certifications are satisfied, the health clock and the native time/operational conditions are met, and the required approved primary relay paths and resources as specified in §2.4 and §11.4.1 are available. The Sequencer must also independently verify the L1PublicationPlan, its own Ethereum specification chain, and complete the candidate pre-execution. The remote maximum H, Mesh Size, and number of connections are only for operational reference; no new quorum or consensus veto rights are added. Legal historical synchronization and DA/proof progress can continue independently; chain shutdown does not create fake blocks.

### 8.4 Continuous ConsensusHeight Synchronization

```text
H100 NORMAL -> H101 NO_REVEAL -> H102 INVALID_PAYLOAD -> H103 NORMAL
E90            E90               E90                   E91
```

Starting from the authentication Genesis (H=0, E=G) or the jointly installed parent anchor, all real H values are continuously obtained, including three types of results. No Bid/Attempt/SAFETY_HALT results produce virtual height. Each H authentication provides real parent BlockID, historical permissions, applicable native SSZ/signature/time, and complete preimage. CL/EL can be replayed independently. NORMAL: Joint installation and advancement of E; CL-only results only install CL and inherit the execution anchor. The independent geth Downloader/EVM Head cannot be used to skip consensus-specific blocks or replace H with the E axis. Bounded parallel Header/Body/preimage prefetching and parsing are allowed; the authoritative historical role authentication is based on the real parent CL, and state transitions and Commit are completed in order of H. A separate Header Chain does not establish subsequent roles, states, or ultimate authority.

#### 8.4.1 P2P / Ethereum DA Shared Replay Import Pipeline

P2P retrieves the jointly installed SignedBlock, Body/Candidate, and necessary specification preimage; DA Derivation authenticates the ordered BatchIDs of each accepted range. For every Batch it recovers the Manifest, publications and original Blobs from authenticated Ethereum history and the DA Archive, then verifies KZG commitments, versioned hashes, 254-bit packing, Segments and the replay commitment. Both sources are converted into the same source history specification input, without using an independent DA StateDB, and do not install unknown CL/EL states directly from L1 declarations or ZK public outputs.

```mermaid
flowchart TD
    P["P2P: SignedBlock / Preimage restoration"] --> I["Common Replay Import"]
    D["Ethereum DA: Recover and authenticate every Batch in the range"] --> I
    A["DA Archive / Archive Node: Preimage and Historical Data"] --> P
    A --> D
    L["Independent Ethereum CL/EL / History Witness"] --> I
    I --> V["Execution time and version / Parent Anchor / Signature / Complete CL/EL STF"]
    V --> C["CommitSignedResult: Co-durable installation"]
    C --> H["CommonHeadUpdated"]
    S["L1Settlement: Authenticated Accepted Evidence"] --> F["FinalityTracker"]
    C --> F
```

Logical Import API (working name, not frozen Wire Schema):

```text
ImportReplay(source, authenticatedParent, record, historyEvidence):
    authenticate the parent, Open time and version and require canonical signed inputs
    verify original consensus signatures, historical roles and required L1 facts
    authenticate body/descriptor/raw transaction commitments
    if identical history is already installed and verified:
        require exact BlockID, CL/EL roots, execution anchor and applicable original inputs
        reuse previously verified full STF result; never apply economic effects twice
    else:
        require contiguous current parent and resolve any local signer responsibility
        verifiedTransition = replay complete deterministic transition (CL + applicable EL)
        CommitSignedResult(exactSignedResult, verifiedTransition)
    return authenticated common anchor or classified failure
```

The P2P real-time path is still recorded first according to §8.2–8.3 as the actual SignedHeader R; the historical import of DA does not create real-time receipt records or new signing/delivery responsibilities. Asynchronous download, decompression, and prefetching can run in parallel, while authentication historical roles and submissions are serialized in order H; when the parent anchor changes, a recheck is required, and replaying concurrent operations that lead to partial installation is prohibited. Historical records with the same BlockID and complete STF verification evidence can reuse independent verification results, but the source must be checked for the specification preimage and authentication commitments; a normal Status or the same H is not sufficient for reuse. When not installed, the parent state/necessary materials are recovered first; missing credentials, unknown versions, insufficient resources, and objective illegality are distinguished. Invalid DA candidates or incorrect Peer data are rejected; only when there is a conflict in the native unique signing domain via independent authentication or a conflict with the local authentication history of Accepted-finalized triggers the conflict SAFETY_HALT. Invalid INVALID_PAYLOAD/Jail/Slash are not forged for bad inputs without legal signing responsibilities. The independent signer/WAL security rules, normal role rotation, and the atomicity of common Commit are all preserved.

#### 8.4.2 Settlement Confirmation and RPC Tags

The externally confirmed main definition is [DA/ZK §13](../da-settlement/finality.md#13-node-synchronization-safe-head-and-finalitytracker), in accordance with the main specification §1.4 and §8.2.2. The node local `CommonHead` only indicates joint installation; four types of progress are recorded independently:

| Progress | Authentication Requirements and P2P Boundaries |
| --- | --- |
| Local / CommonHead | Verified and jointly installed real H/E; signed but not installed, not belonging to Head |
| Safe | The highest Accepted record proved under the common Ethereum Safe state root and matched to installed CL/EL history |
| `L1_ACCEPTED` | A specific L1Settlement Accepted record on the primary canonical execution view. A record ahead of local installation is also a synchronization target. |
| `L1_FINALIZED` | The highest installed Accepted record with independently verified Ethereum finality and approved HistoryRegistry evidence |

`FinalityTracker` binds the specific AcceptedID, H, BlockID, CL root, execution identity and Outbox to the relevant L1 evidence. It is a reconstructable index independent of CommitID, state transitions, signing permissions and payment authorization.

**Standard EVM RPC confirmation.** `safe` and `finalized` use locally installed L1Settlement Accepted records authenticated in the common Ethereum Safe view and in Ethereum finalized history, respectively. Resolve the records to their actual execution heights. Use the authenticated finalized endpoint as the lower bound for `safe`. See [Settlement Finality](../da-settlement/finality.md#13-node-synchronization-safe-head-and-finalitytracker).

- Offline DA replay authenticates an Accepted-finalized prefix and proves the canonical transactions and receipts. For each range, match the ordered BatchIDs to its BatchCommitment, then check every Manifest, complete Blob coverage, original bytes, KZG and Replay commitment before jointly installing verified history. Its progress and first blocker are reported by Replay DA.
- Replay may reuse the verification of an identical installed prefix with complete STF evidence. A checkpoint snapshot verifies its authenticated endpoint. Only the final height of the [complete settlement range](../da-settlement/finality.md#132-independent-official-da-replay) has an Accepted record. An internal Batch boundary cannot authorize a settlement tag.
- P2P supplies signed history and authenticated preimages required for installation. An Accepted record ahead of local history can guide synchronization. RPC tags advance only to endpoints matching the installed history.
- An Ethereum reorg can withdraw unfinalized Accepted and Safe observations. Rebuilding the settlement index preserves installed CL/EL history and signer commitments. A conflict between installed history and independently authenticated Accepted-finalized evidence triggers a safety halt.

The formal Batch/State Task for DA Tool and Prover is based solely on the real common commit history. When retrieving data from independent nodes, DA/archive, or untrusted Witness Providers, it is necessary to independently verify the complete source history and task inputs. For formal publish/acceptRange, separate checks are performed for the L1 authorization Publisher/Prover, as well as the P2P PeerID/role ACL. The P2P network only provides bounded access and authentication inputs; it does not implement DA Guest, KZG on-chain verification, or Settlement state machines. The production access control is combined with T14/T15/T16/T17F/DZ01–DZ13.

Public Gateways pull missing signed history from public sources, and dedicated Gateways use configured peer addresses for recovery. Their local installer verifies each transition through a Validator rotation before the successor can obtain live route privileges. The retired Validator may be offline during catch-up.

### 8.5 Minimum synchronization interface

| Interface (Logic) | Input → Output |
| --- | --- |
| `status` | Initial or refreshed network identity and installed Head in both directions |
| `head-update` | One-way latest installed Head, advisory only |
| `GetHeadersByRange` | Start H, Expected Parent BlockID, Quantity/Response Byte Budget → Continuous SignedHeader Prefix and End State |
| `GetBlockByID` | Specify BlockID/network/budget → Corresponding fully installed SignedBlock and necessary authentication artifacts/restorable references |
| `GetBlocksByRange` | Start H, Expected Parent BlockID, Quantity/Response Byte Budget → Continuous Real SignedBlock Prefix and End State |
| `GetObject/GetObjects` | ContentRef or target object identification, quantity/budget → original object or applicable shards/compressed response |
| `FetchHistoryWitness` | Pending verification historical fact identity, applicable HistoryVersion and budget → independent supporting materials; call the source module for verification without altering the Plan |
| `ImportReplay` | Verified parent anchor, specification preimage, verifiable History Witness/source fact → joint verification/replay/Commit or classification failed; Shared by P2P and DA (see §8.4 of this document) |

The Range response can return a valid continuous prefix that fits within the budget, specifying the termination reason and the actual range of returns; it must not silently skip missing H, mismatched parent BlockID, or replace the specified identity with a new Head. The recipient must independently verify the statement, the actual original text, and all source commitments. The server does not read the candidate or semi-installed database as submitted data; signed but uninstalled objects are only used in the independent responsibility recovery path, without affecting the normal Head and Range queries. It controls parallel requests, cache windows, timeouts, retries, and multiple source replacements, maintaining independent and complete authentication.

**Common Head’s atomic read and update.** After the common installer coordinator completes the durable installation and verification of all participating domains with the same CommitID in the main specification §8.2, it atomically releases an immutable `CommonHead` snapshot; the consensus-specific results advance the H/CL anchor and inherit the latest real E/EL anchor. Logical interface:

```text
CommonHead = (ConsensusHeight, ConsensusBlockID, ConsensusStateRoot,
              ExecutionHeight, ExecutionBlockHash, ExecutionStateRoot)
ReadCommonHead() -> immutable CommonHead
CommonHeadUpdated(previous, current)  // local notification after publication
```

The historical protocol version, parent native configuration, price derivation, and CL/EL read context are resolved through the authentication root/inspected read handle corresponding to this snapshot, and the constantly changing latest field cannot be read independently; this is the existing common visibility read interface, with no new long-term consensus fields added or CommitID altered. Status reads a single snapshot; the Range service captures the common historical boundary at the start of the request and fixes the servable prefix, parent anchor, and archived access resources during bounded reads, without concatenating candidate/semi-installed data across installation points. If historical data is unavailable, a clear prefix/failure is returned. Parallel prefetching may occur, but verification, installation, and snapshot release still proceed sequentially in H order.

After each valid co-install H (including NO_REVEAL and INVALID_PAYLOAD) atomic release, a notification is sent from `CommonHeadUpdated`. Consumers such as RolePeerRouter, the auction coordinator, TxPool context, Status, HeadUpdate and synchronization scheduling etc. process the corresponding snapshot; this is a local non-authoritative notification. When there are duplicate/lost/merged notifications, the latest authenticated snapshot is re-verified from `ReadCommonHead()`, so there is no permanent delay due to notification loss, or the notification of late submission is rolled back to the old Head or the half-installed state is exposed. Before signing/pre-execution begins, the applicable parent anchor is re-verified; frozen H/Attempt and existing signing responsibilities remain at their original values, and cannot be overwritten by notifications. The TxPool compares actual costs/execution context according to §10.1 of this document, and only necessary re-verification is triggered when the applicable state changes.

#### Scheduling history from remote progress

Initialize each connection from [Status](transport.md#42-status-and-capability-negotiation). Track each connection’s announced Head separately from authenticated SignedHeader observations. For peer-level history scheduling use the highest H across Ready, non-stale connections, retaining the previous eligible path on ties. An update lost on one path must not mask progress received on another. Auction traffic remains pinned to the selected Circuit. A local installation, new connection, verified next header or changed remote target wakes the history loop. Never forward a remote declaration as local progress. Use H even when E stays fixed. Public discovery, inventories, key recovery and relay renewal continue independently. During a steady state there are no periodic Head requests or empty range probes.

Check a verified L1 endpoint against published History, uncovered
installed CL-only observations, staged and rolling History, and earlier
observations from this download. A fully decoded base bundle supplies an
independent Source even if the inline Witness is absent or a later page
fails. Carry authenticated observations across direct and Gateway retries
without advancing the replay parent or reusing a failed Witness. Apply
the comparison to a Source supplied with a duplicate record or an
INHERIT plan. A duplicate needs no new Source. INHERIT still rejects
any supplied Source. Look up staged and rolling History under the
installed publication even after a tentative UPDATE. Compare an
authenticated endpoint with a covering interval. Use the reverse ancestry
check only when the incoming interval is complete and spans the earlier
observation. This check precedes matching the claimed L2 publication plan. Reauthenticate both sides of a
contradiction under the installation coordinator. Stop the transfer before
retrying another source, persist confirmed evidence on the live node and
withdraw its signing routes. A bad cursor or an invalid Witness alone
supplies no authority to halt.

Before downloading a finalized suffix, use the local Accepted record
and the first committed Manifest to check historical program approval
for the node's role. The installation coordinator still authenticates
the complete opening and rechecks approval. During Archive audit, check
local finality before fetching a peer’s Manifest when a Signature Proof
is also available. Require the local end record with its BatchCommitment
and registration, plus the parent endpoint for a range starting above H1.
Both endpoints need their Outbox. Missing local evidence, missing program approval or
an unavailable Manifest permits the independent Signature Proof path.
Stop on installation failure. Neither path can retry past a confirmed
conflict.

Reconcile the installed overlap before publishing missing records or fetching the suffix. An inconsistent BlockID can trigger an evidence lookup. A claimed Head cannot cause SafetyHalt. Verify signatures, parent continuity, the replay result and the complete advertised Head at the matching height. A proof that advances past the sample still checks the overlap. Preserve the original SignedHeader receipt time and PBTS rules.

Public history scheduling and dedicated Gateway pulls use admitted connections without waiting for seed dialing, initial Status, Archive lookup or an inventory response. Dedicated Gateways select only configured seeds. Connection maintenance owns dialing and lookup. Each history step uses the selected connection for all requests to its source and only admitted connections for other providers. If the selected path disappears, return to source selection without redialing inside the page. Configured Archives can serve as soon as they are ready. Other sources become eligible after the first Archive lookup and admission pass, including failed attempts. One cancellable inventory worker owns the per-peer transaction cursors and coalesces periodic and auction hints. At each sweep, discard cursors for peers outside the candidate set. Configured sources remain candidates during disconnection. A future auction can wake both workers. A history wake alone never starts an inventory sweep. Preserve the initial Archive routing wait, request budgets, per-source retries and the single history installation order. Stop all workers before closing their resources.

Publish SignedHeaders and transaction announcements through separate bounded queues. A full queue drops the announcement and increments its counter. The installed record remains available through ordinary history synchronization. Queue pressure never changes verification or installation.

Separate transaction inventory peers from history sources. Prefer configured Archives and keep configured candidates eligible while protocol discovery is incomplete. A connected peer advertising transaction inventory alone cannot supply header ranges. A peer advertising header ranges can participate without offering inventory. An explicit rejection of the header protocol suppresses retries on that connection until capability discovery changes. Do not request Status or report blocked history for that rejection. Preserve retry and failure reporting for supported services with missing or invalid data.

Select auxiliary evidence providers by advertised method. Record providers need availability, replay records and chunks. Direct witness providers need history manifests and chunks. Select witness relays and public key providers independently. Preserve the selected range source during discovery and allow a key-only peer to supply openings. Only use alternate chunk providers offering the chunk method. Apply the same verification to every source.

A verified SignedHeader can arrive before a peer installs its record. If a valid empty page agrees with that peer's installed progress, remain in `waiting_header`, try other providers and retry the missing suffix. Request Status when the peer claims missing progress it fails to supply. For headers overtaken by local installation, authenticate the overlap against installed history under the coordinator lock. Preserve conflict handling.

The node has one history scheduler. Its role loop consumes progress notifications and rereads current connection samples. A Core uses configured Gateways, a dedicated Gateway uses its configured sources and public history follows the capability rules above. Keep publication progress separate for each destination. A transient Open parent only guides its own request.

Schedule one signed record, bounded public page or atomic evidence range at a time. Compatible waiters for the same installed parent and missing record share the active step. The Host shares immutable replay downloads by PeerID and height. Cancellation of one waiter leaves other waiters running. An urgent source switch replaces the installation token under the node coordinator. Check that token, the full parent and the next height at each commit, including each record within a page. Recheck the target after installation. A replaced task cannot advance history or penalize its source. Authenticate signed overlaps even when another source finished first.

Coalesce identical targets. Try other allowed sources on failure and retain incomplete work if no update follows. Key a failed download by source, service, installed parent BlockID and next missing H. For publication use the destination and next missing record. A later advertised tip or a switch between existing paths leaves the ordinary deadline unchanged. Reset on actual progress, a new source, reconnection or rediscovered capability. Sample once per failure, uniformly from 80% to 120% of the base interval with an upper bound of 4 s. The bases are 250 ms, 500 ms, 1 s, 2 s and then 4 s, giving a final range of 3.2–4 s. One timer wakes the earliest pending attempt, even after the last announcement. An urgent Open can bypass ordinary backoff. A changed production claim requires immediate separate reconciliation. A failed recheck within backoff preserves the ordinary deadline. Installation wakes the next page and Validator catch-up publication. Refresh suspicious declarations with the rate limits in §4.2. Gateway reservation, registration and successful history reconciliation remain distinct production prerequisites.

After reconciliation, compare the actual installed Head and the latest cached sample on the admitted connection. Revisit a changed target through verified history. Recheck after Circuit preparation and L1 source confirmation, before constructing a fresh Open. Require a reconciled registered Gateway for the installed parent. A failed source cannot establish readiness. An unchanged failure does not veto another healthy source, even after its retry time. Compare every current eligible path against its PeerID, connection ID, full Head and revision before applying this rule. A previously checked connection reporting the checked local parent can reuse that check. Independently reconcile different commitments at the same height. A replacement connection or a changed commitment not already installed requires reconciliation regardless of the previous retry time. This check never changes an existing signing intent or prevents recovery of a saved Open or result.

### 8.6 There is no network Fork Choice

| Remote/Local Status | Behavior |
| --- | --- |
| Legal History Prefix Obsolete | Obtain the missing consecutive successors |
| Remote declaration is higher than H or higher than E | Only for notification purposes; for independent verification only, not automatically accepted |
| Incorrect network/parent anchor/signature or protocol invalid | Reject corresponding data; due to majority adoption by peers |
| Lack necessary historical authorization, parent state, or evidence | Bounded complementation shall not trigger a SAFETY_HALT due to unauthenticated conflict declarations; it shall continue to wait or safely halt according to the original rules even in the absence of necessary status or responsibility information. |
| True conflict signature with H (independently authenticated per the original unique responsibility domain) | Persist the original evidence and enter SAFETY_HALT as soon as both distinct headers authenticate under the historical Validator at that network and height. This check also applies before either body is available. |
| Certified specific items have conflicts with the locally certified history | SAFETY_HALT, no coverage for history |

The number of Peers, DHT routing results, maximum H/E, cumulative workload, and GossipSub propagation level are not factors in chain selection. Conflict evidence can be independently verified through restricted object services based on resource budget; no additional arbitration, evidence consensus, or automatic economic penalties are introduced. The unfinalized L1 reorg and FinalityTracker reconstruction do not affect CL/EL, CommitID, or signing responsibility; for complete authenticated Batch recovery/Accepted independent rollback rules, see §8.4.2 of this document.
## 9. Historical Data, Archive, and Snapshot

### 9.1 Data Authority and Service Scope

| Data Category | Source available / Retention constraints applied |
| --- | --- |
| Current Open / Plan / winning Bid / Selection / RecoveryNotice / Selected Reveal | Core Circuit and necessary recovery services, durable preimages, and historically certified closures; the old recovery cycles are archived by responsibility/audit, and there is no requirement for entering the Replay input for the final result |
| SignedBlock, historical snapshots, and attribution evidence have been installed together. | Full Node actual retention scope, Archive Node, local archive or authentication Replay DA recovery; maintain all three types of real data |
| Signed L1PublicationPlan / L1Anchor UPDATE vs. actual specification input | Precise preimage; recovered from P2P or Replay DA, non-replaceable |
| Ethereum History: Finality/Header/Fork/Successive History: Witness | Independent sources/historical object services and verifiable archives; can reconstruct the same facts, according to DA/ZK §10 authentication; not a substitute for signed preimages |
| It has been actually incorporated into regular transactions, MPT/IMT call data, RootIdentity, Outbox history, and system results | Complete original bytes or a deterministic recovery authentication relationship; no additional network service authority is added |
| Replay Record / Segment / Batch Manifest / Original Blob / Publication | DA Archive, the actual implementation of Ethereum and the official source of verification; P2P can transmit precise bytes in fragments, but does not constitute an official release; keep the original Blob and KZG Commitment/Versioned Hash as they are. |
| Accepted / FinalityTracker / History Registry Information | Independently certified Ethereum L1Settlement/History Registry facts and specific Accepted-finalized evidence; external index can be reconstructed |
| History: Witness / Snapshot | Obtained based on actual service capabilities, with independently certified parent/child anchors and status |
| No selected candidate | No public archiving required; retain locally and securely purge in accordance with §7.7 of this document |
| Node Key, OperatorKey, Internal WAL, Private SafeSigner Records, Management Interface | Prohibited from being publicly accessed via standard networks; protected instance failover follows original responsibility rules |

ContentHash, PeerID, Status, cache, and ordinary Receipts do not replace the original protocol signature, state, or finality proof. The same authentication preimage obtained from different data sources can be reused; the "NOT_FOUND" status does not prove that the entire network does not exist. Original invalid bytes cannot be reencoded; for objectively exceeding limits, only bounded authentication evidence required by the registered invalidity predicate is allowed; Replay DA preserves the canonical unsigned inputs for each installed height, including BuildContext, the Result signing preimage, candidate bytes, transactions and frozen plans. Only auction inputs carry a winning Bid preimage, a Selection, a signed `DecisionWindowStart` and applicable fault evidence. Live Notices stay in the delivery and local authorization paths. Derivable State Witness and execution results can be reconstructed according to the main specification §7.2 and DA/ZK §3, §8; the auxiliary History Witness is reconstructed based on the same facts as in §5.5, without being forced to publish repeatedly or fix as signature bytes. P2P services are not formal Ethereum DA, full proof, or long-term recovery guarantee themselves; the system-level archive obligation adheres to the main specification §7.2 and §8.3, and does not disappear due to Full Node pruning or cache eviction.

Prune Full Nodes only after verifying access to the necessary history. Archive Nodes store data to reconstruct historical states and Witnesses. The DA Publisher archives the original Blobs and Manifest in one S3 bucket before broadcast under DA/ZK §14.1. Retain the L1 identities and authentication evidence after release together with the historical version rules, signer keys and evidence. Merely storing decompressed Records or network ContentHashes cannot replace the recoverability of original Blobs. Independent redundant archiving and actual recovery verification precede the pruning of unique copies. HTTP/CDN/object storage/mirrors are only used for content addressing; authentication remains performed using original bytes, KZG, Ethereum authorities and the original codec and protocol versions as specified, without granting roles or payment rights. P2P data retrieval for Hidden Core remains Relay-only, with public network Peer connections not enabled for downloading DA/historical materials; access is obtained through approved Gateways or independently controlled L1/DA/archive adaptation boundaries on the same host, and external client permissions are not automatically extended to core P2P ACLs. Unverified external suggestions do not enter CommonHead.

### 9.2 Snapshot and Fast Synchronization Boundaries

V1 supports replay from Genesis, continuous H synchronization and authenticated snapshots. Snapshot acceleration requires a specific Accepted-finalized StateAnchor (DA/ZK §14.1) matching the approved network, Genesis and Settlement instance. Open the trusted Settlement proxy and its full record in the authenticated historical state. Recompute AcceptedID with that record’s own `ProofConfigHash` and preserve it when later versions activate. Peer declarations, a Safe tag, ordinary receipts and self-reported roots cannot replace it. The authenticated consensus header and BlockID fix CL time and the applicable version. The actual execution header fixes the last applied EL fork. These may differ at a CL-only checkpoint. Restore historical role and key bindings, including canonical Pending openings, preserving order, duplicate rules and deadlines. Restored keys must pass the eligibility checks for each subsequent Open. Keep the material required to verify unresolved signatures, historical records and pending proof tasks. Fragmentation and recovery limits are validated independently of the snapshot's authority.

```text
Fetch and authenticate concrete Accepted-finalized StateAnchor
    -> bounded Snapshot/manifest fetch from configured sources
    -> independently recompute CL SMT and EL MPT roots; check reachable state
    -> verify H/E, signed CL time, last applied execution header and invariants
    -> authenticated joint installation at snapshot H (no replayed payouts)
    -> common Replay Import from H+1
```

The import must independently recompute the two items CL SMT and EL MPT. It includes verification of reachability, actual H/E, BlockID/execution hash, economic/permissions/bridge/paid status, as well as the necessary historical Header from real anchor authentication (including BLOCKHASH window), parent L1Anchor, Outbox, and archive closure. Snapshot can only be installed jointly when there is no conflict with authenticated history and the pending signer/CommitID responsibilities have been safely resolved. It cannot cover the submitted state or re-execute payments. Unverified historical input cannot initiate subsequent execution or signing; independent DA replay verifies all Batches in the skipped ranges separately from snapshot installation. Before GC, the necessary history and preimage reachability must be verified, and FinalityTracker will be rebuilt independently.

### 9.3 Legacy Migration Isolation

P2P only provides new independent Genesis and subsequent H;E. Starting from the new Genesis with G=sourceHeight, there is no P2P/synchronous/blocks/transactions/Receipts/Log/historical hash reading or concatenation during the operation of the old chain. Even if the ChainID is the same, network instances, caches, routing, domains, and history are strictly isolated. The offline audit of the old chain according to the main specification §11, l2state dual/three-node and old bridge cases are not replaced by the network. Old EVM signatures may still be valid under the same ChainID, and isolated network instances cannot automatically eliminate the risk of ordinary signature replay; the original G-H migration handling and read-only check startup must be satisfied.
## 10. General transaction distribution and unified TxPool

### 10.1 Single TxPool and Access Rules

```mermaid
flowchart LR
    RPC["JSON-RPC rawtx"] --> A["Unified TxPool Admission"]
    G["Gossip rawtx"] --> A
    P["Direct Pull"] --> A
    A --> T["geth TxPool + Metis DA Access"]
    T --> B["Sequencer Candidate Builder"]
    T --> N["Transaction Propagation"]
```

RPC submission, public Gossip via the Gateway and Direct Pull use the same local Geth transaction pool. Preserve standard transaction parsing, signing, replacement, nonce and balance checks. Include the Metis DA budget under Main Spec §3.7–3.8. Executor submissions follow the same local policy as other transactions. A successful `eth_sendRawTransaction` reports local acceptance alone.

For admission and pending queries, estimate the next execution time as `max(checkedAdd(parentEL.Time, 1), localNow, parent.Time)`. Check clock, prebuild and overflow limits. Select the predicted protocol version, execution fork, due transitions, meter and fees in isolated state. An unsupported version makes that prediction unavailable. Expose only the executable contiguous nonce prefix as pending. Retained transactions can become eligible again.

**Local cumulative funding budget.** Use the applicable parent state, fee quote and execution rules together with Geth balance and replacement checks.

```text
PoolRequiredCost(tx, context) = StandardRequiredCost(tx, context)
                            + EstimatedDAFee(tx, context)
```

The standard sections retain the original semantics of value, fee cap/gasLimit, and the actual budget for resource costs, with no additional billing. The DA section calculates independent additional fees based on the same applicable Meter and quote (not related to the execution of Gas). For accounts with pending sequences, this cost maintains bounded cumulative overhead, balance eligibility, and the difference between Nonce replacement and the removal of the replaced item (after adding the new item), covering individual access, existing pending, Queued→Pending upgrade, eviction/replacement, account balance, price changes, and recheck after a version change. The actual cost/ cumulative check insertion point used by geth is only added once during RPC or a new transaction entry. Using secure integer calculations and the original pool policy, not meeting the local cumulative budget does not mean the native transaction is permanently invalid. Candidate builds and actual execution still verify the cost eligibility of each transaction by using the frozen Open and the actual order state; the pool estimation cannot replace actual charges or introduce new consensus validity predicates.

`CommonHeadUpdated` (§8.5) also covers CL-only changes. Refresh the parent context and invalidate derived prices, measurements, budgets and eligibility when their inputs change. Authenticated source facts can remain cached under their execution hash. Re-read the joint Head to recover missed notifications. Before every Bid, filter again under the actual Open even if an earlier Attempt had the same parent. Recompute each sender's executable prefix against that fork, the post-transition state, gas limits and DA price. Preserve the candidate bytes and quote once signed. Execution checks the full ordered input again.

**Executor integration.** [Executor specification](../executor/README.md) §2/§9/§13 features shared Head snapshot reuse, continuous H/real NORMAL authentication history reading, complete Receipt/Envelope and necessary historical state proof interfaces; notifications only trigger replenishment, and self-reported Status/candidate/half-installed data message indices are prohibited. Executor is submitted via a regular node `eth_sendRawTransaction` or an existing publicly available rawtx entry point. The original bytes of actual IMT/MPT calldata remain unchanged, and are determined by the same TxPool/DA eligibility, network budget, and Sequencer’s independent selection; there is no requirement for mandatory inclusion or independent execution channels. Broadcast/ACK/pool status is not equivalent to actual inclusion. Public Tile/RootRef/Evidence are provided by independent HTTP Object Storage/CDN services, without adding Gossip Topic, DHT KV, Wire Schema, or core ACL permissions. T13/T25 combine authentication reading, normal transactions, historical recovery, and resource isolation evaluations; EX does not replace this specific V82–V91.

### 10.2 Push + Inventory/Pull

| Scenario | Processing |
| --- | --- |
| Within budget normal transactions | Public nodes/Gateway: Propagate a complete rawtx per message without an SSZ outer layer after verification; Hidden Core: Only retrieves/submits rawtxs within the bounds set by the Gateway |
| Legal major purchase with ultra-high budget | TxPool access event triggers bounded behavior: `AnnounceTransactions`, connected to Peer, enables on-demand direct pull. |
| Create new connection and retrieve necessary data periodically | Bounded `GetTransactionInventory`, no unbounded full-pool synchronization |
| Missing transaction | `GetTransactionsByHash`, batch quantity and total byte budget |
| Received the transaction | Recalculate Ethereum TransactionHash, actual admission, and local deduplication |
| Local replacement/elimination/re-verification | According to TxPool strategy; not used for chain rollback |

**Original transaction encoding.** `RawTransaction` uses the Ethereum standard transaction envelope under the applicable fork rules. Legacy uses RLP encoding; EIP-2718 typed transactions use the transaction type bytes and the payload defined by that type (current EIP-2930, EIP-1559, EIP-7702, etc., use RLP payload). There is no assumption that all future types will be RLP, and the support for a particular encoding by the network does not activate new transaction types. The same specification transaction bytes are maintained among RPC, Gossip, Direct Stream, Txpool, and candidate preimages. For standard transactions without an external Sidecar, the locked geth `types.Transaction.MarshalBinary()` / `UnmarshalBinary()` is reused, and `rlp.EncodeToBytes(tx)` is not used to replace the original envelope encoding of typed transactions; full boundary verification and specification encoding are required after receipt, and appending extra bytes or re-encoding non-specification encodings as valid input is prohibited.

**Single Push and submission.** Each message in the public `tx/1` Topic contains exactly one complete rawtx in `Message.Data`, without SSZ Container, Offset, custom transaction headers, or additional hashes, and is uncompressed; the encoding of upstream messages on GossipSub remains unchanged. The business request body for `SubmitTransaction` also uses rawtx directly, bounded solely by the protocol methods and frames described in §4.3 of this document, preserving bounded requests/responses and termination states; compression is prohibited for a single Submit request body (§4.6 of this document). Hidden Core uses corresponding Direct Streams via designated Gateways and does not participate in public Topics. Both paths first check the actual byte limit, then parse and verify transaction signatures, and finally enforce unified TxPool admission.

**Structured Trading Messages.** The following represents the logical SSZ Schema: precise type widths, maximum limits for List/ByteList, method identifiers, termination states, and frame mappings are defined by the wire specification.

```text
TransactionAnnouncement = Container(tx_hash: Bytes32, tx_size: uint32)
AnnounceTransactions = List[TransactionAnnouncement, MAX_ANNOUNCEMENTS]
TransactionInventory = List[TransactionAnnouncement, MAX_INVENTORY]
GetTransactionsByHash = List[Bytes32, MAX_REQUEST_HASHES]
TransactionsResponse = List[ByteList[MAX_TX_SIZE], MAX_RESPONSE_TXS]
```

`GetTransactionInventory` Please include the applicable bounded quantity/byte budget and necessary pagination parameters, and the response shall be a bounded Inventory. The batch request/response are organized according to the Wire Frame and termination status in §4 of this document. AnnounceTransactions, Inventory, and request control parameters are not allowed to be compressed; the independent SSZ data payload in TransactionsResponse can be compressed under the conditions in §4.6 of this document, and can be parsed according to the bounded Schema after full decompression. Each ByteList in the response is a complete rawtx, without converting transaction fields; the receiver uses geth `tx.Hash()` to recompute the Ethereum TransactionHash, matching the Hash set of this request, without relying on the response position or self-identification. Unrequested, duplicate, or incorrect preimages are rejected. Partially valid results that can be returned independently are allowed, with a clear termination status, and missing items can be retried within a bounded range. The size hint is only for scheduling purposes; the actual length and cumulative byte budget are independently verified. If the capacity of a single Frame is insufficient, a bounded multi-Frame recovery is performed according to §5.3 of this document to restore the complete object, without reducing the accessibility of the maximum legal transactions.

**Hash and Sidecar boundaries.** `TransactionHash` is an Ethereum transaction identity calculated according to standard transaction rules; `GossipMessageID` is only used for deduplication of network-spreading bytes; SSZ `hash_tree_root` is only applicable to relevant native SSZ commitments, and the propagation of ordinary transactions does not add new SSZ Root or signatures, nor does it alter the execution transaction root, DA measurement, or candidate preimage authentication. If a future execution fork supports transactions that require an external Sidecar (such as Blob transactions), the network representation, Sidecar acquisition, binding verification, resource limits, and full access paths must be frozen separately; the network representation with a Sidecar must not be mistakenly identified as `RawTransaction`, direct Keccak256 computation as TransactionHash without full network encapsulation is not allowed, and the transaction type cannot be implicitly enabled or disabled through this clause.

Active `AnnounceTransactions` Sends a bounded TransactionHash list and necessary size hints to connected Peers that support the transaction protocol; new legal large transactions can be discovered without waiting for a new connection. The receiver only checks local missing and budget-compliant Hash values. Use `GetTransactionsByHash` to obtain the original transaction and recalculate the Ethereum TransactionHash, verify the actual length and unify the access requirements. Active announcements can be combined or limited by resource, and when missed, it can be replenished through a new connection or a periodic bounded Inventory; it does not guarantee that all Peers receive them. If acquisition is incomplete, false announcements, or temporary unavailability occur, no transaction existence or inclusion is established. The Inventory only announces the current available TransactionHash list and necessary size hints; it is not a global transaction pool snapshot, and no unlimited memory reservation is made based on self-reported Hash. Unified access events are event-driven and applicable to propagation (Hidden Core’s Push/Inventory is controlled by a designated Gateway and applies to controlled services, not public Gossip Peers). Combined with Gossip’s existing cache, the sending source, and application idempotence, it suppresses infinite repeated broadcasts. Receiving the same transaction already propagated is not published again through three different entry points; Gossip verification and TxPool notification are coordinated with bounded limits, avoiding circular waiting or double inclusion in the pool. Transactions within the legal protocol capacity cannot be implicitly classified as EVM illegal due to Gossip limits, and a Direct Pull path must be available. There is no permanent global deduplication table, and it does not guarantee consistency or timely inclusion of the global TxPool.

### 10.3 Network Failure and Local Pool Policies

| Scenario | Category |
| --- | --- |
| Objective illegal transaction codes, identifiable illegal signatures, or incorrect networks | REJECT / Corresponding controlled scoring |
| Does the transaction type allow this? | Apply the selected fork rules. Defer the decision when the historical context is unavailable. |
| Balance, DA fees, nonce, replacement price, capacity does not meet local pool requirements | IGNORE/Local rejection; no automatic punishment of relay nodes |
| Repetitive, outdated, and insufficient temporary resources | Idempotent Ignoring or Local Backoff |

Local status/price/TxPool policy differences do not prove the maliciousness of other peers; a normal network rejection does not alter the legitimacy of the original EVM, actual costs, or genuine receipts.


The Archive recovery snapshot stream uses the request sequence `AcceptedID[32] || RegisteredID[32] || byteOffset:uint64-le`. An offset is aligned to the existing 64 KiB history chunk size. The response contains one chunk and a shorter successful response terminates the file. The request uses the background stream budget. The receiver uses the local approved checkpoint identity and validates the final snapshot and both state roots before installation.
