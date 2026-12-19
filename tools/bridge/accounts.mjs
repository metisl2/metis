// Separate business and ProxyAdmin owners for the local bridge.
import { mnemonicToAccount } from "viem/accounts";

const mnemonic = "test test test test test test test test test test test junk";
export const businessOwner = mnemonicToAccount(mnemonic);
export const upgradeOwner = mnemonicToAccount(mnemonic, { addressIndex: 1 });
