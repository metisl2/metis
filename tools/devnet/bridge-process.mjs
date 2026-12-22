// Background workers run in their own process groups so shutdown also stops active proof jobs.
import { spawn, spawnSync } from "node:child_process";
import { closeSync, existsSync, openSync, readFileSync, unlinkSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
const [action, work, name, ...command] = process.argv.slice(2);
const file = join(work, name + ".process.json");
const tracked = existsSync(file) && JSON.parse(readFileSync(file));
const alive = () => {
  if (!tracked) return false;
  const ps = spawnSync("ps", ["-ww", "-p", String(tracked.pid), "-o", "command="], {
    encoding: "utf8",
  });
  return ps.status === 0 && ps.stdout.trim() === tracked.command;
};
if (action === "status") console.log(alive() ? "running" : "stopped");
else if (action === "start" && !alive()) {
  const log = openSync(join(work, name + ".log"), "a", 0o600);
  // A PATH shim can exec a different Node command after ps captures it.
  // Start the runtime directly so shutdown can still identify the gateway.
  const executable = command[0] === "node" ? process.execPath : command[0];
  const p = spawn(executable, command.slice(1), { detached: true, stdio: ["ignore", log, log] });
  closeSync(log);
  await new Promise((ok, no) => {
    p.once("spawn", ok);
    p.once("error", no);
  });
  p.unref();
  const ps = spawnSync("ps", ["-ww", "-p", String(p.pid), "-o", "command="], { encoding: "utf8" });
  if (ps.status !== 0) throw Error("worker exited during startup: " + name);
  writeFileSync(file, JSON.stringify({ pid: p.pid, command: ps.stdout.trim() }));
} else if (action === "stop" && tracked) {
  if (alive()) {
    process.kill(-tracked.pid, "SIGTERM");
    const end = Date.now() + 20_000;
    while (alive() && Date.now() < end) await delay(100);
    if (alive()) throw Error("worker did not stop: " + name);
  }
  unlinkSync(file);
}
