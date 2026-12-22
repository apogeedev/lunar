// The complete check of the Mac app: each journey of qa/desktop in turn, then,
// with --failures, the runs that must fail and clean up. See README.md.
//   node qa/desktop/all.mjs [--failures]
import { spawn } from "node:child_process";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { unsupported } from "./harness.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const args = process.argv.slice(2);
if (args.length > 1 || (args.length && args[0] !== "--failures")) {
  console.error("usage: node qa/desktop/all.mjs [--failures]");
  process.exit(2);
}
const obstacle = unsupported();
if (obstacle) {
  console.error(`qa/desktop: not run: ${obstacle}`);
  process.exit(2);
}

// [script, arguments, the exit status it must have, a line it must print]
const runs = [["run.mjs", [], 0], ["agent.mjs", [], 0], ["parity.mjs", [], 0], ["profiles.mjs", [], 0], ["transfers.mjs", [], 0], ["ssh.mjs", [], 0]];
if (args[0] === "--failures") {
  for (const fail of ["agent", "page"]) runs.push(["run.mjs", [`--fail=${fail}`], 1, `injected --fail=${fail}`]);
  for (const fail of ["hidden", "interrupt"]) runs.push(["agent.mjs", [`--fail=${fail}`], 1, `injected --fail=${fail}`]);
  for (const fail of ["timeout", "interrupt"]) {
    // Exit 1 and a clean end are also what a broken setup gives.
    runs.push(["profiles.mjs", [`--fail=${fail}`], 1, `injected --fail=${fail}, with two live agents and the window hidden`]);
  }
}

let child = null;
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) {
  // The journey cleans up after its own signal; this one waits for it.
  process.on(signal, () => { child?.kill(signal); process.exitCode = 1; runs.length = 0; });
}

const results = [];
while (runs.length) {
  const [script, rest, expected, proof] = runs.shift();
  const name = [script, ...rest].join(" ");
  console.log(`\n=== ${name}`);
  const began = Date.now();
  let output = "";
  child = spawn(process.execPath, [join(here, script), ...rest], { stdio: ["ignore", "pipe", "inherit"] });
  child.stdout.on("data", (data) => { output += data; process.stdout.write(data); });
  const code = await new Promise((ok) => child.once("close", (status, signal) => ok(status ?? signal)));
  child = null;
  // A run that is meant to fail must still have cleaned up after itself.
  const cleanup = output.slice(output.lastIndexOf("\nCleanup"));
  const clean = !/^ {2}FAIL /m.test(cleanup) && /no process of the run is left/.test(cleanup);
  const totals = output.match(/(\d+) checks passed, (\d+) failed/);
  const proven = !proof || output.split("\n").includes(proof);
  const checks = totals?.[2] === (proof ? "1" : "0");
  results.push({ name, ok: code === expected && clean && proven && checks, proven, code, expected, totals: totals ? `${totals[1]} passed, ${totals[2]} failed` : "no totals", seconds: Math.round((Date.now() - began) / 1000) });
}

console.log("\n=== qa/desktop");
for (const r of results) console.log(`  ${r.ok ? "ok  " : "FAIL"} ${r.name}: exit ${r.code} (wanted ${r.expected})${r.proven ? "" : ", not the failure asked for"}, ${r.totals}, ${r.seconds} s`);
if (results.some((r) => !r.ok) || process.exitCode) process.exitCode = 1;
