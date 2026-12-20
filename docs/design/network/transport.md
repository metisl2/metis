# Network Identity, Connections, and Wire Protocol

[P2P Network Specification](README.md) / [Design Audit Index](../README.md)

Verify instance isolation, role access, and message encoding.

Implementation entries: [p2p/host.go](../../../p2p/host.go) / [p2p/wire.go](../../../p2p/wire.go). Development evidence: [M4 Specialized Dual Relays](../../plans/m4.md#two-dedicated-relays).

## 0. Specification level, design boundaries, and terms

### 0.1 Specification Hierarchy

Inherits the layers of Protocol Invariant, Protocol Semantics, Implementation Baseline, Activated Rules, and Verification Evidence from the main specification §0.2. This document defines the behavior and engineering baseline of P2P; logical names, interfaces, pseudocode, and example protocol paths are not equivalent to frozen machine encoding. Actual implementation must not implicitly replace the selected direction with parameter testing as a justification. This document uses "This Document §" for its own provisions, and "Main Specification §" for provisions in the Metis main specification; the main specification defines T/L work packages, V01–V81, and G access controls; Appendix B of this document defines V82–V91, and Appendix C defines cross-module interfaces and joint acceptance.

| Level | Responsibilities |
| --- | --- |
| `ProtocolVersion` | Selects native consensus, roles, candidate commitments, signatures and state transitions at the execution time of each Attempt |
| Execution rules | Derive the historical Ethereum fork, Geth differences, transaction rules, DA fees and EL transitions from the selected protocol version and runtime chain configuration |
| `DACodecVersion`, `HistoryVersion`, `ProofConfigHash` and `ScheduleCommitment` | Identify the replay codec, Ethereum authentication rules, version-specific proof configuration and schedule prefix independently. See [DA and Proof](../da-settlement/README.md). Peer reachability provides no DA authentication. |
| Wire methods | Coordinate protocol IDs, topics, SSZ framing, compression, delivery limits and capabilities independently of native activation |
| Local Execution Configuration | Peer, Address, Priority, Caching, Throttling, Health Clock, Operating Budget and Monitoring; No changes to historical validity |

The original byte binding in `PayloadInputCommitment` belongs to native consensus (§5.1). Wire encoding and acquisition choices preserve the native SSZ root, BlockID, signing digest, state root, signature and funding rules.

**Hash Algorithm Boundaries:** Inherits from the main specification §9.3.1; the native `OriginalBytesHash` / `PayloadInputCommitment` and Wire `ContentHash` / `ChunkHash` / `GossipMessageID` use the Keccak-256 of their respective independent domains. The native and Wire standard SSZ’s `hash_tree_root` (if used) maintains SHA-256 Merkleization. The libp2p PeerID, DHT routing, transport security, and Ethereum transaction/proof-of-work original algorithm remain standard; no negotiation of a universal hash algorithm is required.

### 0.2 System Boundaries

Metis is a single active Validator, licensed Sequencer, independent EVM executor, and CL/EL joint submission system. `S=H`, with ONLY NORMAL mode advancing real E. It transmits the necessary canonical representations of all three types of results, ordinary transactions, and verifiable historical materials via P2P; it does not establish a second set of states, roles, signatures, assets, or finality authority.

- PeerID, network routing, connections, GossipSub Mesh, Peer Score, Status, self-reported Head, transmission ACK, and receipt logs are not native signatures or status proofs.
- No additional network consensus, Fork Choice, mandatory inclusion, distributed receipt arbitration, automatic role takeover, or network penalty states are added. An Attempt without a Bid can still be safely closed by H and retried; once selected, the winner is not changed, the existing deadline is not altered, and a new Attempt is not initiated. The new delivery window after shutdown is only authorized by the original H Validator in §2.9 of the main specification to sign the RecoveryNotice; network retries or a single Sequencer restart cannot be extended automatically.
- Do not include the reception time, compressed bytes, connection status, network failures, or physical disk failure events observed by P2P in the independent validity predicate of the complete ZK. The complete proof still verifies the signed preimage, actual validity, and full conversion; the operation/failure evidence confirms the true delivery and physical recovery.
- The Validator/Sequencer is a Hidden Core Node: direct public connection is prohibited, public DHT/GossipSub participation and address publishing are not allowed; the dedicated Relay Gateway serves as the public network boundary. Relays are non-authoritative infrastructures that can be attacked, audited, or interrupted; they cannot prove receipts, replace native signature verification, or change deadlines. The Relay operator can monitor the access exit IP and traffic metadata; this specification is not an anonymous network.
- The Validator remains the sole authority for decision-making on receipts; other nodes generally cannot prove that they actually received items on time or intentionally conceal illegal Reveal. DHT/GossipSub does not provide a unified view across the network, nor does it offer guaranteed delivery, absolute UTC, Sybil identity costs, or permanent data availability. Network partitions can lead to downtime; safe shutdown is possible when the responsibilities of pending issues are unclear.
- The MPT/IMT Proof of Bridge is actual normal transaction calldata; the network only transmits the original data. Complete business parameters such as SourceDomain and expectedFeeVersion must not be modified by the network or SDK. Switching the source instance does not alter the original transaction bytes. The L2 hard fork conversion and historical Hub Schema decoding are performed by the source STF. P2P does not introduce new Wire or state authority; no new bridge message queues, mandatory message progress, or Root Oracle are added. L1Synchronizer uses the independent authentication of Ethereum historical sources; P2P data does not replace real authentication. FinalityTracker remains a non-consensus derived index.
- Executor Service is an independent chain-based bidirectional service (automatically from E→M, and on demand with public proof data from M→E). Common history is obtained through the protected/public read interfaces of verified Full/Archive Nodes. Ordinary rawtx goes through the existing TxPool; no new Wire, core role ACLs, transaction priorities, or Root Oracle are added. Merkle Tiles/CDN does not constitute P2P authentication or a formal DA.

- P2P and Ethereum DA both use the node Replay Import Pipeline; the formal DA only involves Ethereum Blob + official publication. The Go DA Tool and Rust Prover operate asynchronously based on a shared installation history and are not part of the real-time signing dependencies of Validator/Sequencer. P2P does not participate in on-chain publication or Prover authorization, nor does it replace L1 operation permissions with the identity of a node network.
- L1PublicationPlan fixes the signed Anchor and specification inputs; the replaceable History Witness is independent of the original signature and Replay bytes. Independent Ethereum verification must still be completed before the actual signature is applied.

### 0.3 Terminology

| Name | Standard Meaning |
| --- | --- |
| `NetworkInstanceID` | Identity of independent network instances determined prior to Genesis; not EVM ChainID |
| `NodeKey` / `PeerID` | Independent persistent Ed25519 network private key / network identity derived from its public key |
| `RolePeerRecord` / `RolePeerRouter` | OperatorKey: Signature record binding KeyID to the core network PeerID / Local relay routing auxiliary module; not part of CL |
| `Hidden Core Node` | Only the Validator/Sequencer for P2P connectivity can be connected via a specified Relay Gateway; no direct public listening or direct connection between cores is required. |
| `Relay Gateway` / `Relay ACL` | Independent public network boundary node / Bounded network permissions derived from authenticated CL roles and signature-based routing; neither is a consensus authority |
| `Reservation` / `Circuit` | Relay v2 retains inbound relay resources and end-to-end secure libp2p connections established via Relay; neither indicates successful delivery nor consensus. |
| `SignedHeader` | Existing network projections of UnsignedNativeBlockHeader and its original ValidatorSignature; no additional signatures added |
| `GossipMessageID` | Reuse ID for binding the network, Topic, and full dissemination bytes |
| `RawTransaction` (rawtx) | Original bytes of the Ethereum standard transaction envelope that applies under the selected execution rules; does not include the network Frame, SSZ outer layer, or external Sidecar |
| `ContentRef` / `ContentHash` | Non-authoritative raw byte addressing description / Keccak-256 domain isolation summary |
| `ObjectDescriptor` | The original byte descriptor from the native candidate commitment authentication, distinct from non-authoritative Wire ContentRef |
| `ChunkManifest` | Network sharded directory for large objects; no new Merkle Tree consensus added |
| `CompleteReceivedAt` | The receiving coordinator observes the time when the complete application-layer raw bytes required for delivery are available; only after verification is it determined that they correspond to a legitimate identity and delivery. |
| `DeliveryRecord` | Preimage and receipt, stages, authentication, and durable local records related to recovery |
| `RecoveryNotice` / `RecoveryRound` | Main Specification §2.9: The original Validator signature restores the window authorization/monotonic recovery rounds within the same Selection; the original delivery window is 0, with no additional H/E/Attempts. The RecoveryNotice in network delivery/queries is abbreviated as the full SignedRecoveryNotice containing the original Validator signature; the field table in §7.9 of this document lists only the signed payload. |
| `DecisionWindowStart` | The actual decision window start committed by the Result body. Installed history uses this timestamp and the original Selection and RevealWindow to verify the decision. |
| `NetworkPriority` | Critical/High/Normal/Background local resource categories; not the primary specification P0–P3 contract security levels |
| `CommonHead` | Independently verified, immutable CL/EL anchor snapshots that are installed and atomically published as a result of a durable installation with the same CommitID; not a Peer self-reported Head |
| `CommonHeadUpdated` | Local progress events after the release of the co-head atom; including CL-only commits, not consensus items |
| `ExecutionTime` | The Open and the signed result carry the same time. The receiver verifies it against the authenticated context and resolves the native version locally. |
| `HistoryWitness` (History Witness) | Auxiliary proof/Header/subsequent materials for certifying historical facts of Ethereum; can replace the same fact and does not enter native signature, CandidateInput descriptor, or mandatory Replay Record |
| `Replay Import` | The source history authentication shared by P2P and the official Ethereum DA, as well as the CL/EL STF replay and common installation entry, rather than an additional state database |
| Accepted, Safe and Finalized | L1Settlement observations and authenticated anchors per DA/ZK §13.1. Standard EVM `safe` and `finalized` resolve installed execution anchors under Network §8.4.2. |
| `DA Batch` / `Publication` | Registration of the logical Record set and actual official L1 Blob under the [DA and Proof Specification](../da-settlement/README.md); different from Wire Frame/ChunkManifest; no new formal registration is created within P2P |
| `PoolRequiredCost` | Standard trading pool budget plus local pending transactions budget applicable to DA fees; does not replace execution validity |
## 1. Technical baseline and overall architecture

### 1.1 Selected project baseline

| Field | Implementation Baseline |
| --- | --- |
| Go P2P Framework | `github.com/libp2p/go-libp2p` and CL/EL unified Host |
| Node Discovery | `github.com/libp2p/go-libp2p-kad-dht`, independent Kademlia DHT, only for public network Peer Routing; Hidden Core Node disables DHT |
| Publish-Subscribe | `github.com/libp2p/go-libp2p-pubsub`, GossipSub (with at least v1.1 rating and similar protection capabilities), independent instance protocol and Topic; only public nodes/Gateway participate in the Mesh |
| Network Identity and Addresses | Ed25519 Node Key, PeerID, Multiaddr, Identify, Ping |
| Preferred Transmission | Public connection and underlying connection from the core to the designated gateway: QUIC v1 / UDP, QUIC TLS 1.3, QUIC native Stream |
| Fallback transport | TCP with Noise and Yamux on explicitly configured endpoints. Core-to-core Circuits negotiate their own end-to-end Noise and Yamux. |
| Core topology | Hidden Core Node + one or two private or two public dedicated Circuit Relay v2 Gateways; static Gateway entry, automatically derived Relay ACLs, pre-built Circuits, no core IP allowlist or direct connection fallback |
| Character Connection | SignedRolePeerRecord + RolePeerRouter; The core routing only uses the Circuit addresses of approved gateways |
| Application Encoding | Native SSZ and structured Wire SSZ; independent specification objects retain their original encoding, while single rawtxs are transmitted directly without an SSZ container |
| Stream Framing | Shortest valid Uvarint length prefix, protocol-specific Frame, single-service Stream request response |
| Network Compression | Zstandard, `github.com/klauspost/compress/zstd`; Control messages and Gossip are not compressed; real-time data is compressed based on performance conditions, and large background objects defaultly attempt independent compression; uncompressed fallback must be supported (Section 4.6 of this document). |
| Gossip Authentication and Deduplication | StrictNoSign, no Publisher or Author/Seqno; content is deduplicated using Keccak-256, with independent authentication via native signature |
| Bidding | Certified Direct Stream main delivery on the end-to-end Circuit; Gateway public dissemination of Open/Selection/winning Bid and applicable RecoveryNotice; durable ACK and preimage recovery |
| Block and Synchronization | SignedHeader for priority announcement, Body/Original Pull, and sequential ConsensusHeight H synchronization; P2P/DA for joint Replay Import; FinalityTracker independent of CommonHead |
| Content Services | Response to content addressing requests for connected nodes and configured Archive Nodes, with ChunkManifest if necessary |
| Trading Pool | geth TxPool + Metis DA access delta; Push + Inventory/Pull |
| NAT | Hidden Core Node is forced to be a Relay-only node; AutoNAT, Hole Punching/DCUtR, mDNS, and any public Relay discovery mechanisms are disabled. Common public nodes, on the other hand, support AutoNAT and optional public Relay/Hole Punching. |
| Resource protection | Connection Gater, Resource Manager, Connection Manager, Metis Network Scheduler, Application Validator |

Specific requirements depend on the version/commit, Go toolchain, and supported protocols and configurations. These must be locked and verified in T01/T13/T24. Default configurations should not be relied upon to ensure production safety and performance.

### 1.2 Module Structure

```mermaid
flowchart TD
    C["Native Auction / SafeSigner / CL+EL Commit"]
    X["geth TxPool / Execution"]
    L["L1 Synchronizer / Independent History Witness"]
    D["Ethereum DA / DA Archive / Derivation"]
    I["Common Replay Import / Native Verification / CommitSignedResult"]
    F["FinalityTracker: Non-consensus confirmation index"]
    A["Auction Delivery / SignedHeader"]
    S["H Range Sync / Object Service"]
    T["Transaction Network"]
    C <--> A
    C <--> I
    I <--> S
    D --> I
    L --> I
    D --> F
    I --> F
    X <--> T
    L <--> S
    A --> W["Wire Codec: SSZ / Raw Bytes / Framing / Zstd"]
    S --> W
    T --> W
    W --> H["Hidden Core: Unified libp2p Host / Scheduler"]
    H <-->|"Outbound connection / Reservation / Circuit"| R["Specialized Relay Gateway: ACL + Public Data Boundary"]
    R <--> P["Public libp2p: Kademlia DHT / GossipSub / Sync"]
    R <-->|"End-to-End Circuit"| H2["Other Hidden Core Hosts"]
    Q["Underlying QUIC v1 or TCP / Noise / Yamux"] --- R
```

Each node still uses a unified go-libp2p Host; CL/EL does not create a separate devp2p network. The Hidden Core and the public Gateway are different network endpoints/deployment responsibilities, and they do not share the Node Key or OperatorKey. The Gateway can share address space with the Full Node, but must isolate the core relay quota and public services; the deployment must not allow public services to directly access the core Host. Geth reuses execution, transaction pools, databases, and RPC capabilities, and disables devp2p/RLPx, discv4/discv5, independent EL network synchronization, and the Downloader's Head selection path. The standard execution semantics remain unchanged.

### 1.3 Functional Scope

The DHT is used for peer routing only. V1 excludes DHT value and provider records, IPFS/Bitswap, registration of on-chain network roles, custom encryption/multi-stream protocols, direct browser connections for WebTransport/WebRTC/WebSocket, custom tunnels or Sentry protocols, independent geth Snap Sync, unauthenticated Snapshot quick start, a unified network transaction pool, and a new receipt proof consensus. The libp2p upstream internal protocol encoding remains unchanged; the Metis custom application protocol does not include a Protobuf Envelope.
## 2. Network instances, node discovery, and connection topology

### 2.1 Independent Network Namespace

Application streams negotiate an exact `/metis/<method>/<version>` ID. Method IDs are shared across networks. Status checks the instance and both genesis commitments even when EVM ChainID is shared. Each method declares its own version, currently `1.0.0`. There is no fallback to older IDs. A Peerstore protocol match indicates service support only. All business streams require a [verified connection](#42-status-and-capability-negotiation).

| Namespace | Methods under that namespace |
| --- | --- |
| Root | `status`, `head-update` |
| `routing` | `register`, `lookup` |
| `auction` | `open`, `bid-update`, `selection`, `l1-witness`, `publish`, `active`, `object` |
| `history` | `manifest`, `witness-page`, `chunk`, `publish`, `signed-replay`, `archive-witness-relay`, `authentication-evidence`, `finalized-manifest`, `headers-by-range`, `availability`, `replay-records` |
| `recovery` | `decision`, `snapshot-page` |
| `key-reveal` | `announce`, `inventory`, `get` |
| `public-keys` | `get` |
| `tx` | `submit`, `announce`, `inventory`, `get` |

DHT and GossipSub negotiate their own public namespaces independently of application admission. Their protocol IDs and all public topics bind the complete Status identity in field order. Encode each 32-byte component as 64 lowercase hexadecimal digits without `0x`. Changing either Genesis isolates public discovery and gossip even when the instance and EVM ChainID are reused. Peerstores and caches remain local to that network. The full topic enters GossipMessageID. This isolation does not change the EVM transaction signing domain.

```text
/metis/status/1.0.0
/metis/head-update/1.0.0
/metis/auction/bid-update/1.0.0

public = /metis/<NetworkInstanceID>/<ConsensusGenesisID>/<ExecutionGenesisHash>/public
<public>/kad/1.0.0
<public>/meshsub/1.1.0
<public>/auction/1
<public>/block/1
<public>/tx/1
```

The `auction/bid-update` method uses the uncompressed control framing over an authenticated Validator–Sequencer circuit. Encode an SSZ `RoleRequest` with the Sequencer's SignedRoute and one complete SignedBid in Body, bounded by the same control limit as the Open response. The receiver verifies that the route belongs to the actual sending PeerID and the permanent index in the bid. The response is a single byte followed by Terminal. Byte 1 acknowledges a durable receipt or exact retransmission. Byte 2 rejects the fifth distinct proposal by that member. Other rejected requests fail the stream. An acknowledgment grants no selection or signature validity. A lost response permits retrying the exact signed bytes during the same signed window. The [auction coordinator](auction.md#73-biddeadline-and-freeze-barrier) handles ordering, acknowledgments and deadlines.

Public auction announcements share `auction/1`. The core RolePeerRecord is exchanged through a restricted routing service. The public mesh negotiates only the GossipSub protocol under this public prefix. The underlying libp2p transports retain standard protocols such as Identify, Ping, Noise, QUIC TLS and Yamux. Native messages still require verification against the authenticated network and parent. [Stream names](../../../p2p/host.go) / [Public host and topics](../../../p2p/public.go)

### 2.2 Kademlia DHT

| Capability | V1 Behavior |
| --- | --- |
| FIND_NODE, Peer Routing | Enable; Obtain candidate PeerID/address, address by known PeerID |
| Bootstrap, Route Table Refresh | Enabled; bounded concurrency, random target search, periodic updates |
| PUT_VALUE / GET_VALUE | Disabled, including role records, business content, and public key KV lookup |
| ADD_PROVIDER / GET_PROVIDERS | Disable |
| Roles, Sections, Transactions, States, DA | Do not store in DHT; do not establish authority from DHT |

The public host uses Server mode with the public protocol prefix in §2.1 and disables value and provider records. Configure stable, reachable public peers as Bootstrap peers. Hidden Core Nodes publish their routes only through the restricted Gateway service. DHT addresses are dialing hints, and the caller authenticates the target PeerID during connection. [Public DHT implementation](../../../p2p/public.go)

### 2.3 Hidden core nodes and dedicated Relay Gateway

```mermaid
flowchart TD
    subgraph Core["Hidden Core: No inbound access from the public network, no direct connection between cores"]
        V["Active Validator"]
        S1["Sequencer A"]
        S2["Sequencer B"]
    end
    V -->|"Active outbound"| R1["Relay Gateway A"]
    V --> R2["Relay Gateway B"]
    S1 --> R1
    S1 --> R2
    S2 --> R1
    S2 --> R2
    R1 <-->|"Public object sharing and access"| N["Public libp2p network"]
    R2 <--> N
    N --- B["Bootstrap / DHT Server"]
    N --- F["Full Node"]
    N --- A["Archive Node"]
    N --- P["Prover / Proof Generator"]
```

| Node Responsibilities | Network Policy |
| --- | --- |
| Validator | Hidden Core; actively connects to the designated gateway, creates a reservation, delivers using a end-to-end circuit with a permitted Sequencer, and sends the public object to the gateway |
| Sequencer | Hidden Core; also uses the designated Gateway for active connection, with a pre-built Circuit connected to the Validator; synchronizes through the Gateway, receives transactions, and submits Bid/Reveal |
| Relay Gateway | Accessible for public monitoring; dedicated Circuit Relay v2 service, dynamic role ACL, controlled core access, and public object service/Gossip; no OperatorKey, no signing, fault attribution, or state authority |
| Full / Archive Node | Public DHT/Gossip, continuous H independent replay, actual retention range and long-term data services; direct access via core Relay is not allowed |
| Prover / Proof Generator | Submit regular transactions on the public network to obtain verifiable historical records; network capabilities do not grant permissions to native roles, L1 DA publishing rights, or L1 formal proof submission rights |
| Executor Service / Client SDK | Through RPC/public data services of ordinary nodes, obtain authentication history and submit rawtx; Tile can be obtained via independent CDN; no core Relay/auction permissions, no network privileges |
| Bootstrap Node | Stabilize the public DHT entry point; do not connect directly to the target as a core node. |

The P2P outbound of Hidden Core only allows the configured dedicated Gateway (PeerID and the inspected Multiaddr). Only Circuit Relay v2 via the designated Gateway is used between cores; direct dial-up between public or private cores is prohibited as a fallback. The Gateway can share an address with a public Full Node, but its private core services must be isolated from the public Gossip/object services. Core Reservation/Circuit is not exposed to ordinary public Peers, nor are any transfer services, address queries, or transparent proxies to cores provided. Cores do not directly participate in public DHT, Gossip Mesh, or public Peer discovery and services. Under the conditions of an honest Gateway, isolated inspection configuration, and no bypass leakage, the public network only obtains the Gateway’s public address and the native objects that are allowed to be exposed. Non-P2P traffic such as external Ethereum sources/RPC, proofs, and operations are still handled according to their respective specifications and security deployments, and there should be no leakage or exposure of core P2P/management listening due to these paths. This regulation does not prohibit independent L1 Synchronizer from verifying external Ethereum data.

For private operation configure one or two distinct Gateway PeerIDs. For public operation configure two distinct Gateway PeerIDs. Count addresses of one peer once. A single private Gateway needs no other seed. A hidden Validator can synchronize transactions and reveals through these direct connections while remaining outside public discovery, gossip and RPC. A private Gateway restricts exchange to registered routes and accepts local submissions via loopback or IPC. A public Gateway relays reveals and exposes no submission RPC for them.

For public production, at least two independent fault domains must be equipped with dedicated Gateway entries for each core node (operational and network independence must be verified during deployment). Maintain outbound gateway connections, scheduled renewals, and necessary end-to-end Circuit services. Each actual bidding Validator–Sequencer pair must have at least two mutually approved and accessible common Gateway paths. An independent fault domain does not simply mean each node has two non-overlapping Gateways. Cold start, rotation, and recovery do not rely on core IP or public DHT lookup. Gateway configuration only manages available relay entries, and no coordination of core IP allowlists is required among different operators. IP/range restrictions can serve as anti-abuse budgets, but are not role authorization credentials. A Gateway failure only affects functionality and does not alter the original history, role, or established responsibilities.

### 2.4 Circuit Relay v2 and Connection Lifecycle

```mermaid
sequenceDiagram
    participant V as Hidden Validator
    participant R as Relay Gateway
    participant S as Hidden Sequencer
    V->>R: Outbound secure connection / role route registration
    S->>R: Outbound secure connection / role route registration
    V->>R: RESERVE (subject to ACL)
    S->>R: RESERVE (subject to ACL)
    S->>R: CONNECT(ValidatorPeerID)
    R->>V: STOP / CONNECT (over existing outbound connection)
    Note over S,V: Establish end-to-end Noise / Yamux via Circuit, with independent PeerID verification on both sides
    S->>V: Direct Stream Bid / Reveal (via R)
    V->>S: Direct Stream Open / Selection / Result (via R)
```

Relay Multiaddr Example (Distributed only within the restricted core routing range):

```text
/ip4/<RelayIP>/udp/<Port>/quic-v1/p2p/<RelayPeerID>/p2p-circuit/p2p/<CorePeerID>
```

Connection process: The core side first verifies the Gateway PeerID. Only after registering with the restricted route as described in §3.6 of this document can RESERVE be performed. Both parties using the same Gateway maintain an outbound connection and initiate a Circuit from that Gateway to the target PeerID. The target access is stopped; an independent security handshake, identity verification, and application service authorization are conducted on the Circuit. The validity period of the Reservation and the Voucher are determined by the Relay's resource declaration, not by role verification. Re-authentication and renewal are possible after disconnection, expiration, ACL rejection, or exhaustion of quota. Any third-party Relay, nested relay, or the active dialing of a Relay's core real address is prohibited. The underlying hop/stop protocol inherits from the upstream, and the NetworkInstanceID is isolated during route registration, ACL, application protocol, and configuration. Different networks must not share the same core ACL/Reservation range that is accessible to all.

Security checks for the core and Relay must be independent: Just because a Gateway ACL is passed does not mean the core accepts the remote role; the actual Circuit’s peer ID, historically frozen identities, and object signatures are still verified item by item. Direct Stream refers to application-layer directed transmission to authenticated endpoints, rather than physical direct connection. The Gateway only forwards encrypted end-to-end Circuits; as long as the endpoint’s private key has not been leaked and the end-to-end handshake is properly authenticated, it cannot read internal private bidding data, forge role signatures, or impersonate an endpoint to send a trusted recipient ACK. Public data provided by the core to the Gateway’s public services does not constitute content within a private Circuit.

Before initiating a new Attempt/Bid, prepare available primary and backup paths as well as sufficient relay/endpoint resources; no random Relay should be randomly added during the bidding critical path. Messages are retransmitted to another approved Circuit based on PeerID/AuctionID/original object identity; when actually locking the libp2p version, the routing and connection multiplexing behavior must be verified, and it cannot be assumed that switching to a backup Multiaddr will necessarily switch the existing connection. If a safe selection of the designated backup connection cannot be achieved, after the controlled shutdown of the failed Circuit, the available addresses are used to rebuild it, and the actual path is verified. The current legal delivery round's deadline, receipt barriers, and signing responsibilities remain intact. Only a valid RecoveryNotice according to primary specification §2.9 can authorize a new window; the existing deadline cannot be overridden by path switching. Any rollback must not dial the core real address. Circuit disconnection, reservation expiration, Circuit limits, and path switching failures are network/local issues; the normal delivery opportunities, NO_REVEAL, INVALID_PAYLOAD, and safety recovery rules specified in §7 remain unchanged. If the actual available path is insufficient, new production tasks are stopped or the original non-responsible safe shutdown process is applied, without claiming network accessibility.
## 3. Network identity, role routing, and service access

### 3.1 Node Key and OperatorKey

Node Key is an independent Ed25519 key that is securely persisted and used to derive PeerID; it must not be reused for Validator/Sequencer OperatorKey or ordinary EVM Account Key. Changing the Node Key does not require changing the CL role, Bond, returns, discipline, or signing responsibilities; role rotation does not mandate a change in Node Key. PeerID is not included in ValidatorConfig, SequencerIdentity, Consensus State, or the on-chain Owner management interface.

libp2p security connection verifies the PeerID of the remote network; Open/Bid/Selection/RecoveryNotice/Result must be validated independently according to the authenticated parent state, original Open and historical signing rules. If the PeerID is leaked, the ability to obtain role signatures is not automatically granted, and native signature verification cannot be bypassed through static trusted connections, self-reported roles, or routing records.

### 3.2 RolePeerRouter and Signature Routing Records

Local logic routing:

```text
ValidatorOperatorKey -> PeerID[]
(SequencerIndex, OperatorKey) -> PeerID[]
```

`SignedRolePeerRecord`’s logical structure:

```text
RolePeerRecord {
    NetworkInstanceID
    Role                 // 1 Validator, 2 Sequencer
    SequencerIndex       // LE64 permanent index, zero padding for Validator
    KeyID
    PeerID
    IssuedAt
    ExpireAt
}
SignedRolePeerRecord = (RolePeerRecord, OperatorSignature)
```

Use an independent role route signature domain and a Keccak-256 outer signature digest (if applicable, the standard SSZ ObjectRoot still uses standard SHA-256 Merkleization); The actual signature primitive remains unchanged), verified by record type, network instance, signature algorithm/Key type, and authenticated role status; Do not use the public key provided by the network as the authority for permissions. Restrict the maximum validity period, number of records, and future time deviations. Records allow one role to correspond to multiple PeerID; only network communication is authorized, and multiple instances are not allowed to independently execute the unique signing responsibility of Validator. The validity of time is a local routing policy and does not form a protocol historical time predicate.

Live routing uses the installed Validator and Sequencer bindings, the matching KeyRecord and its actual algorithm. Route timestamps limit freshness. A valid route grants no auction eligibility. For decision recovery, authenticate the original Open and Selection and resolve the key and algorithm against the historical parent. The routing record signs the KeyID and receiver-verified PeerID. The routing records are submitted by the core node to the restricted registration service of the specified Gateway. Authenticated cores can query valid records and corresponding Gateway Reservation/Circuit routes via `GetRolePeerRecords`. The records are refreshed regularly, and the Gateway accepts them only after a match is confirmed between the actual authenticated PeerID and the record, as well as after verifying the authentication CL permissions. The records do not include the core IP/Multiaddr; the routing address is constructed solely from the approved Gateway’s public address, Gateway PeerID, `p2p-circuit`, and target CorePeerID. The availability of the Reservation is a non-authoritative indication, and authentication with the target core is still required when establishing a Circuit. The public DHT/Identify/Peerstore does not contain core direct connection addresses or a directory of core roles. Static Peers refer to fixed Gateway entries, not addresses of other core nodes. The Record does not include block/DA/CL, does not establish a global routing sequence or a consistent revocation state machine. The leakage of Node Key is addressed through local blocking, revocation of relay services, and closing of affected connections, as well as through legal key/role rotation and record expiration handling. V1 does not provide an immediate global revocation guarantee.

The development lookup request contains Role and the LE64 SequencerIndex. Reject unknown roles and nonzero Validator padding. Validator and Sequencer(0) have separate authorization, lookup, provider and relay records. Build the active auction set from the authenticated parent, independent of route availability. Look up candidates by typed identity and expire them against the current operator key. Historical recovery authorizes only the parent Validator and the winning Sequencer under their historical keys, without extending live routing privileges.

The development lookup response is an SSZ container with one field, a list of up to two SignedRolePeerRecords. The Gateway admits two PeerIDs per stable role, including the Validator, and returns connected candidates in descending issue time with PeerID bytes as the tie breaker. Each caller authenticates every candidate against its own installed role state and checks the Circuit on connection. Open and Selection retry the application exchange across eligible candidates within the original signed cutoff. Selection prefers the endpoint that supplied the matching Bid while its route remains authorized. Recovery can obtain the same signed candidate from another authorized endpoint. Witness requests bound to the sender of an Open select that exact PeerID.

### 3.3 Typed Routing Signatures and SafeSigner

OperatorKey is only signed by protected typed entry signing role routing records (work name: `SignRolePeerRecord`). It verifies applicable networks, object types, signing domains, current authorized roles, and validity periods; network modules cannot obtain the OperatorKey private key or any digest signing interface. Independent routing signatures cannot occupy, modify, or clear the durable signing exclusive records for Open, Selection, RecoveryNotice, and Result; RecoveryNotice is also signed by the native recovery entry according to the main specification §2.9, and network modules have no right to create new windows. The signed consensus responsibility can still be recovered according to §7 of this document.

### 3.4 Permissions and Connection Priority

| Permissions | Authority and Restrictions |
| --- | --- |
| Normal P2P Connection | libp2p secure connections, addresses, and local connection policies |
| Core relay access and priority levels | Gateway authentication: CL + SignedRolePeerRecord + Relay ACL; independent authentication on the core side; does not automatically add to the unbounded Allowlist |
| Bidding Service Access | Local services use native role-based authentication; they accept current valid bids and necessary old responsibility restoration. |
| New Bid / Consensus Signing | Main Specification §2, §5: Certified frozen role/economy/time rules |

Network connectivity and bidding eligibility are separate. A temporarily jailed Sequencer may connect but cannot bid. Registered roles may synchronize and receive announcements during temporary ineligibility. An otherwise eligible Sequencer at MinBond may bid up to the smaller of BidBalance and MaxBid, including zero. Only eligible members at the signed Open may submit bids. Deregistered nodes receive no new core bidding Circuit privileges. They can access historical (independent ordinary nodes only via Gateway data boundaries), but core public direct connection is not available. For unresolved old Selection issues, a necessary recovery path for the original historical identity is retained. The new route cannot invalidate old signed responsibilities, nor can it grant new bidding privileges. The route record is only for connection and priority assistance purposes, not a global access credential for all network services.

The core priority is assigned by the local gateway only after the actual remote PeerID, static or authenticated role routing, and applicable service/bidding context match; role routing shall not replace native object signing. Unpreauthenticated connections/Streams use independent, bounded regular or preauthenticated quotas and cannot occupy core reservations by enabling bidding protocols, declaring priorities, or submitting unverified records. For the Validator logical role of the same network instance and the same stable SequencerIndex, all approved PeerIDs, connections, Streams, and verification tasks are aggregated by role. Key/PeerID rotation and backup paths cannot reuse the full quota; current authorization and old responsibility recovery scopes are verified separately. Specific role quotas remain subject to the protocols, Peer, and overall hardware budgets outlined in §11 of this document.

### 3.5 Normal Rotation and Failover

H's permissions are jointly frozen by the installed parent node; H100 is managed by A→B, with A being responsible for H100 and B only gaining the authority to sign H101 after verifying that H100 has been fully submitted. B is allowed to establish a bounded pre-authentication connection at the Gateway in advance to obtain synchronized data; core H101 permissions are only granted after the Gateway independently verifies that H100 has been submitted and authenticates B's signed route. The new bidding permissions of the old A are revoked, with only the independently authenticated necessary old responsibility restoration permissions retained; historical objects are re-verified based on the old authorization. Unresolved Selections, signing intentions, in-progress requests, and results shall not be reselected, revised, timed out, or canceled due to expired PeerID/route/role records; the legitimate restoration window is explicitly authorized per Main Specification §2.9 and this document §7.9. Migration of the same Key instance still requires isolation of the old signing instance and complete irreversible responsibility restoration; multiple PeerIDs do not constitute multi-sign instance permissions.

For decision recovery with a retained signed Record, the Gateway verifies the fresh route against the original Validator or winning Sequencer key authenticated when the Record was installed. Authorization also binds the requesting PeerID, the auction and the Selection. These checks still apply after the Gateway reclaims the original parent state.

### 3.6 Relay ACL, Registration and Revocation

The Gateway independently verifies the history of the network’s Genesis, continuous H, and jointly installed CL/EL (using the reusable common address Full Node’s authentication mechanism CommonHead), determining the current Validator and permitted Sequencer network roles derived from the submitted parent state, and maintains atomic read-only ACL snapshots indexed by network instance, stable role, OperatorKey, PeerID, record validity period, and current/historical responsibility scope. The Gateway does not infer roles based on Head, RolePeerRecord, or peer IPs reported by other Gateways. Changes to the CL-only H are also updated according to the `CommonHeadUpdated` pattern; the snapshot is reread when notification is missed. When the Gateway is known to be behind, lacks history, has an abnormal clock, or cannot reliably determine authorization, it does not grant new core permissions; it retains the necessary recovery capability that is independently authenticated and clearly bound to the original responsibility, while other requests wait for synchronization. Core signing still follows its complete parent state and main specification, and the Gateway can deny network access but does not have protocol-level veto power; its local ACL is not a real-time role revocation proof for the entire network, and the core side must verify using its own authenticated parent state.

First access: Allows unknown PeerID to initiate a bounded secure handshake with a specified Gateway. Only guidance services such as Status, authentication history retrieval, role registration/refresh are allowed. Unverified records cannot be RESERVED, CONNECTed, accessed from private preimages, or used to claim core budgets. Registration requires verification of the actual connected PeerID, independent domain OperatorKey signature, authenticated applicable role, validity period, number of records, and resource limits. Core permissions such as network reachability and registration precede others to avoid ACL and identity discovery loops. The Gateway does not require manual configuration of core IP/PeerID allowlists. Role routing queries are only provided to applicable authenticated cores or necessary recovery entities; unauthorized public Peers cannot access the core directory.

| Operation | Relay ACL and subsequent checks |
| --- | --- |
| AllowReserve | The request originates from a genuinely authenticated PeerID; the valid route aligns with the current permitted core role (or explicitly defines the scope for restoring old responsibilities), meets the role/Peer/overall machine quotas, and unauthorized regular Peers are rejected. |
| AllowConnect | Both the source and target have the required authentication core permissions; applicable to a bidding relationship between Validator↔Sequencer or a clear recovery relationship, with a valid Reservation on the target; no access is allowed between any Sequencer or to the public Peer. |
| Established Circuit / Business Stream | It remains subject to checks by core endpoint roles, native objects, and resources; authentication at connection time cannot replace subsequent permission and historical context verification |
| Revocation/Expiry/Leakage/Rotation | Atomically update the ACL to deny new reservations and Circuits, and shut down or isolate unauthorized existing Circuits/Streams and unapproved Reservations; if there are legacy responsibilities, only retain the approved recovery entrypoints and corresponding quotas. |

Using go-libp2p `relay.WithACL` and `ACLFilter.AllowReserve` / `AllowConnect`, the ACL callback performs read-only access to authenticated snapshots, executes bounded searches, and performs resource validation. It does not synchronize blocks or execute EVM within the callback. The address parameter of `AllowConnect` is only used for local anti-abuse purposes; the interface does not automatically authenticate on-chain roles or revoke existing Circuits. Implementation requires coordination with connection management, controlled shutdown, and re-validation permissions for core application access. If the upstream interface does not support precise removal of Reservations or individual shutdown of specified Circuits, a controlled shutdown of the Peer-to-Gateway underlying connection (resulting in the invalidation of both Reservations and dependent Circuits) and re-authentication to restore approved services should be applied. It is not allowed to simply update the ACL while allowing old connections to continue obtaining new permissions; the actual controllability of the locked upstream API must be verified. Special recovery permissions must be bound to the original AuctionID/historical roles and necessary objects, and new Open/Bid/Selection cannot be accepted using historical permissions. The RecoveryNotice bound to the same original responsibility and its delivery only follows the main specification §2.9 and this document §7.9 for recovery access verification. The old connections permitted by the Relay layer based on network identity are still subject to request-by-request boundary enforcement by the application layer. Gateway management configurations can limit the actual execution path, but cannot modify CL or take over on-chain roles.
## 4. Transmission, Status, and Wire Protocol

### 4.1 Secure Connection and Transmission

For public Peers and underlying secure connections from the core to the designated Gateway, QUIC v1/UDP is prioritized, with TCP+Noise+Yamux as a fallback; QUIC itself provides TLS 1.3, secure PeerID authentication, and multiplexing. The Circuit Relay v2 between cores is a byte stream bridged via hop/stop, requiring an additional end-to-end libp2p security and multiplexing handshake (Noise/Yamux baseline) to be performed; the target core PeerID cannot be replaced by an outer layer QUIC TLS or Gateway PeerID. Direct Stream is allowed to operate on authenticated Circuit instances; actual locked versions such as `network.WithAllowLimitedConn` are only used for the controlled application request approved by the Circuit, and direct dialing is not mandatory (`WithForceDirectDial` and other bypass paths are disabled). The application layer must verify the actual connection path, not just the dialing input Multiaddr.

Hidden Core prohibits direct public network listening, direct address announcements, and direct dialing between cores. DHT, public GossipSub, AutoNAT public network probing/services, Hole Punching/DCUtR, automatic discovery of any public Relay, and mDNS are disabled. Only access via a specified Gateway is allowed, with restricted Identify/Ping, explicit Reservation, and end-to-end Circuit options. The operating system and application layer must comply with the mandatory constraints in §11.4 of this document; no reliance can be placed on the default automatic behavior of libraries. For ordinary public nodes, Identify/Ping/AutoNAT are enabled. For ordinary Relays, Hole Punching is optional, but core-specific permissions must not be granted; mDNS is only available in local development environments.

The development Host enables QUIC and TCP dialing. A public node or Gateway opts into a TCP listener with TCPListen. TCPAnnounce overrides that transport’s advertised listener addresses. Multiple configured addresses with the same Gateway PeerID belong to one gateway. The libp2p dial ranker prefers QUIC and can try TCP while UDP is unavailable. Hidden Core accepts only fixed IP endpoints with a nonzero port in its two-Gateway allowlist. Each direct connection must match both the configured endpoint and its authenticated Gateway PeerID, including after a QUIC disconnect. A public host advertises a transport override only when that transport has a bound listener.

### 4.2 Status and Capability Negotiation

Each secure connection, including an end-to-end Circuit, starts one Status exchange immediately. The transport dialer opens the stream. The listener waits for that request. Both sides use the same SSZ container with codec NONE. The response ends with Terminal. The [wire specification](../../../spec/p2p.json) defines the field order and local timing defaults.

```text
Head   = H:uint64 || E:uint64 || Time:uint64 || BlockID:Bytes32 ||
         ConsensusRoot:Bytes32 || ExecutionHash:Bytes32 || ExecutionRoot:Bytes32
Status = NetworkInstanceID:Bytes32 || ConsensusGenesisID:Bytes32 ||
         ExecutionGenesisHash:Bytes32 || Head
```

Compare all three identity fields exactly. Different installed Heads are expected during catch-up. The listener admits both directions after validating the request and writing the response and Terminal. The dialer admits both directions after validating the complete reply. A business stream that overtakes Terminal waits within the connection handshake deadline before dispatch or background admission. A caller can stop waiting without cancelling the shared handshake. Identity mismatch, malformed initial messages, truncation or the 2 s initial timeout close the affected connection. A failed dialer closes even if the listener completed its writes. Disconnection cancels workers and discards admission and observations. Each additional connection requires fresh admission.

On a Ready connection either endpoint may request Status again. Refreshes carry both snapshots and never reinitialize admission. The Dialer initiates after 12 s of silence and the Listener falls back after 15 s. Each measures from its own last valid advance or accepted confirmation and checks again on wakeup. Duplicate HeadUpdate does not postpone a refresh. Different confirmation times can yield crossing exchanges. Either endpoint can confirm an anomalous claim early. Request confirmation on the exact PeerID, ConnID and complete Head revision that reported it. Never forward a stale request to the replacement connection. Ordinary history timeouts or absent capabilities only affect source scheduling. Business requests for the same observation share an in-flight refresh. A reverse Status confirming the same complete Head updates freshness and reply ordering without changing the Head revision. Preserve a requested follow-up if the Head changes during the exchange, including a different commitment at the same height. Local background admission pressure and stream resets cause history retries without immediate Status queries. After successful confirmation resume the local silence timer. Serialize local refreshes with at least 1 s between starts. Each active refresh has a 2 s timeout. The first failure excludes stale progress. Accepted Status in either direction clears the failure count and supersedes an older failed exchange. A higher HeadUpdate restores progress freshness only. History errors alone leave the Circuit intact.

On the second consecutive failure stop selecting the connection for new work. Close an idle connection immediately. Otherwise freeze only authenticated Auction operations already bound to its ConnID, round and original deadline. Keep the Open exchange and its reverse Witness, the reserved BidUpdate window, Selection setup or established READY window, and the current recovery attempt. READY after freezing cannot extend setup. A new round or retry needs a usable path. Release each operation on completion, cancellation or deadline and close when the last reference leaves. Further progress cannot reopen a draining connection. Identity mismatch, route revocation, transport loss and shutdown still take priority. A cached route or Reservation confers no protection. Track outer and inner connections separately. A PeerID does not establish a carrier relationship and a lost relay can interrupt an active Circuit. A response overtaken by newer progress cannot roll the cache back. Confirm apparent regressions by fresh Status. A remote regression never rolls back installed history.

HeadUpdate carries only the 152-byte Head in one uncompressed Request frame. End the stream after that frame without Response, ACK or Terminal. Notify **every** Ready connection after local installation. Send the first change immediately, then coalesce to the latest installed snapshot with at least 100 ms between send starts on each connection. Bound each write attempt to 500 ms. Drops require no durable queue. A slow writer must not delay installation, SignedHeader or another connection. Do not send idle heartbeats. These timings are local engineering defaults, independent of protocol activation and Auction clocks.

Publish an immutable snapshot only when the installed Head changes.
Assign a local send generation and lazily encode the snapshot once for
all recipients. Route-only changes can still close unauthorized paths.
Signal a broadcaster under the Host lock. It walks an immutable list of
Ready connections outside that lock. Admission, draining and disconnection
publish updated membership. Each connection rechecks eligibility and
loads the latest snapshot before sending.

Both peers remember the generation sampled for their initial Status.
Add a new Ready connection to the recipient list and compare generations
under the same lock. If installation overtook the handshake, signal an
immediate update. Deduplicate by local send generation even when the
global broadcast also wakes the writer. This value never goes on the
wire and does not indicate receipt. Status still encodes its own 248 bytes.

For a known exact protocol, the initiator may send negotiation and the first frame together on the selected connection. Validate negotiation before consuming a reply. Explicitly negotiate unknown protocols and Selection. Start Selection delivery evidence only after connection admission, protocol selection and approved Circuit checks succeed. Prepare the preferred available bidding or recovery Circuit through connection admission. Retain the Gateway and the exact connection to the authenticated PeerID. Use that connection for the first exchange while the route remains eligible. Recheck admission on the actual stream. If a peer has several Circuits, open the stream on the selected connection directly. Keep other live paths intact when a matching connection is available. If a replacement is needed, verify its actual Gateway and complete connection admission on the new connection.

A prepared connection grants no role permission. Before Open, check the authenticated candidate against the installed operator key and route lifetime. Recovery preparation and Selection each fetch fresh signed routes. Within a Gateway, prefer the winning Bid provider for Selection, then use the authorized alternatives. An unavailable path does not change the signed cutoff or the requirement to journal failed delivery attempts.

The public identity fields establish network compatibility only. Role checks, route signatures and native consensus verification remain mandatory. The development network negotiates versions by exact method ID and discovers service support through libp2p. Read the installed CommonHead atomically for Status and HeadUpdate. The Host uses the published RouteAuthority.Head snapshot and never waits for a whole Auction under the production lock. These messages provide no role, availability, finality or fork-choice evidence. See [synchronization](sync.md) for historical validation.

Capability advertisements may report the service scope of Replay Records, History Witnesses, original Blob/Manifest archives and snapshots under the negotiated Capabilities. The node derives its settlement index from its own L1Settlement evidence and installed history. Peer reports are advisory. The advertised Head omits settlement cursors and supplies no authority for competitive access, role ACLs or automatic selection.

### 4.3 Encoding and Frame

| Content | Encoding and Authority |
| --- | --- |
| Open/Bid/Selection/RecoveryNotice/SignedBlock/SignedHeader | Original SSZ from source history; signatures and object roots defined by the native rules selected at execution time; RecoveryNotice uses the original Open and historical Validator authority and an independent signature field per Main Specification §2.9 |
| Status/Structured Requests and Responses/ACK/Routing/Index | Corresponding Wire SSZ or independent routing signature Schema; does not enter native block commitment; the native ObjectDescriptor is defined by the native rules selected at execution time |
| Single ordinary transaction: Gossip Push / Direct Stream SubmitTransaction request body | `RawTransaction` Original bytes; Gossip is bounded by Topic and message boundaries, while Stream is bounded by protocol methods and Frame; no SSZ container required |
| Transaction Announcement / Inventory / Batch Requests and Responses by Hash | Wire SSZ; Each entry in the response `RawTransaction` is treated as opaque bytes, maintaining the original encoding |
| The set of regular transactions in CandidateInput | `RawTransaction` bytes list in the native SSZ container; the native Schema and commitment relationship are still defined by the native rules selected at execution time |
| Applicable to Ethereum Proof | Original standard specification encoding; maintain original bytes and authentication relationship |
| Snapshot | Independent Snapshot Format, applicable authentication rules |
| Illegal candidate preimage | Bounded, original uncompressed bytes; reencoding for attribution is prohibited; lossless transmission and restoration of the original bytes are allowed according to the applicable data categories in §4.6 of this document |
| libp2p Internal Protocol | Upstream Standard Encoding and Implementation |

**Native Encoding First is preferred.** SSZ is the default encoding for Metis native consensus objects and custom structured network messages, but is not a mandatory encoding for all network payloads. Objects with independent specification encodings remain in their original bytes without field-level SSZ conversion. When the object type is uniquely determined by a Topic or protocol method, and the message/Frame uniquely determines the object boundary with a single payload, the original bytes are transmitted directly without adding redundant SSZ containers. For cases requiring multiple objects, request parameters, or network metadata, Wire SSZ is used, with independent encoded preimages carried as bounded opaque bytes. The internal protocol of the upstream libp2p remains unchanged.

Each Stream uses a protocol-specific Schema. Logical format: `CanonicalUvarint(FrameLength) || FrameBytes`; the message type/method, metadata (if required by Wire SSZ), and preimage/segment within the Frame have unique parsing boundaries. The business payload for a single transaction submission request is solely rawtx, and the method type is determined by the protocol ID or the message type specified in the Frame, without relying on guessing the first byte. If multiple Frames are required, the same rawtx can be recovered according to the object boundaries in §5.3 of this document, and the response and termination states remain as described in §4.4–4.5 of this document. Shortest specification length encoding, overflow prevention, clear message types, versions, and lengths; check for absolute limits, quantities, cumulative resources, and decoding budgets before allocating memory/disk. Reject unknown incompatible types, ambiguous offsets, duplicate meanings, truncation, redundant tail bytes, and overruns. Wire SSZ cannot force an already signed illegal inner layer as a decodable SSZ container; a legitimate outer layer can carry opaque raw bytes.

**Compression Boundary.** The length, type, and control metadata of the Wire Frame are not compressed; only the Codec for the independent data payloads allowed in §4.6 is selected, without altering the encoding rules of the original object.

**Source history decoding.** Bound the frame, decompressed length and native object size before decoding. Use the stable time fields of an Open or signed result, the trusted original object, or authenticated historical context to select the native decoder. The request height alone is insufficient. The wire method version and object `CodecVersion` have independent meanings. Native objects carry no common outer protocol identifier.

Verify canonical bytes, identity, H, parent anchors, commitments and historical authority after decoding. Recompute the Open's execution time and check its `ProtocolVersion` against the local schedule. A result carries its own signed `ExecutionTime` and must agree with its Open during replay. Treat a peer-supplied hint only as a way to locate a decoder. Reject a proven mismatch, report `UNSUPPORTED_VERSION` for unsupported formats and wait for missing history. Preserve the original opaque bytes of an invalid payload when verifying or forwarding its commitment.

### 4.4 Stream Lifecycle and Termination

Reuse the Host long connection; establish independent Streams based on individual service requests or deliveries, without adding custom RPC multiplexing sessions. Request-response logic:

```text
Request Frame
Response Frame 0 ... Response Frame N-1
Terminal Response Frame
```

- Allow the use of a CloseWrite half-close response after the request completion; terminate the Frame with a clear status, and return the prefix/object count and boundaries. Close the Stream upon completion; if Reset is canceled or an exception occurs, do not close other healthy business connections without reason.
- Block Range can support multiple consecutive responses. Transaction acquisition can involve bounded batch processing, while large objects and Snapshot support independent streaming/split request mechanisms; bidding uses an independent high-priority Stream. All responses must comply with request budget, overall deadline, individual read/write deadline, idle period, and cancellation and backpressure constraints.
- `Close` /EOF/Reset does not prove that the peer has received the data. The protocol request response successfully ends, requiring the termination frame, declared object length, and complete boundaries; the complete receipt of a single object is determined by the object logical boundaries in §5.3 of this document, without waiting for the termination response, EOF, Stream closure, or ACK. Extra bytes within the object, truncation, or ambiguous boundaries make it impossible to establish a valid complete receipt; an independently complete and authenticated object retains its original receipt status even if another message/response fails later. The authenticated legal consecutive prefix in the batch can be used via the interface, and an uncompleted suffix indicates a clear failure.

### 4.5 Wire Service Status

| Logical Status Code | Semantics |
| --- | --- |
| `OK` | Service successful, actual output still needs independent verification |
| `INVALID_REQUEST` | Request format or parameters are incorrect |
| `NOT_FOUND` | The object was not found on the current server; there is no evidence of its absence across the entire network. |
| `NOT_AVAILABLE` | The current node does not currently provide the required data/historical range |
| `UNSUPPORTED_VERSION` | Does not support versions or protocols |
| `UNAUTHORIZED` | Fails to meet the access requirements for this network service |
| `RESOURCE_EXHAUSTED` | Local budget is insufficient |
| `DEADLINE_EXCEEDED` | The network request timed out |
| `INTERNAL_ERROR` | Local internal failure |

Network error codes are separate from bidding ACKs (see §7.4 of this document) and do not automatically map to NORMAL, NO_REVEAL, INVALID_PAYLOAD, or on-chain penalties. Service restoration may be accompanied by a bounded, authenticated reference to the current RecoveryRound/Notice; outdated rounds, before WindowStart, lack of Notice, or temporary unavailability are described according to the applicable service status; error codes, self-reported rounds, and EXPIRED status cannot enable, cancel, or extend the window. Precise enumeration and error response resource boundaries are frozen by the wire specification.

### 4.6 Zstandard

**Compression Principles: The control plane is not compressed, the data plane is compressed based on performance, and the Gossip plane is not compressed.** Compression is a lossless transmission capability of the independent wire specification, and is not related to native encoding, consensus validity, or DA measurement rules. The compression strategy is categorized by logical objects or data payloads, rather than merely by real-time/background or request/response directions.

| Category | Message or Object | Transmission Policy |
| --- | --- | --- |
| Forbidden compression | All GossipSub messages (including Open, Selection, SignedHeader, individual rawtx, and announcements); individual `SubmitTransaction` request body | Keep the original transmission size unchanged, no compression added |
| Forbidden compression | AuctionOpen main object, SignedBid, SignedSelection main object, RecoveryNotice, SignedHeader, Status, HeadUpdate, ACK, Error, Terminal, RolePeerRecord, ContentRef, ObjectDescriptor (including the set of Bid access descriptors), Request control parameters, AnnounceTransactions, TransactionInventory | Direct parsing of control and identity metadata; no overall compression due to accompanying data |
| Conditional compression | Reveal/CandidateInput, specification inputs for L1PublicationPlan in Direct Stream, independent History Witness, real-time Block Body, TransactionsResponse, applicable Sidecar, large authentication Proof, ChunkManifest | Use Zstd when both parties provide support, and the actual size, compression benefits, CPU/memory budget, and end-to-end latency meet the requirements; otherwise, use the original bytes. |
| Default compression attempt | Batch synchronization of historical blocks, batch retrieval of historical preimages, Snapshot, Witness, archive, and historical state data | Prioritize using independent Zstd; use the original bytes when the benefits are insufficient or resources are not available; the control objects that are prohibited from compression remain in their original form. |

When the same business includes different categories, they are processed separately: AuctionOpen and the accompanying specification Plan/Independent History Witness, SignedSelection and winning SignedBid, RecoveryNotice and recovery delivery preimage, SignedHeader and Block Body, transaction hash request/announcement and actual transaction set, Reveal control parameters and CandidateInput/Sidecar separation. Objects that are prohibited from compression cannot bypass the restrictions through a whole batch or nested compression; the compressible Body/preimage of historical blocks and the separately transmitted SignedHeader, control fields are separated, and full authentication must be performed according to the original historical schema even after recovery. In Gossip, over-budget objects use the allowed announcement and Direct Pull as described in §6.1, and compression is not allowed to bypass the Topic limit; SignedHeader must be propagated completely. The request control parameters here do not include the independent data preimage carried by data delivery methods such as SubmitReveal.

The development network requires codec NONE for the entire HeadersByRange response and the Validator replay publication request, including its SignedRoute. Witness fragments and candidate data retain their per-method compression policies.

**Transmission representation.** Only the compressed data payload is compressed, without compressing the entire Wire Frame, length prefix, message type, method identifier, or Wire control metadata. Global compression at the transport layer is prohibited. The objects/independent fragments that are allowed to be compressed use the following logical representation (non-frozen machine schema):

```text
CanonicalUvarint(FrameLength)
UncompressedWireMetadata {
    MessageType / ObjectType / applicable identity and version
    CompressionCodec       // NONE / ZSTD
    OriginalByteLength
    EncodedByteLength
    OriginalContentHash
    applicable object / chunk boundary metadata
}
PayloadBytes               // raw bytes (NONE) or Zstd bytes (ZSTD)
```

`OriginalContentHash` Bind a complete uncompressed payload and uses the applicable Wire content summary field; its type, fragmentation, and relationship with the summary of the full object are defined by the wire specification and do not replace the native commitment or TransactionHash. `NONE` The encoded length remains the same as the original length. The compressed object follows the original delimiter method of its respective protocol, and this metadata is not forced onto a single rawtx or Gossip transaction. An object can span multiple Frames; the compression stream only continues within the scope of the object or independent fragments. Frames still have their own hard limits and unique boundaries (see §5.3 of this document). The specific placement of metadata, offsets, object start and end, and Codec enumeration are defined by the wire specification.

**Negotiation and Real-time Decision-making.** The available Codec is determined based on the version of the service agreement and the validated Wire capabilities; unknown or incompatible Codecs are rejected, and no decoding is attempted. All applicable services must provide a `NONE` path; only the compression payload is sent when both parties support Zstd. The sender decides whether to attempt compression based on the local bounded policy, while the receiver has independent access based on message category and hard budget, without considering the sender’s revenue choices as a consensus condition. The compression of real-time data must take into account the remaining deadline budget, path effective throughput, compression/decoding CPU, queue, disk IO, Relay byte quota, and primary/secondary paths; it is only selected when the expected overall revenue is positive and resource and time constraints are met. The basic comparison is `T_compress + EncodedByteLength / B + T_decompress < OriginalByteLength / B`, where B represents the effective path throughput; the actual acceptance includes queueing, competition, streaming overlap, and relay costs. Compression attempts, failures, and uncompressed fallback are constrained by the frozen deadline of the current legal delivery round; the original receipt time cannot be reset, or the original commitment cannot be extended or modified; the recovery window is only authorized by the valid RecoveryNotice in §2.9 of the main specification. Both normal compressible and non-compressible maximum legal loads must have a viable path; it is not possible to assume a fixed compression ratio will ensure delivery.

| Prototype testing parameters | Initial suggestion (not fixed specification) |
| --- | --- |
| Codec | NONE / ZSTD |
| Real-time Data Compression Level | Zstd Level 1 |
| Backend Data Compression Level | Zstd Level 3 |
| Minimum attempted compression size | 4 KiB |
| Minimum compression gain | 10% (the reduction ratio relative to the original load size; actual decisions include additional metadata and processing costs) |
| Shared Dictionary / Cross-object Compressed Context | V1 Prohibited |
| Uncompressed rollback | Must support |

The compression level, thresholds, and yield strategies must be frozen after verification using a locked library and real-world load; the level is selected locally by the encoder, and the receiver is not required to decode according to that level or generate the same compression result. Prototype parameters must not be used as production configurations or protocol validity conditions.

**Decoding and Resource Protection.** Each independent object or fragment is decoded independently; there is no shared dictionary or continuous compression context across objects. Bounded decoders can be reused, but the state of the previous object cannot be implicitly preserved. First, uncompressed metadata is parsed to verify object/message categories, Codec, compression/uncompressed length, ratio, window, memory, CPU, concurrency, and total resource budget, then bounded decompression is performed as needed. The actual output is limited to ensure a complete and unique decoding, output length, and preimage hash. The `WithDecoderMaxMemory`, `WithDecoderMaxWindow`, and `WithDecoderConcurrency` variants of the ZXd library are used to constrain the decoder, while the actual output and cumulative temporary space are still controlled by the application. Attempts at unbounded compression, repeated rollbacks, or decapsulation tasks that preempt the real-time bidding/PBTS reserved resources are prohibited. Both encoding and decoding are counted toward the hierarchical and overall machine budget in §11 of this document. The declared length or library default values are not considered as safety limits. The use of Zstd with a forbidden compression type, unknown Codec, malformed frames, truncation, excessive output, or ambiguous tails is rejected. Legal objects cannot be permanently inaccessible due to compression ratio restrictions; an uncompressed transmission path must be provided. Failed transmissions or decapsulation are classified as network failure, local budget, or original receipt rules, and do not automatically become INVALID_PAYLOAD, Slash, or Jail.

**Preimage, Identity, and Complete Receipt.** The compression result does not require certainty; the original bytes of the recovery must be identical. The application identity, signature, commitment, idempotent key, and ContentHash remain unchanged due to changes in the legal Wire compression representation. GossipMessageID continues to bind to the uncompressed actual Gossip Payload. Real-time delivery still follows the local observations described in §5.3 and §7.2–7.3 of this document, which capture complete encoded bytes and object boundaries upon arrival, and the subsequent full decompression establishes the corresponding valid complete receipt only after the preimage authentication is successful. The first byte, partial decompression, the moment of decompression completion, or ACKs cannot replace the original observations; a decompression failure cannot be used as an objective illegal preimage bound by the signature. P2P compression is independent of Record-aligned Segment (Zstd/NONE), 254-bit Blob Packing, measurement, fees, and commitments in DA/ZK §4. Wire Frame/ChunkManifest is not equal to DA Segment/Batch Manifest; even if the compressed DA object or original Blob is transmitted, the exact original bytes must be recovered. It is prohibited to rebuild a Blob with a different KZG Commitment using a new compression representation.
