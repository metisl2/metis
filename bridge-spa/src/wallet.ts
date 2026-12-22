import { useEffect, useState } from "react";
import {
  createPublicClient,
  custom,
  getAddress,
  isAddressEqual,
  numberToHex,
  type Address,
  type EIP1193Provider,
  type Hash,
} from "viem";
import type { Network } from "./config";

export type Injected = { info: { uuid: string; name: string }; provider: EIP1193Provider };
export function useWallet() {
  const [choices, setChoices] = useState<Injected[]>([]);
  const [selected, setSelected] = useState<Injected>();
  const [accounts, setAccounts] = useState<Address[]>([]);
  const [account, setAccount] = useState<Address>();
  useEffect(() => {
    const fallback = (window as Window & { ethereum?: EIP1193Provider }).ethereum;
    if (fallback)
      setChoices([{ provider: fallback, info: { uuid: "legacy", name: "Browser wallet" } }]);
    const announce = (event: Event) => {
      const entry = (event as CustomEvent<Injected>).detail;
      if (!entry?.provider?.request || !entry.info?.uuid || !entry.info?.name) return;
      setChoices((existing) => [
        ...existing.filter(
          (item) => item.provider !== entry.provider && item.info.uuid !== entry.info.uuid,
        ),
        entry,
      ]);
    };
    window.addEventListener("eip6963:announceProvider", announce);
    window.dispatchEvent(new Event("eip6963:requestProvider"));
    return () => window.removeEventListener("eip6963:announceProvider", announce);
  }, []);
  useEffect(() => {
    if (!selected) return;
    const change = (values: readonly string[]) => {
      const next = values.map((v) => getAddress(v));
      setAccounts(next);
      setAccount((current) => next.find((v) => current && isAddressEqual(current, v)) ?? next[0]);
    };
    const disconnect = () => change([]);
    selected.provider.on?.("accountsChanged", change);
    selected.provider.on?.("disconnect", disconnect);
    return () => {
      selected.provider.removeListener?.("accountsChanged", change);
      selected.provider.removeListener?.("disconnect", disconnect);
    };
  }, [selected]);
  async function connect(wallet: Injected) {
    const result = await wallet.provider.request({ method: "eth_requestAccounts" });
    const next = result.map((v) => getAddress(v));
    setAccounts(next);
    setAccount(next[0]);
    setSelected(wallet);
  }
  return { choices, selected, connect, accounts, account, setAccount };
}

export async function switchNetwork(provider: EIP1193Provider, network: Network, symbol: string) {
  const chainId = numberToHex(network.chainId);
  if (BigInt(await provider.request({ method: "eth_chainId" })) !== BigInt(chainId)) {
    try {
      await provider.request({ method: "wallet_switchEthereumChain", params: [{ chainId }] });
    } catch (err) {
      if ((err as { code?: number }).code !== 4902) throw err;
      await provider.request({
        method: "wallet_addEthereumChain",
        params: [
          {
            chainId,
            chainName: network.name,
            nativeCurrency: { name: symbol, symbol, decimals: 18 },
            rpcUrls: [network.rpc],
          },
        ],
      });
      await provider.request({ method: "wallet_switchEthereumChain", params: [{ chainId }] });
    }
  }
}
export async function sendChecked(
  provider: EIP1193Provider,
  network: Network,
  account: Address,
  tx: { to: Address; data: Hash; value: bigint },
  fees: { gas: bigint; maxFeePerGas: bigint; maxPriorityFeePerGas: bigint },
  beforeSend: () => Promise<void>,
) {
  const client = createPublicClient({ transport: custom(provider), cacheTime: 0 });
  const [id, genesis, accounts] = await Promise.all([
    client.getChainId(),
    client.getBlock({ blockNumber: 0n }),
    provider.request({ method: "eth_accounts" }),
  ]);
  if (
    id !== network.chainId ||
    genesis.hash !== network.genesisHash ||
    !accounts.some((a) => isAddressEqual(a, account))
  )
    throw Error("Wallet account or network changed");
  await beforeSend();
  return provider.request({
    method: "eth_sendTransaction",
    params: [
      {
        chainId: numberToHex(id),
        from: account,
        to: tx.to,
        data: tx.data,
        value: numberToHex(tx.value),
        gas: numberToHex(fees.gas),
        maxFeePerGas: numberToHex(fees.maxFeePerGas),
        maxPriorityFeePerGas: numberToHex(fees.maxPriorityFeePerGas),
      },
    ],
  });
}
