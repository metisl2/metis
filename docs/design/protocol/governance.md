# Roles, Genesis, and Upgrades

[Native Protocol Specification V1.17.11](README.md) / [Design Audit Index](../README.md)

Determine the authorizer, roles, and effective version based on the initial commitment or historical parent state.

Implementation entries: [genesis/build.go](../../../genesis/build.go) / [state/request.go](../../../state/request.go) / [consensus/authorization.go](../../../consensus/authorization.go). Development evidence: [M1 fresh-genesis Independent build and read-only startup](../../plans/m1.md#fresh-genesis-independently-builds-and-can-be-started-in-read-only-mode) / [M3 bidding authorization and signature logs](../../plans/m3.md#bidding-authorization-and-signature-logs).

## 5. Governance, Roles, Genesis, and Version Activation

### 5.1 Owner-based Governance and Permission Boundaries

The key business contracts with management functions define a single Owner `owner`, which can be an EOA, multi-signature contract, Timelock contract, DAO contract, or other legitimate EVM contracts. Different contracts can have independent or shared Owners. The contract only checks the direct `msg.sender`, business parameter allowed domains, real state transitions, and security invariants. Proposals, voting, internal multi-signature mechanisms, or governance delays are implemented by the Owner themselves, not by a unified governance system in the agreement. `tx.origin` authentication is not used. Contracts that are immutable and lack management responsibilities do not result in additional Owners.

Formal Management Contracts (including Hub, DA Registry, Executor Registry, Treasury, and bridge business contracts with management access) follow a two-stage transfer mechanism: the current Owner may nominate a non-zero pendingOwner, and the current Owner can cancel or replace it; only the nominated address can accept it, and the Owner will be replaced only after a successful real accept. Active renunciation or transfer to a zero address is prohibited; there is no general takeover mechanism. The recovery process is handled by the Owner’s own mechanism in case of loss of contact. The normal management and permissions status of EL apply according to the actual EVM invocation order; rollbacks or unsubmitted candidates do not result in formal changes. The business Owner does not automatically obtain the upgrade control rights of L1 ProxyAdmin; L2 only supports protocol upgrades through hard fork. Upgrades and historical responsibilities are governed by §1.7.6 and §5.6.

| Contract or Responsibility | Ordinary Administrative Authority | Prohibited Bypasses |
| --- | --- | --- |
| L1Settlement | The same Owner manages both the DA publishing and Settlement submission authorization collections (§7.4). | Revised Accepted/Root, Forged Publication/Finality, Replacement History Verifier |
| L1BridgeHub / L2Outbox | Owner manages local source rates, validation send and mapping lifecycle, and applicable send pause. | Reconcile issued expenses and reset nonce/root/historical responsibilities |
| Side Assets Registry | Owner: Verification, Registration, New Mapping, and Applicable Lifecycle Operations | Modification history mapping, bypass adapter, fixed release, activation lock |
| Both sides Dispatcher | Owner: Inspection receipt, retirement, and normal delivery are suspended | Any execution, set state, or reset consumption/rebate |
| L2RequestHub | Owner only submits native management requests for review | Modify queues, forge authorizations/system identities, or write any CL entries |
| L2DARegistry | Current non-zero owner two-stage transfer process, for direct authentication by two Vault operators | Add entity creditor's rights, modify Executor permissions, automatically obtain L1 permissions, or modify the code |
| L2ExecutorRegistry | The owner may authorize, replace, or revoke the execution address, and receive the cumulative service fee accordingly. | Modify the code or use DA Vault |
| L2Treasury | Owner can use the actual balance of this pool and inject funds into the restricted public RewardPool (§3.5) | Any external calls, cross-domain funds, or fabricated CL credit |
| Two-Operation Vault | The current DA Owners of L2DARegistry withdraw funds separately in accordance with the law (§4.9) | Add a management sweep or modify the authorization authority |
| L1BridgeEscrow / L2NativeReserve / L2ETH / L2FeeLedger / L2DepositEscrow | Only the actually defined protected business entry points | Free Mint, flexible payment bridges/deposit amounts, repaid other debts |
| L1Origin / L1HistoryRegistry / L1AcceptedFinalityVerifier / Historical Verifier / Factory / NativeTransfer | Keep protected or immutable interface | Any modification to the source, code, root, or historical identity |

For Pauser, it can only pause predefined normal deliveries or normal deliveries. The Owner can pause, recover, and set/remove the Pauser; other operations do not inherit normal pausing (§5.4, §6.9). Management identities, real operations, permissions, CodeHash, and Storage Layout are all verified by the Deployment Manifest.

### 5.2 CL Native Roles, Request Authorization, and Next H Activation

#### 5.2.1 Native State and Permissions

The role leaf stores a KeyID. The immutable KeyRecord at that ID is the 34-byte SSZ container `{Algorithm: uint16, KeyID: Bytes32}`. The native state root authenticates both fields. The content-addressed PublicKeyStore holds algorithm-specific public-key bytes separately. Compute KeyID with the network instance, algorithm identifier, public key and the independent key-ID domain. Genesis authenticates each role binding with a proof of possession over its own registration context. A create, appointment or rotation checks both the authority over the requested change and a proof from the new key. The atomic successor binds the role to the KeyRecord. Native commit persists the verified public-key opening before advancing CommonHead. At the height of a rotation, all auction signatures still use the parent binding.

### Two-stage key activation

The consensus KeyID is Keccak-256 of the ASCII domain `METIS_KEY_ID` right-padded to 32 bytes with zeros, the 32-byte network instance, the little-endian uint16 algorithm ID, and the canonical public-key bytes. Genesis, the EVM request and the native role binding use this same identifier.

1. For a new binding, the applicant submits the KeyID to RequestHub, or to DepositEscrow for a funded creation. Consensus consumes the ordered Hub prefix at a NORMAL height and records the immutable request and KeyID under its sequence. An authorized request for that binding enters PendingKey (status 5). Its deposit stays Pending and its role retains the current key. Missing material has no timeout and does not block later Hub sequences.
2. After admission, the operator reads the sequence and pending KeyID with `metis_getRequest`. It signs Keccak-256 of the 32-byte zero-padded ASCII domain `METIS_OPERATOR_POP`, network instance, 20-byte Hub address, little-endian uint64 sequence and KeyID. It sends `metis_submitKeyPreimage` to a Full, Archive or Sequencer with one hex-encoded SSZ KeyRevealSidecar. Its 82-byte fixed section contains sequence, algorithm, KeyID, PoPCommitment and two offsets. The offsets open the public key and PoP ByteLists. Algorithm 1 requires exactly 1,952 public-key bytes and 3,309 signature bytes. The source Protocol Profile of the containing height determines enrollment eligibility. The receiver checks both preimages, authenticates the request-bound PoP, persists the public key, and queues the Sidecar for [P2P announcement and retrieval](../network/auction.md#keyreveal-propagation). [Machine specification](../../../spec/state/key-reveal.json)
3. A later NORMAL candidate may include up to 16 reveals for requests pending in its parent, ordered by strictly increasing sequence. The Validator opens the detached witnesses against the signed Candidate commitments and checks the KeyID and signature independently. Every reveal must authenticate before the candidate can install. Consensus processes reveals before the new Hub prefix, rechecks role eligibility and ownership, and consumes each pending record exactly once. A successful creation allocates its index and releases the deposit to native custody. A terminal business rejection of a funded request enables the recorded refund. The successor role signs from the following common height.

The execution header commits to the ordered KeyReveal commitments as EIP-7685 family `0x72`. Each element encodes the reveal sequence, algorithm, network KeyID and exact PoPCommitment in 74 bytes. The standalone fixed-element list contains no offsets. An empty list omits the family. The complete candidate, including transactions and all reveals, is subject to the 1 MiB input budget. Winning Bid, DA and the execution request carry exactly the same ordered reveal commitments. Native history retains the detached positive witnesses and the exact witness for any attributed cryptographic failure. Consensus-only results preserve pending requests and escrow.

An omitted reveal leaves the request PendingKey and its deposit in escrow. The receiving Sequencer rejects an invalid off-chain submission at intake. A later NORMAL can still carry a valid reveal for the pending sequence. Once the request reaches a terminal status, including Accepted or Rejected, reusing its reveal in a winning candidate proves invalidity from the authenticated parent status. [Predicate 3 and its evidence](consensus.md#invalid-keyreveal)


The Hub Owner appoints the sole Validator by specifying the successor KeyID and a nonzero reward beneficiary. When consensus consumes the Hub item, it compares the requested KeyID to the current working Validator binding after this candidate’s reveals. A matching KeyID changes only the beneficiary. The request becomes Accepted immediately and needs no further PoP. A different KeyID enters PendingKey even if its KeyRecord already exists. Each pending request still requires its own sequence-bound proof. The existing Validator signs the installing height. The successor signs at H+1 after verifying the parent. Only the historical reward beneficiary can claim its earnings.

Each Sequencer has a permanent, increasing positive `SequencerIndex`. Its role binds the owner, KeyID, reward beneficiary, permission and creation height. Genesis members have creation height zero. Pending ownership, nomination sequence, bond, qualification, jail, slash restriction and exit status are separately authenticated. The candidate supplies its EVM coinbase. The P2P PeerID identifies the transport peer.

```text
BondQualified = ActiveBondGwei >= frozenMinBondGwei
CanBid = validFrozenPermissionAndKey(H, seq)
      && BondQualified && sufficientPositiveBidBudget(seq)
      && jailAllowsBid(open.T_open, parent, seq)
      && !SlashRestricted && !ExitingOrExited
```

EverBondQualified is based solely on the actual valid principal and the valid MinBond, independent of licensing, regulations, Key, and actual bids; there is no zero balance. CanBid is a derived value, and no separate authoritative active flag is assigned. Consensus eligibility, true funds, and regulations follow §2.6 and §4.2; zero qualified Sequencer safe shutdowns are permitted.

| Request | Authorization and Legal Status Transition |
| --- | --- |
| Appoint Validator / Modify native parameters | The Hub Owner verifies permissions during actual joining, and CL performs a sequential check on a fully valid configuration |
| Sequencer create | Legal applicants must submit accurate initial capital and valid identity; permanent ID will be assigned only after approval; Initial Permission=false (not automatically granted for bidding permission) |
| Sequencer approval, revocation, restricted reactivation | Hub Owner Access Verification; CL temporarily records entities and regulations in order, with permission/legal re-access for the next H; ordinary approval does not remove Jail or Slash restrictions, restricted re-access follows §2.4 and cannot be revived for irreversible Exit |
| Sequencer Key, Future RewardBeneficiary, Owner Nomination/Cancellation | The valid entity Owner for consuming H freeze, and the temporary record order is still allowed; PoP, non-zero values, and business preconditions apply |
| Sequencer accepts Owner | The nominated address that has been submitted for parent state nomination is bound to the entity and nomination request number; see §5.2.3 |
| Sequencer topup | For any actual payer, the target must have been submitted and exist prior to the actual source enqueueing, and must not be in the EXITING/EXITED state at the time of consumption; the principal belongs to the entity, not the creditors of independent investors. |
| Voluntary Exit / Withdrawal Without Reserved Principal | Consuming H freezes the valid entity Owner, while temporary permissions remain valid; permissions, Jail, and Slash price restrictions do not revoke withdrawal rights |
| Historical Validator Bid / Sequencer Reward Claim | Corresponding to the actual historical earningBeneficiary, based on the unreserved amount and frozen recipient; not dependent on the current Owner/Key/license/Exit |
| RewardPool Investment | Publicly disclose the actual Gwei donations; cannot be revoked after acceptance; no governance or fund redemption rights (§4.5) |

create comes with a real initial principal; independent topup can only reference entities that were submitted and exist before the source is enqueued. To prevent backlog of prediction ID requests from being incorrectly accepted after entities are successfully created later, the Hub authenticates the actual source enqueue H, while the CL authenticates the creation acceptance of stable entities H; the logical predicate is:

```text
require entity exists in authenticated parentCL
require entity.creationHeight < request.enqueuedHeight <= H
require temporaryEntity.ExitStatus not in {EXITING, EXITED}
```

`enqueuedHeight` is obtained from the real Hub queueing environment, while `creationHeight` remains fixed upon successful creation without changing ownership; the exact fields and authentication codes for both are to be finalized by the Profile. Do not use the consumption H instead of the source queueing H, and there is no mapping between the creation request ID and the entity ID. Existing entities are consumed in the actual order when making multiple top-ups; if the account is closed first, subsequent top-ups will be rejected and refunds will be retained. Failed create operations do not assign an ID; rejected real deposits follow the refund procedure in §4.5.

#### 5.2.2 Hub Queueing and CL Order Processing

`L2RequestHub` is the only authority for ordered requests from EL→CL, where its management owner and two-stage transfer are part of the EL local state. Management-related requests are checked against `msg.sender == owner` during actual EVM queuing, ensuring the fixed real applicant, protected request types, and specification parameters; CL verifies the actual Hub output, historical entry semantics, and its own business constraints, does not copy the Hub Owner, and does not reauthorize with the current Owner at consumption time. Requests that have been legally queued do not automatically expire due to Owner transfer; there are no general cancellation, priority queue, or expiration mechanisms. Before Owner transfer, unconsumed queues should be audited, and the protocol does not guarantee timely inclusion or dequeuing.

For entity self-management, fund, and historical earnings-related requests, the true caller, funding source, target, amount, and applicable recipient are fixed; CL authenticates using the frozen native identity and temporary sequence based on consumption H. The true payer does not gain entity management rights merely by making a top-up. The success of the source transaction does not equate to successful processing by CL; self-management/principal requests without a valid parent entity Owner (including self-management requests for new entities created by this H) cannot be authorized using a temporary new identity from this H; requests in a valid format but that do not meet the conditions are REJECTED, occupying a unique global sequence number. Real funds deposited can be refunded, and submitted source transactions are not rolled back.

```text
H = parent.H + 1
ctx = FreezeHeightContext(parent, H) // current native config, keys, beneficiaries, parameters
workCL = ForkCL(parent)
ApplyHeightTransition(workCL, ctx.derivedHeight)
// NORMAL Phase 6: process authentic exported Hub prefix in sequence
// manage native configuration in successor; verify every complete update
// native authorization uses frozen ctx plus sequential temporary restrictions
// Commit successor; next H uses the committed successor configuration
```

Formal configuration updates are based on sequential temporary subsequent configuration checks. All combined constraints must be satisfied; there must be a valid Validator for the next H, or the security invariant must not be violated. Multiple valid updates within the same group can set the final value for the next H; the intermediate MinBond does not trigger the first compliance or exit condition. The original configuration/Key/Beneficiary/economic rules remain frozen until a decision is made. The current Owner’s permissions for the entity are based on the parent state and follow the sequential handover restrictions outlined in §5.2.3. Unselected candidates, retries within the same H, or the absence of blocks do not modify the formal parent state. Special results for consensus are inherited from the configuration, and the common economic eligibility conversion and applicable penalties remain in effect. Immediate funds/disciplinary facts are not covered by subsequent configurations. No additional Ethereum Accepted-finalized is required. The Hub Owner’s governance delay is implemented by itself, and the acceptance H→H+1 protocol boundary is not altered.

#### 5.2.3 Sequencer Owner Handover and Historical Returns

Native Entity Owner Two-Stage Transfer: The current valid Owner has a non-zero pendingOwner; this can be canceled or replaced. The CL record indicates the actual nomination request number. Accepting the request must be linked to the pendingOwner, nomination request number, and actual accepting caller of the same entity in the submitted parent state. Temporary records in the same order must retain this nomination. If cancellation or replacement occurs within H, the previous acceptance is rejected. New nominations in H cannot be accepted alongside H, even if the address is the same. After a successful acceptance, the nomination is cleared. The old Owner cannot authorize subsequent entities for self-management or capital operations in this H; the new Owner can authorize starting from H+1. Renunciation, zero address, or general takeover are prohibited. Historical Beneficiary Claims are verified independently, and are not temporarily frozen due to transfer.

The principal is a stable entity. The current valid Owner has the transferable management rights for the principal amount that has not yet been reserved; the accepted principal amount/recipient/matureAt cannot be corrected. ValidatorBidClaimable is based on earningBeneficiary, and SequencerRewardClaimable is based on (SequencerIndex, earningBeneficiary) authentication. It records the total earnings that have been realized but not yet paid, as well as the reserved amount. Payments and Custody are only made after debt is deducted. The earnings of H always belong to the frozen address of H; changing the address for the next H only affects future new earnings. Historical earnings, old signatures, and paid amounts remain unchanged due to changes in Owner/Key, revocation, or withdrawal. The EIP-4895 index classification is not a debt identity (§4.7).

### 5.3 DA, Executor and Prover are managed independently

DA operations, E→M message execution, and off-chain proof computation are managed separately. The L2 permissions for DA and Executor are managed by two independent, regularly audited Registers; Prover is responsible for proof computation and does not participate in the economic incentives within the consensus mechanism, which is managed by governance capabilities. The same organization or address may hold multiple types of permissions, but each permission must be independently granted, queried, transferred, and revoked according to its own authority, without mutual derivation. The operational permissions for the two chains are independent, see §7.4.1.

#### 5.3.1 DA Management Rights and Two Operation Vaults

`L2DARegistry` is an independent P1 core Solidity contract that only interacts with `owner` and `pendingOwner`: the owner is always non-zero, and a pendingOwner of zero indicates no pending nominations. The current Owner can propose a non-zero pendingOwner, cancel or replace nominations; only the address being nominated can accept them, and the actual acceptance confirms the replacement of the Owner. Renunciation, a zero Owner, or generic takeover are prohibited. The disconnection is handled by the Owner’s own recovery mechanism. There are no `DAEntityId`, `ActiveDA`, DA work addresses, Bond/Jail/Slash, or private historical debt records. The DA work addresses in L1 are authorized by the L1Settlement local collection and are not derived automatically from this Registry.

```solidity
// L2DARegistry: logical state, exact ABI/layout frozen by Profile
address owner;
address pendingOwner;
```

`L2DAFeeVault` and `L2BridgeFeeVault` directly query `L2DARegistry.owner()` for authentication, and perform a withdrawal based on the actual balance as per §4.9. The DA Owner does not obtain the historical ETH claims of Executor, source rate governance, L1 formal operations, any Mint, or protocol upgrade rights. The actual initialization of legitimate code by Genesis and non-zero DA Owner; the core authorization of DA Vault and bootstrap-first model do not rely on bridge activation or the actual execution of Executor.

#### 5.3.2 Executor Authorization

`L2ExecutorRegistry` Saves a non-zero owner, pendingOwner, and unique executor address. Only the current owner can invoke `setExecutor(address)`; the new address immediately replaces the old one, and the authorization is revoked for the zero address. Genesis allows starting execution from a zero executor address. Ownership follows the two-step transfer procedure in §5.1; after acceptance, the new owner manages execution authorization and all pending ETH service fees. Both the executor address and the pending balance are retained.

Genesis authentication: the Executor Owner is non-zero, while the unique execution address is optional. Setting the execution address to zero pauses E→M; direct invocation is authenticated based on the actual execution address, with rotation preserving the recorded consumption results. Upon reaching the final state of the first charge, the funds are recorded in a unified account. When the Owner receives the amount, the remaining amount to be received is reduced in the same transaction, and an equal amount of L2ETH is minted to the designated recipient. After the two-step transfer takes effect, the new Owner takes over all unclaimed balances and execution permissions. RPC and wallet queries historical roles and claims are performed based on the specified execution block. Both DA Vaults continue to use DA Registry permissions. [Regular key exchange and evidence collection](../../plans/m6.md#executor-key-exchange-and-service-fees)

#### 5.3.3 Direct authentication and single business entry snapshot

| Business Entry | Direct Authorization and Snapshots |
| --- | --- |
| E→M Message Execution | After entering shared execution protection, the verification ensures that the direct caller is equal to `executor()` |
| `L2FeeLedger.claimETH` | Direct caller equals `L2ExecutorRegistry.owner()`; fixed amount/recipient, atomic payment debts and special Mint |
| Two-Operation Vault `withdraw` | Read the current `L2DARegistry.owner()`, verify the direct caller, freeze the current identity/amount/recipient; actual balance and independent re-entry protection |
| Left and Right Source Bridges `send` | Capture the current rate/version of the source contract before protected sending entry and external asset calls, using the same snapshot for charging and message processing as committed |

The entry snapshot only applies to this actual EVM call. In a valid callback, the DA Owner, Executor Owner/Operator, or rate change affects each of the subsequent independent entries. It does not rebind the currently executing batch or authorized withdrawal. Subsequent transactions within the same block and subsequent independent entries all refer to the actual new state. Before each message starts serving, the current suspended status, permanent decommissioning, assets, final state, and unpaid conditions are rechecked. The permission snapshot is not exempt from business security checks. It is mutually exclusive with protected sending for actions such as permanent shutdown and instance switching. The irreversible decommissioning of the target and ongoing deliveries in the same direction cannot create conflicting facts (§6.5, §6.7). Callbacks, outer rollbacks, and unselected candidates do not create a formal state, as they follow the actual EVM call stack and joint commit rollback. Two actual Registry entries and corresponding permission checks are required for the complete EVM StateRoot and complete State Proof authentication.

#### 5.3.4 Prover Management

Prover is responsible for verifying calculations and does not participate in the economic incentives within the consensus process; its access, configuration, and adjustment are managed by the governance capabilities. Verifying validity is still constrained by the historical Profile, the verification program/VK, and the established status/DA validation rules.

Proofing covers State/DA Binding/History Proof, recursive aggregation, and final Proof. Any entity may construct or verify proofs; formal submission follows §7.4.1 independent authentication. The Prover’s modifications do not alter DA/Executor permissions, existing publications, Accepted states, message terminal states, and historical claims.

#### 5.3.5 Initial Configuration and Independent Management

According to §1.7 and §5.5, Genesis initializes the actual code and permissions for both Registry instances: L2DARegistry starts with a valid non-zero DA Owner and pendingOwner; L2ExecutorRegistry has an independent Owner and an initial execution address (which can be zero). The bridge is not enabled in the initial permission state. The permissions of each role, the actual balances of the two operating Vaults, and the initial state of the FeeLedger are verified by Genesis Manifest; the target initial state of legacy is constructed according to §11 and does not require any initial configuration. The exact deployment addresses, ABIs, events, error codes, bit widths, and libraries of both Registry instances are frozen by the Profile; the addresses must be unique and must not occupy reserved empty slots.

DA/core bootstrap dependencies rely on the legitimate DA Registry and the verification capabilities of real proof, without relying on bridge activities. DA Owner manages two operational Vaults, while Executor Owner manages their historical ETH claims. Prover is managed according to §5.3.4; all permissions are independent. L1Settlement has the same Owner initializing two authorization sets separately; the handover of DA Owner, rotation of Executor, and adjustment of Prover do not automatically update L1 permissions. Role adjustments preserve the existing Publication, Accepted, message terminal state, historical Earn/Claim/Mint/paid, and real balance. The two operational pools do not form private historical claims.

The implementation of both Registers and the dependency on funding permissions are P1; each ordinary management Owner cannot arbitrarily replace code, reset identities, or destroy historical debts. The inspected protocol-level upgrades retain DA Owner/pendingOwner, as well as Executor Registry management Owner/pendingOwner, execution addresses, and the cumulative debts in the FeeLedger. The actual code, Storage Layout, permissions, and migration evidence must pass review; neither Register can be used for an upgrade, nor can the administrator modify the other authoritative version.

### 5.4 Local Pause, Normal Rotation, and Signing Recovery

The pause of local sending/ordinary delivery is maintained by the corresponding business contract itself. The Owner can pause and resume it. An independent Pauser address can be configured (a zero address indicates no configuration). The Pauser can only pause; it cannot be resumed, the role cannot be changed, funds cannot be transferred, or upgrades cannot be performed. Pausing does not sync across chains. It does not apply to permanent decommissioning, legal refunds, historical ETH claims, dual-operating Vaults, native principal/reward requests, Treasury withdrawals, or entity management. All entries still check for real funds, feature activation, verification, and inherent security constraints. The normal Executor rotation follows §5.3, and historical ETH rights are not transferred.

| Validator recovery scenario | Must meet the requirements |
| --- | --- |
| Fault migration for the same Key instance | Original rights remain valid; old instances are strictly isolated; original durability records, in-progress signatures, Selection, RecoveryRound/Notice, results, and installation records are fully restored |
| Normal plan Key/identity rotation | Derive a unique valid Key from the fully submitted parent history and the current native configuration in H parent state; Before the old Validator takes effect, the new Validator can only verify the fully submitted parent before the effective H can be signed; No additional connection signatures are required. |

Example: H100 accepts B, A is responsible for H100; B can only sign H101 after verifying that all H100 submissions are complete. There is a wait for parent history, with a SAFETY_HALT conflict for actual signing. Unresolved Selection, seal results, and in-progress signings all return to their original values; it is not allowed to change the winner, modify T_exec, sign different preimages, reset signing records, or advance the role using the wall clock. Only when there are no results and the signing intent is ready can T_cons be read again after the shutdown. When the shutdown makes the delivery window unreliable, follow §2.9 and use the original H Key to sign the same Selection and restore the notification. Planned shutdowns, upgrades, and binary rollbacks follow the QUIESCING/STOPPED/RECOVERING process in §2.9.5, and this does not grant the authority to appoint a new Validator or change the historical profile. If the old Key is permanently offline and there is no legal recovery path, and all Sequencers are permanently unqualified, permanent shutdown is allowed; Validator self-built normal blocks are not permitted.

### 5.5 Genesis and bootstrap-first

#### 5.5.1 Independent Genesis and Initial Roles

The Genesis Manifest binds an independent NetworkInstanceID, signing domains, the EVM ChainID, initial H=0/E=G, both roots and Genesis identities, actual native supply, initial native identities and EL permissions, and the actual code, addresses, permissions, Disabled state, and Profiles. NetworkInstanceID is independent of the final roots, hashes, and signatures. Execution Genesis fixes mixHash/prevRandao at `bytes32(0)` without referring to the new consensus Genesis ID. Later NORMAL blocks use the Sequencer's original candidate value under §1.2. The initial SMT authenticates SSZ Values, current native parameters, the unique active Validator Key and Beneficiary, Sequencer identity, permission, actual Bond, historical earnings and EverBondQualified, Heap/FIFO, Withdrawal Index, cumulative totals, and RewardPool. EverBondQualified is true if the initial effective Bond reaches the initial MinBond. Keep any applicable authenticated history of qualification. At least one Sequencer must satisfy §5.2.1 under the initial native configuration and have a positive bid allowance. Check the first Open before signing its Bid. Fresh Genesis initializes outstanding principal, Heap/FIFO, and payment indexes to the canonical empty state. If legacy must carry accepted historical claims, authenticate the original funds, actual beneficiary identity, and frozen payment obligations under §11 before initializing those ledgers. EL installs the actual L2DARegistry with a valid nonzero DA Owner and the initial pendingOwner (zero means there is no nomination). It installs L2ExecutorRegistry with its managing Owner and initial execution address, which may be zero. Initialize the Hub Owner, Treasury Owner, actual application Owners and optional Pausers, and upgrade authority. The same L1Settlement Owner initializes independent authorization sets for DA publication and settlement submission. The DA Registry and DA Vault are core components and require no bridge or Executor activity or first Accepted. Initial Executor authorization leaves the bridge Disabled. Install valid code and initial state for both Registries, Hub, Treasury, L1Origin, and enabled core funding entry points. Disabled placeholders do not pass core acceptance. Install other allocated V1 predeploys or use protected Disabled placeholders. Reserve must have a real, valid balance with Release/Lock Disabled. Accept adequate METIS reserves, fixed issuance, and §6.1.2 cross-chain solvency separately. L2ETH has a fixed address and supply backing. Only l2state may write legacy state before startup, under §11. Empty pools do not block production.

**Execution Configuration and Launch.** The Manifest specifies the registered base ExecutionProfileID. The Amsterdam Profile activates the inherited historical fork from genesis, with its time-based activation coordinate set to Unix 0, and the block-based configuration set to Block 0. The expanded execution configuration SSZ root is appended to ExecutionBlockHash in the Metis Genesis Header, continuing to use the existing BlockID field. ChainID, network instances, and Profile respectively authenticate the EVM transaction field, the Metis network field, and the valid execution rules. Fixed inputs are read from the unified network directory, and the running node reconstructs and verifies the approved commitments. The existing database also validates the actual genesis and EL chain configurations. For a new development chain, instance identities are assigned first, followed by the construction of both sides of the genesis.

**Fresh execution state distribution.** Foundry compiles the contracts into precompiled artifacts. The producer executes their registered predeploy constructors in the embedded Go execution engine using the authenticated L1 projection and manifest. Constructors execute at block zero with the manifest chain ID and authenticated timestamp. The bridge receives its initial execution height through constructor arguments. The execution profile fixes the L2 predeploy addresses across network instances. The network supplies `execution.l2state` as an original-state dump (IndexVersion 0). Its header is the L2 execution genesis at E=G. Its metadata Genesis hash equals the hash of that header. The source, converted and final state roots all equal the header state root. Accounts and storage use the statefile ordering and hashed slot keys. Code entries identify unique runtimes by Keccak-256. When Hub upgrades are scheduled, the package also supplies each future registered runtime as `0x<code-hash>.bin`. The current runtime comes from the state. The producer verifies the registered Hub storage layout and runtime identities.

Operators obtain the manifest and expected commitments from the network approval process. Independent approvers reproduce the package from the reviewed manifest, source authority, evidence and locked contract sources. The consumer authenticates the L1 evidence, reconstructs the execution header from the registered rules, G, timestamp and trie root, and verifies both state roots, the execution block hash and the Metis Genesis BlockID against independently approved commitments. Installation verifies permissions and the CL/EL funding allocation against the manifest. Legacy migration streams retain their source-header, conversion and finalization requirements under §11.

The development `ExecutionConfigRoot` commits in SSZ to uint64 TerminalTotalDifficulty, ForkBlocks, ForkTimes, and BlobSchedule, in that order. The two fork containers encode each `(Enabled: bool, Activation: uint64)` in registry order, with a zero activation coordinate for disabled entries. The Cancun and Prague BlobSchedule entries each encode three uint64 values, Target, Max, and UpdateFraction. Amsterdam uses Prague's parameters. The rules come from the [registered Profile](../../../genesis/profile.json) and the pinned geth defaults. A change to the configuration root changes the Metis Genesis BlockID even if a future activation time leaves the EL Genesis block hash unchanged. [Cross-Implementation Evidence](../../plans/m1.md#execution-configuration-commitment-and-network-isolation)

The final `ForkTimes` entry for the former UBT fork is reserved and encoded as `(false, 0)`. The Amsterdam Profile uses MPT, with the partitioned binary trie activation left unset in geth.

#### 5.5.2 Initial Unified L1Anchor

Before the first formal H (including the special block for consensus), the parent state already contains the real initial L1Anchor, historical L1 Fork, and governance parameters; the Genesis L1Origin serves as the corresponding general projection. The initial Anchor is based on an independent trusted starting point and certified Ethereum finality/Header authentication, and does not rely on the first Accepted value of the chain or zero-value/RPC default values. The first formal Range starts from H=1 and is continuously connected to the Genesis anchor of the chain; the activated L2 Outbox initial checkpoint is authenticated by the real EL state, and N/A is not enabled.

#### 5.5.3 First activation of the bridge and direction reception preparation

```mermaid
flowchart LR
    A["Independent Genesis: Real Funds, Bridge Disabled"] --> B["Real NORMAL / Replay DA / Complete ZK / Accepted"]
    B --> C["Ethereum Finalized: Specific BootstrapProof"]
    C --> D["Applies code, funding, historical, and audit restrictions on both sides"]
    D --> E["Target RECEIVE_ENABLED"]
    E --> F["Source Authentication Target Receiving Preparation"]
    F --> G["Source SEND_ENABLED"]
```

`BootstrapProof` References to binding network instances, Settlement instances, specific AcceptedRange, CL/EL Anchor, and the actual finalized L1 authentication; verified according to the H/E rule based on a complete continuous proof. `Accepted.LatestExecutionHeight > GenesisExecutionHeight`, proving that at least one actual NORMAL has reached DA/complete ZK/Accepted-finalized. A subsequent consensus-specific Range inheriting from this actual execution anchor can be used; only the pure consensus history and evidence for E=G are insufficient. L2 is verified through L1Origin + Settlement MPT, and L1 is verified through local specific Accepted-finalized; the current pending activation bridge is not used as a prerequisite for authentication.

Two independent directions: BootstrapProof is authenticated on both sides; RECEIVE_ENABLED is established after all applicable reception gates are used. SEND_ENABLED is enabled only after the source completes its own applicable gate and authenticates the target's reception preparation. The reception preparation involves binding the network, bridge instance, SourceDomain, direction, applicable AssetID/MappingVersion, and complete MappingCommitment (or Generic feature version). The source authenticates the target's actual historical preparation, which matches the local configuration, and this is recorded as a long-term verifiable one-time activation fact. The Ethereum side preparation uses Account/Storage Proof under the finalized L1Origin for authentication; the Metis side preparation uses a specific Accepted-finalized EVM Root and the verified state proof. The target's reception preparation does not depend on the sender enabling it. Regular Pause/Resume does not revoke established preparation facts; it does not require each message to reflect the current pause state of the peer. Permanent decommissioning is handled independently according to §6.7, and a new mapping version re-establishes the applicable activation gate.

The following are the logical conditions derived from direction, bridge instance, and applicable asset mapping or feature version, and do not require separate storage as independent fields.

| Conditions | Standard semantic translation |
| --- | --- |
| `ReceivePrepared` | Corresponding to the established irreversible historical reception preparation fact of RECEIVE_ENABLED. |
| `SendEnabled` | The initial send access is satisfied, and the corresponding version is not permanently disabled for sending; for actual sending, check local suspension and business conditions additionally. |
| `DeliveryPaused` | This local normal delivery is restricted due to a suspension; no cancellation of historical deliveries is possible |
| `Retired` | The corresponding mapping direction has already completed §6.7 two-phase permanent decommissioning; normal delivery cannot be restored. |
| `RefundAllowed` | After verifying the irreversible target state, refund rights, original liability, current unpaid amount, and the inherent safety conditions of this refund entry per §6.7, the eligibility for this refund is confirmed. |

General transmission requirements `SendEnabled` and local transmission qualifications (including current transmission without suspension); general delivery requirements `ReceivePrepared`, not `Retired`, not `DeliveryPaused` and actual business qualifications; decommissioning and termination requirements `ReceivePrepared`, `Retired`, not delivered and the entry ownership permissions/proofs/resources; refund requirements `RefundAllowed`, neither of which is restricted by general delivery suspension. The historical responsibility handling cannot be blocked uniformly by the global general delivery switch; versions that have been permanently disabled from transmission cannot be used for old receipt preparation to prove re-enabling.

Left and right domains/mappings/code/Finality/Caller/IMT/real Escrow/Reserve/NativeTransfer, fees and general refunds are mutually exclusive and regulated by G-A–G-G access control. The asset direction requires a 1:1 verification. The core can remain unactivated; Generic and Asset are activated based on direction and applicable version, while METIS is subject to the restrictions of §6.1.2 independent fixed issuance, real reserve, and cross-chain settlement access control. If it fails the access control, it remains Disabled.

For the corresponding direction, before the formal launch, the T25 applicable EX01–EX16 and G-F/G-G joint operation acceptance must also be completed: E→M is an automatic execution service, and M→E is for public proof data publication and independent client execution; choosing to submit instead does not constitute a prerequisite for the launch. In a controlled environment, the actual acceptance is required, and there is no need for the messages to exist before the target network is activated. This is the production release condition, with no additional chain validity predicate or runtime online check added; the core bootstrap-first approach does not rely on Executor, and short pauses or backlogs after launch are not automatically suspended or refunded.

### 5.6 Activating Profile and Irreversible Upgrade

#### 5.6.1 Change Classification

| Type | Effective |
| --- | --- |
| Daily CL Native Configuration/Identity | After the Hub queue entry and CL legal acceptance, the next H takes effect; the initial Open is frozen, not treated as an additional Accepted-finalized |
| EL/L1 General Business Authorization, Owner, Source Rate/Local Suspension | Actual ordinary EVM call sequence; two-phase owner transfer is subject to successful acceptance; entry snapshot per §5.3 |
| Validity/Fund/Signature/SSZ/SMT/Fork/Contract/Proof/DA/Identity Rules | Protocol/Execution/Settlement/Deployment Profile is versioned to clarify the boundary between historical H/E and actual L1 Finality, state migration, and auditing |
| Unofficial P2P Wire Profile/RPC/Compressed Index | Per P2P §12.3, coordinate the activation of a unified Wire Profile, without modifying the original signature or root elements; any changes to the original authentication relationship shall be handled according to the Protocol Profile |
| Non-authoritative Executor TileProfile/Offline services | Per Executor special section §4/§12, the inspected release remains in its original format and responsibilities; no changes are made to RootIdentity, on-chain Proof, MessageID, native signature, or state transition; any changes related to on-chain commitments/ABI security semantics are activated according to the protocol |

Includes K, K_origin, Hash/Codec/RootIdentity, Registry and Hub core code/permission rules, NativeTransfer EIP-6780/Fork, Factory/CREATE2, P0/P1 upgrades, etc. These are not standard numerical parameters. The fixed asset address for L2ETH remains unchanged. The Owner of regular services does not exceed their authority to replace the core implementation; L2 only undergoes a hard fork, and the trust boundary for actual upgrades in L1 is defined according to §1.7.6.

#### 5.6.2 Preserving Historical Interpretation

Prepare, schedule, and activate. A live protocol change must bind the approved H/E boundary and verification program. Split Batches at the source STF Profile boundary. Proofs must match their actual sources and approved routes. Preserve Accepted-finalized facts, old messages, Caller addresses and origins, the original derivation of historical Callers that have yet to be created, external allowances, terminal states, refunds, paid markers, accrued earnings, supply and operating balances, CL economics, current native parameters, native entity ID allocation, creation acceptance H, EverBondQualified, nominations, historical beneficiary ledgers, and Registry entities and permissions. Keep the Hub's global sequence, consumed facts, and unconsumed queue continuously verifiable together with actual enqueue heights, callers, historical entry-point authorization, and Escrow custody records. An approved upgrade must not reclassify an old administrative request retroactively under the new Owner. Preserve FeeVersion and historical charging obligations within a source instance as in §6.8.3. A new SourceDomain establishes a new SourceKey without migrating external authorizations. For changes to SSZ, SMT Key/Leaf/Empty/Proof, Heap/FIFO, or native state structures, prove the before and after roots and every detail. Arbitrary setRoot is prohibited, as is extinguishing historical entitlements with new terminal-state rules. A separate Genesis forms a new network. The legacy bridge follows its own plan. Upgrades must preserve irreversible closures, refunds, receive readiness, Bootstrap facts, and valid historical proof paths for every old Outbox sealed root and the last Epoch. Ordinary cleanup, ring eviction, and instance replacement must preserve outstanding legal obligations.

Formal contract for the fixed L2 system contract upgrade is executed by the hard fork Protocol/Execution Profile. The protocol version takes effect based on the approved H; dedicated consensus results do not modify EL. If multiple approved upgrades expire during the CL-only period, the first NORMAL upgrade that meets the criteria will execute all unapplied EL conversions in the order specified before processing the standard block and BeginBlock, following a step-by-step verification of the actual previous version/CodeHash/Layout, subsequent and deterministic state transitions, and only after a common submission will the actual application position be advanced. The applied positions are determined by the parent execution state of authentication or historical Profile, not just by CodeHash; jumping steps or repeated applications are prohibited. Unselected candidates do not enter the formal state; all conversions for Go/Rust STF, Replay DA, and full proof authentication are performed, and the source STF Profile boundary forces the split of Batches. The worst resource for consecutive pending conversions must be closed, otherwise the combination will not be scheduled. For precise activation coordinates, one-time judgments, historical inputs/Witnesses, and resources, see the special section §19.3 on smart contracts.

The Hub stable instance identity and global sequence numbers remain unchanged due to hard splits. All historical backlog items retain their original SchemaID, original bytes, actual historical entry authorization, and requestId; they output original bytes and versions according to the current external framing. CL uses historical decoding/entry semantics and follows the original H rules for processing, without re-encoding old requests or retracing authentication based on the new Hub Owner. Upgrades require proof of complete historical queue decoding, maximum valid single/prefix, true fund synchronization, and joint proof of resource availability; otherwise, activation is blocked.

The complete SourceDomainDescriptor, SourceDomain, MessageVersion, CommitmentVersion, EpochCapacity, and tree commitment rules of the Outbox instance are fixed during the instance lifecycle. Any changes must be activated through a new Outbox instance and a new SourceDomain. The old instance retains message responsibility and the legal historical proof path as per §6.10, and complies with the normal redemption preservation conditions in §6.7. Only compatible code/Layout upgrades that do not alter the commitment semantics, identity, count, or historical proof relationships preserve the original instance.

#### 5.6.3 DA Billing Activation List

Initial real parent L1Anchor/Historical Fork, initial parameters and governance domain, Meter/algorithm version, actual payment received by DA Vault/L2DARegistry current DA Owner direct withdrawal, actual code/initial balance/safety permissions, four fields of Receipt and estimates, completion of T09D/T18D and applicable core G-A, G-B, G-C, G-D, G-E, G-G real proof and evidence (no need to wait for this network to be fully accepted before withdrawal is allowed). If not activated, no refund of old fees; algorithm/meter upgrade follows the Profile.

### 5.7 Availability and Chain Restoration Boundaries

| Scenario | Legal Actions |
| --- | --- |
| No Bid / All staff are temporarily in jail | Safe close the selected Attempt, same as H waiting; New Open compared to T_open |
| Only one qualified Seq | Blockable; Stop production if no positive Bid exists |
| No new L1Anchor | Legal INHERIT, no time limit shutdown; Parent L1 cost field + H valid parameters, fixed reward based on parent pool |
| Bridge root / Proof latency | Normal block; only executes authenticated historical messages and available business facts |
| L1: Both operation authorization sets are invalidated / Settlement delay | If the formal release or settlement is blocked, the legal production by L2 will not stop |
| Executor is missing | E→M service delay; Registry normal transactions are rotated immediately without a timeout for public takeover |
| Signed specification input cannot be recovered / Actual signing or final conflict | Restore original responsibility or perform safe shutdown per §1.6/§8 |
| The Validator is permanently offline and cannot be legally restored | Permitted permanent discontinuation |

---
