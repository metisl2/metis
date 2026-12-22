# Protocol versions and historical execution

## Genesis and release

[Go](../../../protocol/schedule.go) and [Rust](../../../crates/protocol/src/schedule.rs) define V1 in native code. V1 starts at Amsterdam, charges a 128-unit DA envelope and fixes the initial execution parameters, system addresses, predeploy runtime hashes, Origin authentication version and ring capacity. Signing and enrollment have separate permission sets. Go exports the [V1 parameters](../../../spec/protocol/v1.json) and [signature specification](../../../spec/protocol/signatures.json) for tooling and review. Rust tests check both exports against its native definitions. Only a reviewed client release can change the installed rules. Review compiled runtime hashes independently before approval.

The Manifest supplies a nonzero, implemented `ProtocolVersion` and an independent network instance. Reconstruct H0 at the actual execution genesis E, including nonzero legacy E, using the original deployment bindings. Check the CL root, EL root, GenesisBlockID, execution hash and applicable migration commitments. The SSZ root of the initial execution configuration contributes to GenesisBlockID even if the EL hash is unchanged. Compare the full initial configuration with the existing database.

Match the verified instance and GenesisBlockID against the [compiled network registrations](../../../spec/networks/). Check the entire registry for exact field names, unknown or repeated fields, duplicate instances and invalid upgrade sequences. A different Genesis for a registered instance is an error. Only an unregistered development instance can run without a registration. A target release must verify its registration, the full approved prefix and the release time independently. Appending future upgrades preserves all previous entries, the initial version, initial configuration and deployment commitments. At release and append, the first new timestamp must exceed the respective clock by more than one second. Allow additional lead for coordination and finality. Old binaries cannot discover an unannounced change. Never accept a replacement schedule from a peer, hot configuration or RPC caller.

Derive a fresh runtime fork configuration from the initial configuration and approved transitions. Preserve nested fork pointers and blob parameters in the original. The corresponding Rust SpecId follows the same transition. A native-only upgrade retains the preceding EVM fork. [Deployment](../../guides/l1-deployment.md) additionally verifies the initial schedule, contract addresses, verifier routes and actual settlement configuration. Later upgrades cannot rewrite those initial bindings.

## Time selection

