import { bridgeVersionV1 } from "@metisl2/sdk/bridge";
import { z } from "zod";
import { getAddress, isAddress, isHash, type Hash } from "viem";

const address = z
  .string()
  .refine(isAddress)
  .transform((value) => getAddress(value));
const hash = z.custom<Hash>((value) => typeof value === "string" && isHash(value));
const deployment = z.object({ Account: address, CodeHash: hash });
const endpoint = z
  .string()
  .min(1)
  .transform((value, ctx) => {
    try {
      const url = new URL(value, document.baseURI);
      if (["https:", "http:"].includes(url.protocol)) return url.href;
    } catch {
      /* report the field in the configuration error */
    }
    ctx.addIssue({ code: "custom", message: "Expected an HTTP(S) endpoint" });
    return z.NEVER;
  });
const chain = z.object({
  name: z.string().min(1),
  chainId: z.number().int().positive(),
  genesisHeight: z.number().int().nonnegative().default(0),
  genesisHash: hash,
  rpc: endpoint,
  explorerApi: endpoint.optional(),
  outbox: address,
  dispatcher: address,
  registry: address,
  factory: address,
  fromBlock: z.number().int().nonnegative(),
  instance: z.object({
    id: hash,
    domain: hash,
    bridgeVersion: z.literal(bridgeVersionV1),
    capacity: z
      .number()
      .int()
      .min(1)
      .max(2 ** 32),
  }),
});
const pair = z
  .object({
    name: z.string().min(1),
    l1: chain,
    l2: chain,
    escrow: address,
    l1Origin: address,
    mirror: endpoint,
    proof: z.object({
      network: hash,
      instance: hash,
      registry: address,
      settlement: address,
      receiver: deployment,
      settlementDeployment: deployment,
    }),
    assets: z.array(
      z.object({
        mappingCommitment: hash,
        symbol: z.string().min(1),
      }),
    ),
  })
  .refine(
    (p) => p.l1.chainId !== p.l2.chainId,
    "Source and destination must have distinct chain IDs",
  )
  .refine(
    (p) => p.l1.genesisHeight === 0 && p.l2.fromBlock >= p.l2.genesisHeight,
    "Invalid Ethereum genesis height or Metis history start",
  );
export type Pair = z.infer<typeof pair>;
export type Network = Pair["l1"];
export type Asset = Pair["assets"][number];
export const deploymentKey = (p: Pair) =>
  [p.l1.genesisHash, p.l2.genesisHash, p.proof.instance, p.l1.outbox, p.l2.outbox].join(".");
export const configuration = z
  .object({ pairs: z.array(pair) })
  .refine(
    (cfg) => new Set(cfg.pairs.map(deploymentKey)).size === cfg.pairs.length,
    "Duplicate bridge deployment",
  );
