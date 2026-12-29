# Metis L2

Metis L2 nodes run native consensus and geth execution. The chain supports signed historical replay, unsigned Ethereum Blob DA, settlement-derived RPC tags, and a bidirectional bridge with an Executor service. The repository tests settlement with a development verifier. Production proofs and target-network activation are tracked in the [release plan](docs/release.md#release-gates). This repository contains the Go nodes, Rust libraries for replay and proof inputs, Solidity contracts, and a TypeScript SDK.

## Local Quickstart

Install Git, Make, Go, rustup, Foundry, Node.js, and pnpm. Run these commands from the repository root.

```sh
make bootstrap
make core-devnet-up
node tools/devnet/network.mjs status
```

The status output lists one Validator, two Sequencers, and two Relays. Stop the devnet with `make core-devnet-down`. Run `make check` for the [full development checks](docs/development.md).

## Production commands

`make build-go` writes the following commands to `build/`.

| Command | Responsibilities |
| --- | --- |
| `metis-node` | Run nodes, manage Genesis and history, and recover state. |
| `metis-da` | Build, serve, publish, and verify data availability and settlement artifacts. |
| `metis-executor` | Index, publish proofs, and execute cross-chain messages. |
| `metis-key` | Generate encrypted keys and prepare native public keys and proofs. |

## Documentation

### Running and Operating Metis

- [Genesis and Local Ethereum L1](docs/guides/genesis-and-l1.md)
- [Deploy L1 Settlement and Bridge Contracts](docs/guides/l1-deployment.md)
- [Devnet, Transactions, and Archiving](docs/guides/devnet.md)
- [Full and Archive Nodes, Snapshots, and Pruning](docs/guides/full-and-archive.md)
- [Node RPC Methods, Role Access and Read Consistency](docs/guides/node-rpc.md)
- [Node Logs, Metrics and Traces](docs/guides/node-observability.md)
- [Replay DA and Settlement](docs/guides/da-settlement.md) · [Switch development Codec 1 data](docs/guides/da-settlement.md#start-the-builder) · [Verify a complete proof delivery](docs/guides/da-settlement.md#checking-a-proof-delivery)
- [Browser Bridge, Dual-Chain Devnet and Executor](docs/guides/bridge-executor.md) · [Change source limits and fees](docs/guides/bridge-executor.md#change-source-limits-and-fees)

### Development and Protocol

- [Build and Development Checks](docs/development.md) and [Verification Strategy](docs/development.md#verification-strategy)
- [Protocol Specifications and Implementation Audit](docs/design/README.md)
- [Development Plan and Acceptance Evidence](docs/plans.md)
- [Production Release Gates](docs/release.md#release-gates)
- [Legacy Cutover Plan](docs/legacy-cutover.md)
