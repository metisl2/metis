# Glamsterdam gas compatibility review

The development execution profile activates Amsterdam at Genesis. The contract suite exercises EIP-8038 account and storage prices and EIP-8037 state gas. The numerical examples below retain their original profile unless specifically identified as revised. For the current call, fee and rollback rules see [GenericCaller](../design/contracts/assets.md#sc-14) and the [revised measurements](../plans/m6.md#bridge-resource-measurements).

Reviewed on 2026-12-02 against the working tree based on `157a98c4243431f350adee215e8da4361754029c`, including local bridge tooling changes. The 2026-12-03 remediation uses the same toolchain. Solidity 0.8.39, OpenZeppelin 5.7.0, Foundry 1.10.1 and geth v1.17.10. The Ethereum review procedure at `fd53a6ba55defd417734d2792daa70afba543838` provides eight source-review criteria. The checks below use local runtimes. [Upstream procedure](https://github.com/ethereum/glamsterdam-gas-invariants/blob/fd53a6ba55defd417734d2792daa70afba543838/AGENTS.md) · [Foundry settings](../../contracts/foundry.toml) · [Go dependency](../../go.mod)

## Generic callback budget

**Measured target cost (INV-4 and INV-7).** The same compiled `BridgedERC20.approve` was called in separate transactions, first creating an allowance and then updating it. Each transaction succeeded and the allowance equalled the requested amount. The frame column measures gas at the first and last opcodes of the token, excluding transaction intrinsic gas. The final opcode was a zero-cost RETURN. [Token](../../contracts/contracts/l2/assets/BridgedERC20.sol) · [Upstream gas table](https://github.com/ethereum/glamsterdam-gas-invariants/blob/fd53a6ba55defd417734d2792daa70afba543838/README.md#gas-costs-that-matter)

| Fork | Transaction gas limit | Gas decrease in token frame, first / update | Receipt gas charged, first / update |
| --- | ---: | ---: | ---: |
| Amsterdam | 500,000 | 112,654 / 14,734 | 128,226 / 30,306 |
| Amsterdam | 20,000,000 | 14,734 / 14,734 | 128,226 / 30,306 |

Transfers from a funded Caller to a new recipient used 125,202 frame gas on Amsterdam with an empty reservoir. Subsequent transfers to the same recipient used 27,282. The new 160,000 limit leaves 34,798 above the largest observed frame cost. The [callback regression](../../contracts/test/GenericTokenGas.t.sol) checks independent transaction boundaries and both account balances.

**Historical 100,000 budget (INV-1, INV-4, INV-6).** New sends respect the current source maximum. The original gas limit remains committed. The receiving Caller checks EIP-150 and forwards the greater of the committed gas and a transaction-wide floor. A user can fund an increase above either historical or current source limits. The available transaction-wide state gas reservoir also affects the work the target can perform.

On the revised bridge a reverting target or insufficient gas in any required frame reverts delivery and leaves the message available. A retry must use the original data. The service fee was paid once to the local Vault at append. A successful EVM CALL returning false succeeds at the bridge layer.

Under EIP-8038, updating a clean nonzero slot on first access in a transaction increased the measured token frame cost by 7,100 gas, from 7,634 to 14,734. This existing-slot charge also applies when the state-gas reservoir is funded. Applications should budget for both the first write and recurring updates. [State-access pricing](https://eips.ethereum.org/EIPS/eip-8038#sstore-pricing)

In the revised [signed Generic run](../plans/m6.md#bridge-resource-measurements) the second submission of the same calldata produced zero logs. [BridgeCallbacks](../../contracts/test/BridgeCallbacks.t.sol) verifies a failing 10,000-gas request followed by a successful 800,000-gas retry without a second source fee.

## Other invariant results

| Upstream IDs | Reviewed behavior and evidence |
| --- | --- |
| INV-1, INV-6, INV-7 | The exact-call guard finishes memory expansion before reading GAS and allows 6,256 overhead for a zero-value call, including two cold account accesses. The cold delegated target observed 119,998 after its first GAS instruction from a 120,000 budget. With both accounts cold, a 127,000 wrapper budget reverted with `InsufficientCallGas` before changing the target storage. The 1,000 reserve in the production Caller covers its boolean return. Dispatcher outcome and fee writes are in the enclosing frame and revert atomically on failure. [GasEnvelope](../../contracts/contracts/shared/GasEnvelope.sol) · [Cold-call tests](../../contracts/test/ProofFeasibility.t.sol) · [Delivery tests](../../contracts/test/GenericDelivery.t.sol) |
| INV-2, INV-5 | The [Dispatcher](../../contracts/contracts/shared/bridge/GenericDelivery.sol) holds three transient context values. Independent locks and a transient [principal authorization](../../contracts/contracts/shared/bridge/Principal.sol) expire with the transaction. Ordinary success clears them before returning. Verify a valid callback, reply and failed retry without an outstanding authorization. |
| INV-3, INV-6 | CREATE2 deployment and reuse preserve the authenticated Caller and runtime. A failed payment restores the original debit and permits retry. NativeTransfer pays without a recipient callback. See the [native withdrawal retry](../../contracts/test/FreshERC20Bridge.t.sol). |
| INV-4, INV-7 | The original 64-Batch development settlement reported peak frame execution gas of 442,391 and peak transaction gas of 1,760,710 on Amsterdam. For that earlier deployment the compiled Hub and L1 dispatcher require 37,058,130 and 35,500,590 state gas respectively for code deposit alone (24,221 and 23,203 runtime bytes). The L1 deployment tool estimates each operation. [Settlement test](../../contracts/test/SettlementGasEnvelope.t.sol) · [L1 deployer](../../tools/bridge/deploy-l1.mjs) |
| INV-5, off-chain | The candidate writes the gas pool's block usage to the header and its cumulative charged usage to receipts. RPC and worker fees use transaction receipt gas. A normal block deploying 39,070 runtime bytes used 37,987 execution gas and 59,960,700 state gas. The test asserted the header's state-gas value and compared the receipt against geth. [Candidate](../../execution/candidate.go) · [Fee receipts](../../execution/receipt.go) · [Worker](../../txmanager/manager.go) · [Block test](../../node/resource_test.go) |
| INV-8 | The bridge checks actual target and delegated code. Solidity tests covered missing and populated delegated targets. The node replayed signed installation and clearing transactions and checked the resulting code and nonce. Source review found no project bridge wallet setup that grants authority from a mined type-4 receipt alone. [Dispatcher](../../contracts/contracts/shared/bridge/GenericDelivery.sol) · [Node test](../../node/requests_test.go) |

The Metis Origin system call has independent budgets of 5,000,000 execution gas and 1,566,720 state gas. Evicting from a full 16-entry ring cost 91,694 execution and 97,920 state gas. The full-queue and MinBond cases also passed. [System call](../../execution/candidate.go) · [System resource tests](../../node/resource_test.go)

## Reproduction

```sh
(cd contracts && forge test --offline -vv)
go test -count=1 ./node -run '^Test(OriginRingEvictionCost|FullOriginQueueAndMinBond|FullBlockStateInterval|ReplayTransactionEnvelopes)$' -v
```

To reproduce the token measurement, start a fresh Anvil for each row with `anvil --hardfork amsterdam --gas-limit 60000000 --steps-tracing`. From the repository root, select the row's transaction gas limit below. The test uses the compiled runtime with empty storage. The ordinary allowance path reads no constructor immutables.

```sh
limit=500000
token=0x7777777777777777777777777777777777777777
spender=0x2222222222222222222222222222222222222222
owner=$(cast rpc eth_accounts | jq -r '.[0]')
cast rpc anvil_setCode "$token" "$(jq -r '.deployedBytecode.object' contracts/out/BridgedERC20.sol/BridgedERC20.json)"
for amount in 1 2; do
  tx=$(cast send --json --unlocked --from "$owner" --gas-limit "$limit" "$token" 'approve(address,uint256)' "$spender" "$amount" | jq -r .transactionHash)
  cast call "$token" 'allowance(address,address)(uint256)' "$owner" "$spender"
  cast receipt "$tx" gasUsed
  cast rpc debug_traceTransaction "$tx" '{"disableStorage":true,"disableStack":true,"disableMemory":true}' | jq '.structLogs | .[0].gas - .[-1].gas'
done
```

For the transfer measurement, start a fresh Amsterdam instance for each row, install the same runtime and use the same owner, recipient and 500,000 outer limit. Seed ten tokens for the owner using the compiled storage layout. Repeat the receipt and trace reads above for each transfer.

```sh
layout=contracts/out/BridgedERC20.sol/BridgedERC20.json
balances=$(jq -r '.storageLayout.storage[] | select(.label=="_balances").slot' "$layout")
supply=$(jq -r '.storageLayout.storage[] | select(.label=="_totalSupply").slot' "$layout")
cast rpc anvil_setStorageAt "$token" "$(cast index address "$owner" "$balances")" "$(cast to-uint256 10)"
cast rpc anvil_setStorageAt "$token" "$(cast to-uint256 "$supply")" "$(cast to-uint256 10)"
for amount in 1 2; do
  tx=$(cast send --json --unlocked --from "$owner" --gas-limit 500000 "$token" 'transfer(address,uint256)' "$spender" "$amount" | jq -r .transactionHash)
  cast rpc debug_traceTransaction "$tx" '{"disableStorage":true,"disableStack":true,"disableMemory":true}' | jq '.structLogs | .[0].gas - .[-1].gas'
  cast call "$token" 'balanceOf(address)(uint256)' "$spender"
done
```

## Protocol references

At Ethereum EIPs revision `fa75b0dd6ddc156bc9dddccd1ff21d2cbb703fac`, a cold write creating a slot costs **110,020 gas** for the write alone, including 97,920 state gas. A cold first change to a clean, existing nonzero slot costs **12,100**. Creating an account costs **183,600 state gas**, and depositing contract code costs **1,530 state gas per byte**. These values let a reviewer rule out a budget when the operations alone exceed it. A full budget also includes the remaining execution, transaction overhead and applicable refunds. [EIP-8037](https://github.com/ethereum/EIPs/blob/fa75b0dd6ddc156bc9dddccd1ff21d2cbb703fac/EIPS/eip-8037.md) · [EIP-8038](https://github.com/ethereum/EIPs/blob/fa75b0dd6ddc156bc9dddccd1ff21d2cbb703fac/EIPS/eip-8038.md)

An ordinary transaction starts with a positive state-gas reservoir when its gas limit exceeds 16,777,216. A child frame receives the entire current reservoir, while EIP-150 limits forwarded execution gas. The EVM `GAS` opcode sees only execution gas remaining. Cross-frame refills can credit the reservoir even when it started empty. Separately, receipt deltas measure the gas charged to each sender after refunds and the calldata floor. The block header records the larger of the cumulative execution-gas and state-gas dimensions, so the last receipt and the header can legitimately differ. [EIP-8037 accounting and receipt rules](https://github.com/ethereum/EIPs/blob/fa75b0dd6ddc156bc9dddccd1ff21d2cbb703fac/EIPS/eip-8037.md#multidimensional-metering-for-state-creation-costs)

## Limitations

The 160,000 ceiling covers the tested standard ERC-20 paths. Third-party code and earlier deployments require their own budget assessment. The signed type-4 test covers successful application and clearing. It does not exercise authorization rollback for insufficient runtime gas. Production verifier cost, target-chain deployment limits, externally operated senders and outstanding messages remain outside the measured scope. [Release gates](../release.md) · [Upstream evidence criteria](https://github.com/ethereum/glamsterdam-gas-invariants/blob/fd53a6ba55defd417734d2792daa70afba543838/AGENTS.md#step-5-verify)
