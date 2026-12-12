# Glamsterdam gas compatibility review

The Metis development execution profile activates Amsterdam at genesis. The contract suite exercises EIP-8038 account and storage prices and EIP-8037 state-gas accounting. New controlled Generic sources permit 160,000 execution gas at target CALL entry. Signed-transaction tests deliver first and subsequent ERC-20 approvals and transfers at this budget on Osaka and Amsterdam, including Amsterdam transactions with an empty state-gas reservoir. Existing envelopes keep their original budget and fee. [Execution profile](../../genesis/profile.json) · [Bridge configuration](../../tools/bridge/deploy.sh) · [Caller guarantee, SC13](../design/contracts/assets.md#143-real-full-call-gas)

Reviewed on 2026-12-02 against the working tree based on `157a98c4243431f350adee215e8da4361754029c`, including local bridge tooling changes. The 2026-12-03 remediation uses the same toolchain. Solidity 0.8.39, OpenZeppelin 5.7.0, Foundry 1.10.1 and geth v1.17.10. The Ethereum review procedure at `fd53a6ba55defd417734d2792daa70afba543838` provides eight source-review criteria. The checks below use local runtimes. [Upstream procedure](https://github.com/ethereum/glamsterdam-gas-invariants/blob/fd53a6ba55defd417734d2792daa70afba543838/AGENTS.md) · [Foundry settings](../../contracts/foundry.toml) · [Go dependency](../../go.mod)

## Generic callback budget

**Measured target cost (INV-4 and INV-7).** The same compiled `BridgedERC20.approve` was called in separate transactions, first creating an allowance and then updating it. Each transaction succeeded and the allowance equalled the requested amount. The frame column measures gas at the first and last opcodes of the token, excluding transaction intrinsic gas. The final opcode was a zero-cost RETURN. [Token](../../contracts/contracts/l2/assets/BridgedERC20.sol) · [Upstream gas table](https://github.com/ethereum/glamsterdam-gas-invariants/blob/fd53a6ba55defd417734d2792daa70afba543838/README.md#gas-costs-that-matter)

| Fork | Transaction gas limit | Gas decrease in token frame, first / update | Receipt gas charged, first / update |
| --- | ---: | ---: | ---: |
| Osaka | 500,000 | 24,734 / 7,634 | 46,306 / 29,206 |
| Amsterdam | 500,000 | 112,654 / 14,734 | 128,226 / 30,306 |
| Amsterdam | 20,000,000 | 14,734 / 14,734 | 128,226 / 30,306 |

Transfers from a funded Caller to a new recipient used 29,982 frame gas on Osaka and 125,202 on Amsterdam with an empty reservoir. Subsequent transfers to the same recipient used 12,882 and 27,282 respectively. The new 160,000 limit leaves 34,798 above the largest observed frame cost. The [callback regression](../../contracts/test/GenericTokenGas.t.sol) checks independent transaction boundaries and both account balances.

**Historical 100,000 budget (INV-1, INV-4, INV-6).** The source accepts a user-selected execution budget up to the implementation's immutable maximum and commits it in the envelope. The destination Caller checks EIP-150 and forwards that exact amount. The EVM also passes the available transaction-wide state-gas reservoir to the child. For the measured first approval, 100,000 execution gas falls short by 12,654 with an empty reservoir. From the same pre-delivery state, a signed 20,000,000-gas transaction delivered that historical envelope successfully and set allowance to 1. Replaying a previously failed envelope at that outer limit left its terminal outcome, zero allowance and fee credit intact. [Historical-budget regression](../../contracts/test/GenericDelivery.t.sol) The frozen budget specifies the execution gas at entry but leaves the available state gas dependent on the enclosing transaction and earlier work. The controlled worker uses an 8,000,000 transaction budget. At the time of the measurements, Ethereum-to-Metis execution required the active operator. Both directions now accept public submissions, so the first submitter can choose an outer gas limit different from the controlled worker’s. [Source budget](../../contracts/contracts/shared/bridge/GenericOutbox.sol) · [Caller](../../contracts/contracts/shared/bridge/GenericCaller.sol) · [L1 dispatcher](../../contracts/contracts/l1/L1BridgeDispatcher.sol) · [L2 dispatcher](../../contracts/contracts/l2/bridge/L2BridgeDispatcher.sol) · [Worker configuration](../../tools/devnet/bridge-network.mjs)

If the **target** reverts or runs out of gas and the dispatcher finishes, it records `GenericFailedFinal`. Resubmitting that message skips the call. The Ethereum-to-Metis service fee is earned on this terminal outcome. A failure in the **Caller, Factory or Dispatcher** rolls back the operation. Asset messages have a separate custody path. For new sends, size the target budget against supported callbacks with an empty reservoir, including first writes. The controlled ceiling is fixed in the source implementation, and an already-sent envelope retains its signed or committed value. The source wallet quotes the message fee, and the executor estimates the outer transaction. A successful transaction estimate can include a terminal target failure. Increasing the outer limit alone cannot guarantee the callback outcome. [Outcome and dispatch](../../contracts/contracts/shared/bridge/GenericDelivery.sol) · [Protocol failure and fee rules](../design/protocol/bridge.md)

Under EIP-8038, updating a clean nonzero slot on first access in a transaction increased the measured token frame cost by 7,100 gas, from 7,634 to 14,734. This existing-slot charge also applies when the state-gas reservoir is funded. Applications should budget for both the first write and recurring updates. [State-access pricing](https://eips.ethereum.org/EIPS/eip-8038#sstore-pricing)

The signed E→M execution included a 4,096-byte first approval, a target revert and a 100,000-gas allowance update. The receipts recorded one fee credit of 425,763 wei and two approvals by the deterministic Caller. The duplicate emitted zero logs. Re-execution with insufficient outer gas rolled back the target, outcomes and fee credit. Public M→E executions approved 1 then 2 from the same Caller at 160,000 and 100,000 respectively, and each source send paid the fixed fee of 13 wei. [M6.5 / T19G / SC13 evidence and reproduction](../plans/m6.md#controlled-generic-callback-gas)

## Other invariant results

| Upstream IDs | Reviewed behavior and evidence |
| --- | --- |
| INV-1, INV-6, INV-7 | The exact-call guard finishes memory expansion before reading GAS and allows 6,256 overhead for a zero-value call, including two cold account accesses. The cold delegated target observed 119,998 after its first GAS instruction from a 120,000 budget. With both accounts cold, a 127,000 wrapper budget reverted with `InsufficientCallGas` before changing the target storage. The 1,000 reserve in the production Caller covers its boolean return. Dispatcher outcome and fee writes are in the enclosing frame and revert atomically on failure. [GasEnvelope](../../contracts/contracts/shared/GasEnvelope.sol) · [Cold-call tests](../../contracts/test/ProofFeasibility.t.sol) · [Delivery tests](../../contracts/test/GenericDelivery.t.sol) |
| INV-2, INV-5 | The Generic dispatcher writes and deletes its persistent active context in one call. Returning state gas can affect subsequent work. Its reentrancy lock and the asset disposition commitment use transient storage. Service fees use the agreed source tariff and message parameters. Source inspection found no billing by subtracting GAS readings. [Generic context](../../contracts/contracts/shared/bridge/GenericDelivery.sol) · [Asset context](../../contracts/contracts/shared/bridge/AssetEndpoint.sol) · [Tariff](../../contracts/contracts/shared/bridge/GenericOutbox.sol) |
| INV-3, INV-6 | Caller creation uses typed CREATE2, checks identity and runtime hash on its lifecycle, and propagates deployment errors. The target success bit determines Generic outcome. Refund payments that invoke the recipient require success. The refund test checks retry after a recipient revert. NativeTransfer pays without invoking recipient code and its rollback test checks balances. [Factory](../../contracts/contracts/shared/bridge/GenericCallerFactory.sol) · [Deposit escrow](../../contracts/contracts/l2/requests/L2DepositEscrow.sol) · [NativeTransfer test](../../contracts/test/NativeTransfer.t.sol) |
| INV-4, INV-7 | A 133-opening settlement with the development verifier passed as a signed 13,000,000-gas transaction on both forks. Peak reported frame execution gas was 7,794,066 on Amsterdam and 7,907,133 on Osaka. For a fresh Amsterdam deployment, the compiled Hub and L1 dispatcher require 37,058,130 and 35,500,590 state gas respectively for code deposit alone (24,221 and 23,203 runtime bytes). The L1 deployment tool estimates each operation. [Settlement test](../../contracts/test/SettlementGasEnvelope.t.sol) · [L1 deployer](../../tools/bridge/deploy-l1.mjs) |
| INV-5, off-chain | The candidate writes the gas pool's block usage to the header and its cumulative charged usage to receipts. RPC and worker fees use transaction receipt gas. A normal block deploying 39,070 runtime bytes used 37,987 execution gas and 59,960,700 state gas. The test asserted the header's state-gas value and compared the receipt against geth. [Candidate](../../execution/candidate.go) · [Fee receipts](../../execution/receipt.go) · [Worker](../../executor/txmanager/manager.go) · [Block test](../../node/resource_test.go) |
| INV-8 | The bridge checks actual target and delegated code. Solidity tests covered missing and populated delegated targets. The node replayed signed installation and clearing transactions and checked the resulting code and nonce. Source review found no project bridge wallet setup that grants authority from a mined type-4 receipt alone. [Dispatcher](../../contracts/contracts/shared/bridge/GenericDelivery.sol) · [Node test](../../node/requests_test.go) |

The Metis Origin system call has independent budgets of 5,000,000 execution gas and 1,566,720 state gas. Evicting from a full 16-entry ring cost 92,749 execution and 97,920 state gas. The full-queue and MinBond cases also passed. [System call](../../execution/candidate.go) · [System resource tests](../../node/resource_test.go)

## Reproduction

```sh
(cd contracts && forge test --offline -vv)
go test -count=1 ./node -run '^Test(OriginRingEvictionCost|FullOriginQueueAndMinBond|FullBlockStateInterval|ReplayTransactionEnvelopes)$' -v
```

The Solidity suite passed all 78 tests across 25 suites. To reproduce the token measurement, start a fresh Anvil for each row, selecting the row's fork with `anvil --hardfork amsterdam --gas-limit 60000000 --steps-tracing` or the equivalent Osaka command. From the repository root, select the row's transaction gas limit below. The test uses the compiled runtime with empty storage. The ordinary allowance path reads no constructor immutables.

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

For the transfer measurement, start a fresh instance for each fork, install the same runtime and use the same owner, recipient and 500,000 outer limit. Seed ten tokens for the owner using the compiled storage layout. Repeat the receipt and trace reads above for each transfer.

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
