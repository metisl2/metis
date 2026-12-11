// Use a packaged command or run the same command from a source checkout.
export function goCommand(binary, pkg, args) {
  return binary ? [binary, args] : ["go", ["run", pkg, ...args]];
}

export function checkpointRecoveryCommand(args) {
  return goCommand(process.env.METIS_DA_BIN, "./cmd/metis-da", [
    "settlement",
    "checkpoint",
    ...args,
  ]);
}
