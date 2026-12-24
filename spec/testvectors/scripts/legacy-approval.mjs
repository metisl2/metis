// Independent complete-tree reference for three dedicated historical approvals.
import { concatHex, keccak256, stringToHex, toHex } from "viem";
import { emit } from "./reference.mjs";

const word = (n) => toHex(BigInt(n), { size: 32 });
const address = (n) => toHex(BigInt(n), { size: 20 });
const tag = (s) => keccak256(stringToHex("METIS_" + s + "_V1"));
const hash = (...parts) => keccak256(concatHex(parts));
const paired = (a, b) => hash(...[a, b].sort());
const deployment = {
  L1Network: word(1),
  L2Network: word(2),
  L1Registry: address(12),
  L1Hub: address(13),
  L1Dispatcher: address(17),
  L1Escrow: address(18),
};
const Domain = hash(
  tag("ASSET_DOMAIN"),
  ...Object.values(deployment).map(word),
  ...["2101", "2001", "2000", "2100"].map((end) => word("0x42" + "0".repeat(34) + end)),
  word("0x8028b52B2d58dc3034aca121E53Fc9c0F51c6657"),
);
const Registration = {
  L1Token: address(10),
  L2Asset: address(11),
  Generation: 1,
  Directions: 3,
  Decimals: 6,
  L1CodeHash: word(14),
  L2CodeHash: word(15),
};
const Funding = {
  LiabilityRoot: word(19),
  BackingBlockHash: word(20),
  SettlementEvidence: word(21),
  TotalLiability: 100,
  AttributableBacking: 100,
};
const ControllerCodeHash = word(22);
const approved = (Generation) =>
  hash(
    tag("LEGACY_MAPPING_APPROVAL"),
    Domain,
    word(4),
    ...Object.values({ ...Registration, Generation }).map(word),
    word("0x4200000000000000000000000000000000000010"),
    ControllerCodeHash,
    ...Object.values(Funding).map(word),
  );
const ThreeLeaves = [7, 1, 3].map(approved);
const [low, mid, high] = ThreeLeaves.slice().sort();
emit({
  ...deployment,
  METIS: address(23),
  Domain,
  Approval: { Registration, Funding },
  ControllerCodeHash,
  Root: approved(1),
  ThreeLeaves,
  ThreeLeafRoot: paired(high, paired(low, mid)),
});
