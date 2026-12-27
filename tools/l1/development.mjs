import { defineChain } from "viem";

// Ethereum execution network created by the local Gloas fixtures.
export function developmentL1(url) {
  return defineChain({
    id: 754157,
    name: "Development L1",
    nativeCurrency: { name: "ETH", symbol: "ETH", decimals: 18 },
    rpcUrls: { default: { http: [url] } },
  });
}
