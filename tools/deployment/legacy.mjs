// Assemble the complete, frozen Legacy batch for one underlying. The approval
// tree order is independent of the increasing registration order on each chain.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import {
  concatHex,
  createPublicClient,
  encodeAbiParameters,
  encodeFunctionData,
  http,
  isAddressEqual,
  keccak256,
  parseAbiParameters,
  stringToHex,
  zeroAddress,
  zeroHash,
} from "viem";
import { parseProtocolJSON, stringifyProtocolJSON } from "../da/protocol-json.mjs";

const read = (file) => parseProtocolJSON(readFileSync(file));
const project = (file) => read(new URL("../../" + file, import.meta.url));
const { legacyController, legacyERC20, nativeTransfer } = project("spec/protocol/bridge.json");
const { SystemAddresses: system } = project("spec/protocol/v1.json");
const registryABI = () =>
  project("contracts/out/LegacyAssetMappingRegistry.sol/LegacyL1AssetMappingRegistry.json").abi;
const tag = (s) => keccak256(stringToHex("METIS_" + s + "_V1"));
const pair = (a, b) => keccak256(concatHex([a, b].sort()));
const hash = (types, values) => keccak256(encodeAbiParameters(parseAbiParameters(types), values));

// Reservations include pending and zero-supply contracts, independently of
// the approval tree and the set of funded opening balances.
export function preservedTokens({ Migration: m, GenericBridge: b }) {
  const pairs = m.PreservedTokens ?? [];
  const assets = new Map();
  for (const { L1Token, L2Asset } of pairs) {
    const asset = L2Asset.toLowerCase();
    assert(!assets.has(asset), "duplicate inherited token");
    assert(
      !isAddressEqual(L1Token, zeroAddress) && !isAddressEqual(L1Token, b.L1METISToken),
      "reserved underlying",
    );
    assets.set(asset, L1Token);
  }
  for (const { Registration: r } of m.AssetApprovals ?? []) {
    if (isAddressEqual(r.L1Token, zeroAddress) || isAddressEqual(r.L1Token, b.L1METISToken))
      continue;
    assert.equal(r.Directions, legacyERC20.directions, "Legacy ERC20 requires both directions");
    assert.equal(
      assets.get(r.L2Asset.toLowerCase())?.toLowerCase(),
      r.L1Token.toLowerCase(),
      "not an original token pair",
    );
  }
  return pairs;
}

export function deriveLegacyLeaves(manifest, genesisHash, controllerHash) {
  const { GenericBridge: b, Migration: m } = manifest;
  assert(b && m, "Legacy bridge required");
  preservedTokens(manifest);
  const domain = hash(
    "bytes32,bytes32,bytes32,address,address,address,address,address,address,address,address,address",
    [
      tag("ASSET_DOMAIN"),
      genesisHash,
      manifest.Instance,
      b.Registry.Account,
      b.Hub.Account,
      b.Receiver.Account,
      b.Escrow.Account,
      system.L2AssetMappingRegistry,
      system.L2Outbox,
      system.L2BridgeDispatcher,
      system.L2NativeReserve,
      nativeTransfer,
    ],
  );
  const rows = (m.AssetApprovals ?? []).map(({ Registration: r, Funding: f }) => {
    const kind = isAddressEqual(r.L1Token, zeroAddress)
      ? 1
      : isAddressEqual(r.L1Token, b.L1METISToken)
        ? 2
        : 4;
    const registration = [
      r.L1Token,
      r.L2Asset,
      r.Generation,
      r.Directions,
      r.Decimals,
      r.L1CodeHash,
      r.L2CodeHash,
    ];
    const funding = [
      f.LiabilityRoot,
      f.BackingBlockHash,
      f.SettlementEvidence,
      BigInt(f.TotalLiability),
      BigInt(f.AttributableBacking),
    ];
    const leaf = hash(
      "bytes32,bytes32,uint8,(address,address,uint32,uint8,uint8,bytes32,bytes32),address,bytes32,(bytes32,bytes32,bytes32,uint256,uint256)",
      [
        tag("LEGACY_MAPPING_APPROVAL"),
        domain,
        kind,
        registration,
        legacyController,
        controllerHash,
        funding,
      ],
    );
    return { registration, funding, leaf };
  });
  return { domain, rows };
}

// Admission and solvency must authenticate every leaf before selecting any
// subset. Only the local deployment fixture constructs its own approval root.
export function legacyApprovals(manifest, genesisHash, controllerHash) {
  const { domain, rows } = deriveLegacyLeaves(manifest, genesisHash, controllerHash);
  const m = manifest.Migration;
  if (!rows.length) {
    assert.equal(m.ApprovedMappings, zeroHash);
    return { domain, rows, positions: new Map(), tree: [] };
  }
  const leaves = rows.map((r) => r.leaf).sort();
  const positions = new Map(leaves.map((leaf, i) => [leaf, 2 * leaves.length - 2 - i]));
  assert.equal(positions.size, leaves.length, "duplicate Legacy approval");
  const tree = Array(2 * rows.length - 1);
  for (const [leaf, i] of positions) tree[i] = leaf;
  for (let i = rows.length - 2; i >= 0; i--) tree[i] = pair(tree[2 * i + 1], tree[2 * i + 2]);
  assert.equal(tree[0], m.ApprovedMappings, "approval root differs");
  return { domain, rows, positions, tree };
}

