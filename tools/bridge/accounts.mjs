import { isAddressEqual, parseEther } from "viem";
// Ethereum only. Metis Genesis uses its own keys and roles.
import { mnemonicToAccount } from "viem/accounts";

const mnemonic = "test test test test test test test test test test test junk";
export const deployer = mnemonicToAccount(mnemonic);
export const upgradeOwner = mnemonicToAccount(mnemonic, { addressIndex: 1 });
export const registrar = mnemonicToAccount(mnemonic, { addressIndex: 2 });
export const devnetOwner = mnemonicToAccount(mnemonic, { addressIndex: 3 });
export const prover = mnemonicToAccount(mnemonic, { addressIndex: 4 });

const deployerPrefundWei = parseEther("100");
export const localFundingWei = parseEther("1");

export function bridgeOwner(address) {
  if (isAddressEqual(address, deployer.address)) return deployer;
  if (isAddressEqual(address, devnetOwner.address)) return devnetOwner;
  throw Error("unknown local bridge owner " + address);
}

if (import.meta.main) {
  if (process.argv.length === 2) console.log(deployer.address);
  else if (process.argv[2] === "deployer-prefund")
    console.log(deployer.address + "=" + deployerPrefundWei);
  else if (process.argv[2] === "registrar-prefund")
    console.log(registrar.address + "=" + localFundingWei);
  else throw Error("unknown local funding request");
}
