# Project Collaboration Rules

Metis is an Ethereum Layer 2 with native consensus, geth execution, blob data availability, L1 settlement, and a bidirectional bridge.

Use local fixtures or isolated devnets with test accounts, keys, and assets for routine protocol tests. Limit live network checks to the targets and actions specified by the task.

## Documentation and Work Packages

- Start work packages from the [development plan](docs/plans.md). Open the milestone task and confirm the work package and acceptance IDs. Follow the [status and evidence rules](docs/plans.md#task-status-and-acceptance-evidence) when recording results.
- Use the [design index](docs/design/README.md) to consult the applicable versions of the main and specialized specifications. Resolve conflicts using the [specification hierarchy](docs/design/protocol/architecture.md#02-specification-level-and-conflict-priority). Update the owning design and applicable [machine-readable specifications](spec/) for protocol or cross-component contract changes.
- Update the relevant [user guide](README.md#running-and-operating-metis) when a reusable procedure changes. Give operators the required inputs, steps and observable results.
- When validating a target network or actual deployment, update the applicable [release gate](docs/release.md#release-gates). For formal legacy cutover, update the [cutover plan](docs/legacy-cutover.md). Record on-site evidence and go-live actions based on actual results.

## Engineering Decisions

- Refactor or replace unfinished implementations in place, including breaking changes. Update callers and documentation together. Skip migration paths, compatibility layers and version bumps solely for intermediate stages. Preserve specified upgrade and historical replay behavior.
- Prefer the standard library and established libraries. Reimplement existing capabilities only for a specific reason. Extract abstractions for meaningful reuse, clarity in complex operations or isolation of domain and trust boundaries.
- Reuse domain constants from the owning module or its dependencies. Define recurring values at the narrowest shared scope and name their purpose and units. Keep distinct concepts separate even when values match. Keep ordinary counts, indices and independent test expectations readable as literals.
- Validate unknown values once at their trust boundary. Rely on guarantees from constructors and internal types. Prefer concrete types and narrow interfaces over `any`.

## Investigation and Scope

- Investigate the full supported behavior relevant to the task. Report all confirmed issues encountered, including rare reachable cases. Distinguish correct behavior from defects and revise conclusions when evidence changes.
- Unless the project specifies otherwise, assume the operator is a collaborator working on their own machine. Validate at the actual operating boundary and keep defenses proportionate.
- Add a hash, checksum, or fingerprint only if it replaces a materially more expensive operation and its result determines what happens next.
- Reserve feature flags, migration frameworks, compatibility layers, and wrappers for cases that occur in this project.
- Include uncommon encodings, symlink races, and millisecond-scale races only when supported use can reach them. Demonstrate practical reachability for any such case.
- Before adding complexity for speculative or extremely unlikely races or security edge cases, explain the concrete failure mode, its likelihood, and the cost of the added complexity. Obtain the user's approval before expanding scope for those cases.
- Honor explicit security, migration, validation and review requirements. Apply protocol-mandated hash authentication, security invariants and release gates as designed.

## Decisions and Completion

- Choose among reasonable approaches and explain material trade-offs. Ask when consequences differ materially or a choice is hard to reverse. Defer nonblocking decisions and continue.
- If an approach fails, try another within scope. Continue independent work when a dependency blocks part of the task. Explain the blocker and what would let work resume. Obtain approval before substituting a different deliverable.
- Complete all requested deliverables and verify each applicable acceptance property. Honor additional checks the user requests. Run a check only when both the concrete failure it could detect for this change and its effect on the next action are clear. Rerun passing checks only when changes, failures or open questions warrant it.

## Risk-Driven Verification

Verification must produce sufficient, credible, reproducible evidence that the implementation satisfies protocol correctness and security requirements under explicit trust assumptions and a defined threat model. Select [verification methods](docs/development.md#verification-strategy) by property and failure mode. No method, including E2E, has universal priority.

### Mandatory Requirements

1. **Correctness First** — Before implementation, use the versioned design to identify the applicable protocol specifications, invariants, security properties, and trust assumptions. Base the verification strategy on them.
2. **Risk-Driven** — Prioritize failure modes that could cause consensus forks, loss of assets, inconsistent state, authorization failures, or violations of protocol security. Verify the critical paths affected by the change, including accounting and withdrawals, authorization and upgrades, consensus and rewards, deterministic execution, cryptographic commitments and proofs, bridge messages, and finality.
3. **Direct Verification** — Verify each property at the smallest sufficient scope where it is directly observable. Establish low-level security properties with direct evidence.
4. **Adversarial Verification** — Cover normal operation and the relevant adversarial cases in the threat model, including malicious inputs, boundary conditions, replay, reentrancy, concurrency, network failures, node failures, and other adversarial scenarios.
5. **Independent Verification** — Derive expected results from the protocol specification, independent test vectors, or an independent implementation whenever possible. Correctness needs evidence independent of the logic under test.
6. **Complementary Verification** — Add the necessary integration and E2E tests for work spanning components, trust boundaries, or the full protocol lifecycle. Verify critical properties directly as well.
7. **Verification Integrity** — Keep tests, acceptance criteria, protocol constraints, and mandatory verification gates intact when pursuing passing results or shorter CI times.
8. **Evidence-Based Completion** — At delivery, report the checks, actual results, unverified properties, and residual risks for each target property. Provide the inputs, commands, artifacts, and expected results needed to reproduce verification independently, using the acceptance evidence rules below. A separate test report is unnecessary. Pass counts, coverage, and successful E2E runs are insufficient on their own.

### Verification and Test Maintenance

- Identify which failure modes the existing evidence can detect. Reuse sufficient checks. Close gaps by extending cases, adding tests, or selecting a better-suited method. Retain independent evidence or complementary checks when they add coverage for the same property. Preserve meaningful boundaries and regression inputs when combining equivalent cases.
- For fixes, reproduce the observable failure with its triggering conditions when possible, then verify the fix under those same conditions. For refactors, run existing checks for the affected behavior and invariants. For new or changed interfaces, cover the promised success behavior and failure modes.
- Use static checks as needed for formatting, comment, or wording changes. If a documentation change affects a protocol contract, acceptance criteria, or reproduction steps, check the corresponding implementation, gate, or command.
- In PRs, run the checks needed to decide whether the change can merge. Use scheduled or release jobs for additional stress and load testing, long fuzz runs, or invariant exploration.
- Apply all [test maintenance rules](docs/development.md#test-maintenance) for test selection, observable assertions, reproducibility and the languages involved. Use shared vectors with independent expectations for common Go and Rust protocol behavior.
- Complete test maintenance in the implementation task. Update existing tests and vectors, add tests for new behavior and run regressions. Preserve test intent and every applicable assertion. Before formal release, migrate or regenerate vectors as needed without retaining intermediate formats solely for compatibility.

## Acceptance Evidence and Delivery

- Follow the [acceptance evidence rules](docs/plans.md#recording-acceptance-evidence) for development, release and cutover records.
- Write for the intended audience. Lead with verified results and group limitations together. Report unresolved issues, failed acceptance checks and all applicable gates, including pending gates. Omit process notes, discarded approaches and AI attribution. Honor explicit requests to omit a topic.