export function legacyBatch(manifest, genesisHash, controllerHash, underlying) {
  const { domain, rows, positions, tree } = legacyApprovals(manifest, genesisHash, controllerHash);
  const pairs = (manifest.Migration.PreservedTokens ?? []).filter((p) =>
    isAddressEqual(p.L1Token, underlying),
  );
  if (!rows.length) return { domain, pairs, commitments: [], data: null };
  const selected = rows
    .filter((r) => isAddressEqual(r.registration[0], underlying))
    .sort((a, b) => a.registration[2] - b.registration[2]);
  assert(selected.length, "underlying has no approval");
  let generation = 0;
  const entries = selected.map(({ registration, funding, leaf }) => {
    assert(registration[2] > generation, "repeated or invalid generation");
    generation = registration[2];
    const proof = [];
    for (let i = positions.get(leaf); i > 0; i = Math.floor((i - 1) / 2))
      proof.push(tree[i % 2 ? i + 1 : i - 1]);
    return { registration, funding, proof };
  });
  return {
    domain,
    pairs,
    commitments: selected.map((r) => r.leaf),
    data: encodeFunctionData({
      abi: registryABI(),
      functionName: "registerLegacy",
      args: [entries],
    }),
  };
}

// Both calls are read-only simulations against explicitly pinned blocks. A
// previously installed generation must cause rejection.
export async function checkBatch(client, block, registry, owner, batch, root, codeHash) {
  const abi = registryABI();
  const at = { blockHash: block, requireCanonical: true };
  const call = (method, args = []) =>
    client.readContract({ abi, address: registry, functionName: method, args, ...at });
  const runtime = await client.getCode({ address: registry, ...at });
  assert(runtime && keccak256(runtime) === codeHash, "registry runtime differs");
  assert.equal(await call("assetDomain"), batch.domain, "asset domain differs");
  assert.equal(await call("approvedMappings"), root, "registry approval root differs");
  assert(isAddressEqual(await call("owner"), owner), "registry owner differs");
  if (batch.pairs.length)
    assert(await call("hasLegacyToken", [batch.pairs[0].L1Token]), "unreserved underlying");
  for (const { L1Token, L2Asset } of batch.pairs)
    assert(
      isAddressEqual(await call("legacyUnderlying", [L2Asset]), L1Token),
      "original token reservation differs",
    );
  if (!batch.data) return null;
  await client.call({ to: registry, account: owner, data: batch.data, ...at });
  return { blockHash: block, from: owner, to: registry, data: batch.data };
}

if (import.meta.main) {
  const [dir, codeFile, underlying, ethereumBlock, metisBlock, l1Owner] = process.argv.slice(2);
  assert(
    l1Owner && process.env.L1_RPC_URL && process.env.L2_RPC_URL,
    "expected NETWORK CODE_HASHES TOKEN L1_HASH L2_HASH L1_REGISTRY_OWNER and both RPC URLs",
  );
  const manifest = read(join(dir, "manifest.json"));
  const { genesis } = read(join(dir, "authority.json"));
  const hashes = read(codeFile);
  const expected = (address) => {
    const item = Object.entries(hashes).find(([key]) => isAddressEqual(address, key));
    assert(item, "missing Genesis code hash for " + address);
    return item[1];
  };
  const [e, m] = [process.env.L1_RPC_URL, process.env.L2_RPC_URL].map((url) =>
    createPublicClient({ transport: http(url) }),
  );
  const b = manifest.GenericBridge;
  assert.equal((await e.getBlock({ blockNumber: 0n })).hash, genesis);
  assert.equal(await e.getChainId(), b.L1ChainID);
  assert.equal(await m.getChainId(), manifest.ChainID);
  const controller = expected(legacyController);
  assert.equal(
    keccak256(
      await m.getCode({ address: legacyController, blockHash: metisBlock, requireCanonical: true }),
    ),
    controller,
  );
  const batch = legacyBatch(manifest, genesis, controller, underlying);
  const root = manifest.Migration.ApprovedMappings;
  const ethereum = await checkBatch(
    e,
    ethereumBlock,
    b.Registry.Account,
    l1Owner,
    batch,
    root,
    b.Registry.CodeHash,
  );
  const metis = await checkBatch(
    m,
    metisBlock,
    system.L2AssetMappingRegistry,
    b.RegistryOwner,
    batch,
    root,
    expected(system.L2AssetMappingRegistry),
  );
  console.log(
    stringifyProtocolJSON({ root, underlying, commitments: batch.commitments, ethereum, metis }),
  );
}
