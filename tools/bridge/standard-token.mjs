import { readFileSync } from "node:fs";
import {
  concatHex,
  encodeAbiParameters,
  encodeDeployData,
  getContractAddress,
  keccak256,
  stringToHex,
} from "viem";

export function standardTokenDeployment(l1Network, underlying, name, symbol, decimals) {
  const factory = "0x4e59b44847b379578588920cA78FbF26c0B4956C";
  const standard = JSON.parse(
    readFileSync(
      new URL("../../contracts/out/BridgedERC20.sol/BridgedERC20.json", import.meta.url),
    ),
  );
  const initCode = encodeDeployData({
    abi: standard.abi,
    bytecode: standard.bytecode.object,
    args: [underlying, name, symbol, decimals],
  });
  const salt = keccak256(
    encodeAbiParameters(
      [{ type: "bytes32" }, { type: "bytes32" }, { type: "address" }],
      [keccak256(stringToHex("METIS_BRIDGED_ERC20_CREATE2_V1")), l1Network, underlying],
    ),
  );
  const address = getContractAddress({
    from: factory,
    opcode: "CREATE2",
    salt,
    bytecode: initCode,
  });
  return {
    factory,
    salt,
    initCodeHash: keccak256(initCode),
    address,
    data: concatHex([salt, initCode]),
  };
}
