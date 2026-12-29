import { runGoTests } from "../run-go-tests.mjs";

const probe = "github.com/ethereum/go-ethereum/candidateprobe";
await runGoTests([probe, ...process.argv.slice(2), "TestReaderInterval"], {
  subtests: ["match", "previous", "other", "copy", "short", "capacity"],
});
