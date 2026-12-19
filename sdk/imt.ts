import { bytesToHex, concatHex, keccak256, type Hash } from "viem";

import { StaticReader } from "./static-reader.ts";

const depth = 32;
export const tileFormatV1 = 1;
const tileHeight = 8;
const tileCapacity = 256n;
export type ReadTile = (level: number, index: bigint, count: bigint) => readonly Hash[];

/** Reconstructs a historical single-leaf proof from h=8 immutable tile prefixes. */
export function tileProof(count: bigint, index: bigint, emptyLeaf: Hash, read: ReadTile): Hash[] {
  return tileRangeProof(count, index, 1n, emptyLeaf, read);
}

/** Returns the ordered left and right boundary nodes consumed by EpochIMT.verifyRange. */
export function tileRangeProof(
  count: bigint,
  start: bigint,
  width: bigint,
  emptyLeaf: Hash,
  read: ReadTile,
): Hash[] {
  if (count > 1n << 32n || start < 0n || width <= 0n || start + width > count)
    throw new RangeError("invalid historical extent");
  const pair = (left: Hash, right: Hash) => keccak256(concatHex([left, right]));
  const empty = [emptyLeaf];
  for (let l = 0; l < depth; l++) empty.push(pair(empty[l], empty[l]));
  const cache = new Map<string, readonly Hash[]>();
  function subtree(level: number, i: bigint): Hash {
    const start = i << BigInt(level);
    if (start >= count) return empty[level];
    if (level % tileHeight === 0 && (i + 1n) << BigInt(level) <= count) {
      const tile = i / tileCapacity;
      const key = level + "/" + tile;
      let nodes = cache.get(key);
      if (!nodes) {
        nodes = read(level, tile, count);
        const extent = (count >> BigInt(level)) - tile * tileCapacity;
        const minWidth = Number(extent < tileCapacity ? extent : tileCapacity);
        if (nodes.length < minWidth || nodes.length > Number(tileCapacity))
          throw new Error("invalid tile width");
        cache.set(key, nodes);
      }
      return nodes[Number(i % tileCapacity)];
    }
    return pair(subtree(level - 1, i * 2n), subtree(level - 1, i * 2n + 1n));
  }
  const aux: Hash[] = [];
  let end = start + width;
  for (let level = 0; level < depth; level++) {
    if (start & 1n) aux.push(subtree(level, start - 1n));
    if (end & 1n) aux.push(subtree(level, end));
    start >>= 1n;
    end = (end + 1n) >> 1n;
  }
  return aux;
}

export function verifyProof(
  root: Hash,
  leaf: Hash,
  count: bigint,
  index: bigint,
  siblings: readonly Hash[],
): boolean {
  if (siblings.length !== depth || count > 1n << 32n || index < 0n || index >= count) return false;
  for (let l = 0; l < depth; l++) {
    const sibling = siblings[l];
    leaf = keccak256(
      concatHex(((index >> BigInt(l)) & 1n) === 0n ? [leaf, sibling] : [sibling, leaf]),
    );
  }
  return leaf === root;
}

export interface TileSpace {
  tileFormatVersion: number;
  tree: Hash;
  epoch: bigint;
}

export function tilePath(space: TileSpace, level: number, index: bigint, width: number): string {
  if (
    space.tileFormatVersion !== tileFormatV1 ||
    !/^0x[0-9a-f]{64}$/.test(space.tree) ||
    space.epoch < 0n ||
    space.epoch >= 1n << 64n ||
    !Number.isInteger(level) ||
    level < 0 ||
    level >= depth ||
    level % tileHeight !== 0 ||
    index < 0n ||
    index >= (1n << BigInt(depth - level)) / tileCapacity ||
    !Number.isInteger(width) ||
    width < 1 ||
    width > Number(tileCapacity)
  )
    throw new RangeError("invalid tile coordinate");
  const full = `v1/tiles/${space.tileFormatVersion}/${space.tree}/${space.epoch}/${level}/${index}`;
  return width === Number(tileCapacity) ? full : full + ".p/" + width;
}

/** Reads exact static objects and opens supplied leaves against the caller's historical root. */
export async function staticRangeProof(
  origin: URL,
  space: TileSpace,
  root: Hash,
  emptyLeaf: Hash,
  count: bigint,
  start: bigint,
  leaves: readonly Hash[],
  reader = new StaticReader(),
): Promise<Hash[]> {
  if (space.tileFormatVersion !== tileFormatV1) throw Error("unsupported tile format version");
  const width = BigInt(leaves.length);
  if (count > 1n << BigInt(depth) || start < 0n || !width || start + width > count)
    throw new RangeError("invalid historical extent");
  const tiles = new Map<string, readonly Hash[]>();
  async function load(level: number, i: bigint): Promise<void> {
    if (i << BigInt(level) >= count) return;
    if ((i + 1n) << BigInt(level) <= count) {
      const base = level - (level % tileHeight);
      const tile = (i << BigInt(level - base)) / tileCapacity;
      const key = base + "/" + tile;
      if (!tiles.has(key)) {
        const extent = (count >> BigInt(base)) - tile * tileCapacity;
        const n = Number(extent < tileCapacity ? extent : tileCapacity);
        const raw = await reader.read(origin, tilePath(space, base, tile, n), n * 32);
        if (raw.length !== n * 32) throw Error("invalid tile length");
        tiles.set(
          key,
          Array.from({ length: n }, (_, i) => bytesToHex(raw.subarray(i * 32, (i + 1) * 32))),
        );
      }
      return;
    }
    await load(level - 1, i * 2n);
    await load(level - 1, i * 2n + 1n);
  }
  let left = start,
    end = start + width;
  for (let level = 0; level < depth; level++) {
    if (left & 1n) await load(level, left - 1n);
    if (end & 1n) await load(level, end);
    left >>= 1n;
    end = (end + 1n) >> 1n;
  }
  const aux = tileRangeProof(count, start, width, emptyLeaf, (level, index) =>
    tiles.get(level + "/" + index)!,
  );
  let row = [...leaves],
    used = 0;
  left = start;
  for (let level = 0; level < depth; level++) {
    if (left & 1n) row.unshift(aux[used++]);
    if (row.length % 2) row.push(aux[used++]);
    const next: Hash[] = [];
    for (let i = 0; i < row.length; i += 2) next.push(keccak256(concatHex([row[i], row[i + 1]])));
    row = next;
    left >>= 1n;
  }
  if (row[0] !== root || used !== aux.length)
    throw new Error("range does not open authenticated root");
  return aux;
}