ProtocolVersion, DACodecVersion, SignatureProofVersion, HistoryVersion, BridgeVersion and TileFormatVersion have independent uint32 spaces. Zero is invalid. Use little endian in SSZ, canonical ABI words on Ethereum, decimal integers for version configuration and tile paths, and hex quantities for Ethereum-style RPC. Preserve uint64 Unix seconds losslessly across JSON consumers. The [BatchManifest](../da-settlement/publication.md#51-manifest) is a packed ABI exception. Its codec occupies bytes [20,24) of word 1, the high 32 bits of `uint96 codecAndLength`. Fixed hash domain bytes remain part of each encoding.

The initial version holds through the instant before the first upgrade. Timestamps start strictly after Genesis. Timestamps and versions must both increase. A jump requires an explicitly supported transition from the exact predecessor.

| Query | Result |
| --- | --- |
| `VersionAt(t)` | Last version whose timestamp is at most t, otherwise the initial version |
| `NextUpgrade(t)` | First entry strictly later than t, or none |
| `UpgradesBetween(a,b)` | Ordered entries in (a,b]. Equal endpoints yield no entries. Reject reversed endpoints. |

An announced version can be structurally valid yet unsupported. Reject new signing, execution, import and batch construction that require unavailable rules. Report the applicable version and activation time. Retain earlier keys, rules, signatures, proofs and pending duties. Only V1 is implemented for deployment. Test schedules exercise additional versions without approving them.

## Auction and recovery

The signed BuildContext fixes the source decision at `OpenTime` and selects rules at `ExecutionTime`. Both sources use the same version schedule and publication plan. Reconstruct Open, deadlines and Attempt only for the auction selector. A sealed Validator result retains its original context across a release boundary. A subsequent auction attempt after a safe close can select a later version. Split batches at changes in the selected version, including those crossed by CL-only heights.

Authenticate both parents. Resolve the actual EL header by the parent execution hash, including after CL-only results. Use checked arithmetic.

```text
T_open >= parent.Time
T_exec = max(parentEL.Time + 1, T_open)
T_exec <= T_open + 1
BuildContext.ProtocolVersion = VersionAt(T_exec)
ResultHeader.ExecutionTime = T_exec
ResultHeader.Time = T_cons >= T_exec
T_cons > parent.Time
next.T_open >= T_cons
```

Each Attempt fixes its own time, version, publication plan and deadlines. A durable safe close before Selection permits a subsequent Attempt with the identical parent, roles and parameters. The signer first resolves outstanding remote operations. Selection and Result remain unique at H across versions. On recovery, recheck duties at the pending height and at heights installed while the signer was offline. Include closed intermediate Attempts, unsigned reservations, Opens bound to Bids, retained observations and delivery authorizations. Check each Open at its own execution time. A Validator build has no Open, so check its reserved or signed Result at the frozen BuildContext execution time. Perform these checks before comparing the duty with signed history or a verified suffix. A schedule mismatch stops signing, installation and retirement at that height. It cannot establish a conflicting signature or justify a persistent safety halt. Preserve the original intent, plan and any signature. Report the instance, H, Attempt, execution time and both versions. A compatible old Selection can finish, recover or incur penalties after activation under its original rules. Receipt and wall times never reclassify it.

Revalidate a proposed UPDATE against the actual Attempt and bind its authentication identity at that time. Require a strictly advancing source. INHERIT retains the authenticated preimage. The current NORMAL applies the parent projection. A new projection first affects a subsequent NORMAL. Preserve the proof preimages of both the latest published and applied roots across pruning, snapshots and independent replay. When restoring an UPDATE from a History Witness, open the recorded PublicationPlan and verify its root against the original Attempt’s rules before installation.

## Execution and enqueue time

Every Result advances H. Only NORMAL advances E and uses T_exec for TIMESTAMP. Apply every transition in `(parentEL.Time, T_exec]` in order before standard pre-block processing, Origin, transactions and queue processing. Check predecessor rules and applicable code, layout and state at each step. Only joint installation makes changes durable. A failed candidate or CL-only result leaves EL unchanged.

Full execution starts at the authenticated parent EL root. Apply due upgrades, standard pre-block processing and the penalty transfer to obtain `Origin.PreRoot`. The Origin interval covers only the parent projection. Without a projection, `Origin.PostRoot` equals `Origin.PreRoot`. Authenticate the starting root of each transaction and queue interval through full execution or aggregation, including intervening system calls and withdrawals. Rebuilding a prefix in isolation must yield the same roots without applying an upgrade twice in one execution.

Authenticate the Hub and DepositEscrow runtimes at the timestamp of the actual EL header for that state root. This also applies to historical RPC, snapshot restoration and startup audits. A newer CL-only Open can select a later protocol while the installed contracts still have their earlier code. Record code-only changes and migration writes at Amsterdam access index zero. Preserve the final code per address across multiple due steps. Version rules pin approved code hashes. Each compiled transition specifies its own targets, runtime bytes, order and any required SYSTEM calls. Validate all due steps before the first write and authenticate the resulting code after each step. Peers and Witnesses cannot supply transitions.

The Hub records TIMESTAMP and SLOTNUM itself. Preserve all 512 bytes per request and its original ID, authorization, escrow and order. Decode by enqueue time, then consume under the current Open. A pending key, including one read from a snapshot or native Witness, requires that same historical decoder. The client supplies the schedule independently of the encoded ledger. A new Owner cannot revoke a previously valid admission. A change to code or storage requires separate approval with historical replay and worst-case resource evidence.

V1 permits algorithm 1 for both active signing and new enrollment. Check historical signatures against the original role and KeyID opening. Recheck a KeyReveal for a new binding against the consuming Open’s enrollment set and `PendingSinceH < H < ExpiresAtH`. A valid reveal pays the Coinbase tip even when business activation fails. An invalid algorithm follows the candidate fault rules. Unincluded expired requests retain refundable tip and applicable bond, while OperationsVault keeps the fixed fee. Existing Validator KeyID beneficiary changes preserve other pending nominations and refund the tip under the existing rules.

## Predictions and external proofs

An unsigned estimate can use the authenticated parent and a projected Open time. Label predictions explicitly. Recompute the DA meter, price, eligibility and sender nonce prefixes for each actual Open, including same-parent retries. A forecast cannot authorize a signature, discard an old duty or supply a missing historical fee. Read historical charges from installed execution and use the actual successor for observed next prices.

Both a Batch and its enclosing [settlement range](settlement.md#711-range-continuity-and-execution-sub-chain) end before the first protocol version change, including a CL-only change. L1 checks both Manifest execution times on the first registration of a BatchID on each branch. Full and compact continuations skip version selection, including after a new activation splits the interval. A full call registering again after a reorganization uses the replacement branch’s schedule. Acceptance always checks both outer execution times of the range. Proving the actual endpoints, internal order and preceding consensus bound requires authenticated records and the parent anchor. Bind the independent [program routes and statements](../../../spec/da-proven-replay.json) before accepting worker output. Respect historical settlement, message, mapping, refund and proof responsibilities across upgrades. A new settlement configuration requires its own continuity and historical consumption evidence.

Settlement uses two independent version spaces. Approve each ProofConfigHash once. Several programs may serve the same `(ProtocolVersion, HistoryVersion)`. An enabled alternative allows a program or VK rotation independent of either version. Disabling the old hash stops future submissions through it while preserving old records. Derive the former from the Metis execution interval and the latter from the fixed Registry’s authenticated `checkpointVersions[id]`. Zero denotes a missing entry. Only a Metis activation extends the schedule. Prior to a Registry change, reconcile the approved Ethereum genesis, preset, fork schedule and SSZ rules with the actual Guest program and VK, then install the required combinations for all pending obligations. Preserve old programs, checkpoint entries and rules so a delayed proof still opens the original public inputs. A change of Beacon layout already covered by approved rules does not allocate another version.

## Governed L1 proxies

Genesis fixes each governed L1 proxy address and runtime CodeHash. Deployment acceptance independently checks the initial implementation address and CodeHash, proxy administration slots, actual ProxyAdmin code and owner, pending ownership and business privileges. Retain those results for audit. Keep the upgrade owner separate from ordinary business roles through transfers and rotations.

For Settlement, HistoryRegistry, Hub, Dispatcher and Escrow, open the proxy account at the authenticated historical L1 state root, verify its runtime CodeHash, then open the required facts directly under its storage root. Verify the expected network and instance, registration or complete Accepted record, roots, messages and single-use state as applicable. The historical proof establishes **the proxy state at that root**. It does not attest the semantics of a delegate implementation. The trusted ProxyAdmin governance is responsible for authorization, the implementation and dependencies, storage layout, transferred privileges, all historical facts and unchanged business semantics. An incompatible layout or semantic change requires a formal protocol upgrade. No runtime implementation allowlist or implementation-slot proof is involved. Fixed non-proxy identities and proof programs retain their independent checks.

The [versioned proof route](../contracts/settlement.md#73-routing-history-and-permissions) is independent of an implementation upgrade. Announce the full extension before affected prebuilding, including the case `T_open = T−1`. The original signed Open and Plan accompany a reserved or signed bid across attempts and restarts. If the installed plan conflicts with that signing responsibility, stop signing before any new dispatch. Neither a node release nor a proxy upgrade implicitly approves a new proof route.
