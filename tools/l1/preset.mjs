// A removed activation schedule must not silently select the genesis rules.
export function requireGenesisForks(config) {
  for (const key of ["fuluEpoch", "gloasEpoch", "hardfork"]) {
    if (Object.hasOwn(config, key)) throw Error("Unsupported fork setting " + key);
  }
}

// Trusted preset dimensions used by the source collectors and deployment tools.
export function beaconPreset(name = "mainnet") {
  switch (name) {
    case "mainnet":
      return { slotsPerEpoch: 32, epochsPerPeriod: 256, committeeSize: 512, historicalSlots: 8192 };
    case "minimal":
      return { slotsPerEpoch: 8, epochsPerPeriod: 8, committeeSize: 32, historicalSlots: 64 };
    default:
      throw Error("Unsupported Beacon preset: " + name);
  }
}

// A historical_summaries opening needs the state just after the target's window.
export function historicalBoundary(preset, checkpointSlot, targetSlot) {
  const window = BigInt(beaconPreset(preset).historicalSlots);
  const target = BigInt(targetSlot);
  return BigInt(checkpointSlot) - target > window ? (target / window + 1n) * window : null;
}
