// Separate business and ProxyAdmin owners for the local bridge.
import { mnemonicToAccount } from "viem/accounts";

const mnemonic = "test test test test test test test test test test test junk";
export const businessOwner = mnemonicToAccount(mnemonic);
export const upgradeOwner = mnemonicToAccount(mnemonic, { addressIndex: 1 });
// The persistent network pins development proofs with the deployer (index 0)
// while the browser sends bridge controls. Index 2 registers checkpoints.
export const devnetOwner = mnemonicToAccount(mnemonic, { addressIndex: 3 });
