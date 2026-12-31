// Run a single package or an already compiled test command after "--".
// --require-subtest=NAME checks a literal result path without narrowing the Go filter.
import { spawn } from "node:child_process";
import { once } from "node:events";
import { createInterface } from "node:readline";
import { pathToFileURL } from "node:url";

function invocation(args, subtests) {
  const split = args.indexOf("--");
  const command = split < 0 ? [] : args.slice(split + 1);
  const selected = split < 0 ? args.slice(1) : args.slice(0, split);
  const flags = [];
  const names = [];
  const children = [...subtests];
  const prefix = "--require-subtest=";
  for (const arg of selected) {
    if (arg.startsWith(prefix)) children.push(arg.slice(prefix.length));
    else if (arg.startsWith("-")) flags.push(arg);
    else names.push(arg);
  }
  if (
    children.length &&
    (names.length !== 1 ||
      names[0].includes("/") ||
      children.some((s) => !/^[\w.-]+(?:\/[\w.-]+)*$/.test(s)))
  ) {
    throw new Error("Required subtests need one parent test and nonempty child names");
  }
  if (
    !names.length ||
    names.some((s) => !/^Test\w+(?:\/[\w-]+)?$/.test(s)) ||
    (split >= 0 && (!command.length || flags.length)) ||
    (names.length > 1 && names.some((s) => s.includes("/")))
  ) {
    throw new Error("Expected ./package [Go flags] TestName ... or TestName ... -- command ...");
  }
  // Go splits -run on slashes and matches each level separately.
  const filter =
    names.length === 1
      ? names[0]
          .split("/")
          .map((s) => "^" + s + "$")
          .join("/")
      : "^(" + names.join("|") + ")$";
  const goArgs = command.length
    ? [
        "tool",
        "test2json",
        "-p",
        command[0],
        ...command,
        "-test.v=test2json",
        "-test.count=1",
        "-test.run=" + filter,
      ]
    : ["test", "-json", "-count=1", ...flags, "-run", filter, args[0]];
  const required = new Set(names);
  for (const name of names) required.add(name.split("/")[0]);
  for (const child of children) required.add(names[0] + "/" + child);
  return { required, goArgs };
}

export async function runGoTests(
  args,
  { env, subtests = [], write = (s) => process.stdout.write(s) } = {},
) {
  const { required, goArgs } = invocation(args, subtests);
  const running = new Set();
  let pkg,
    failure,
    complete = false;
  const child = spawn("go", goArgs, { env, stdio: ["ignore", "pipe", "inherit"] });
  const lines = createInterface({ input: child.stdout });
  // Drain the process even after a failure so Go can finish cleanup and report
  // all failures. Each invocation must finish its own package and test events.
  lines.on("line", (line) => {
    try {
      const { Action, Package, Test, Output } = JSON.parse(line);
      if (Output) write(Output);
      if (Action === "build-output") return;
      if (Action === "start" && !pkg && Package) {
        pkg = Package;
        return;
      }
      if (!pkg || Package !== pkg || complete || Action === "start") {
        throw new Error("Invalid Go test event stream for " + args[0]);
      }
      if (Action === "skip" || Action === "fail") {
        throw new Error(`${pkg} ${Test ?? "package"}: ${Action}`);
      }
      if (Action === "run") {
        if (!Test || running.has(Test)) throw new Error("Invalid Go run event for " + Test);
        running.add(Test);
      }
      if (Action !== "pass") return;
      if (Test === undefined) {
        complete = true;
        return;
      }
      if (!running.delete(Test)) throw new Error("Go test passed without a run event: " + Test);
      required.delete(Test);
    } catch (err) {
      failure ??= err;
    }
  });
  const [code, signal] = await once(child, "close");
  if (failure) throw failure;
  if (code !== 0) throw new Error(`go ${goArgs[0]} exited with ${signal ?? code}`);
  if (!complete || required.size || running.size) {
    throw new Error(
      `Missing Go test results for ${pkg ?? args[0]}: ${[...required].join(", ") || "incomplete stream"}`,
    );
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    await runGoTests(process.argv.slice(2));
  } catch (err) {
    console.error(err.message);
    process.exitCode = 1;
  }
}
