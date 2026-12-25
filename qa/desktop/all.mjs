// The complete check of the Mac app: each journey of qa/desktop in turn, then,
// with --failures, the runs that must fail and clean up. See README.md.
//   node qa/desktop/all.mjs --interactive [--failures]
import { spawn } from "node:child_process";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { unsupported } from "./harness.mjs";
import { desktopInvocation, interactiveFlag } from "./mode.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const { option } = desktopInvocation(["--failures"]);
const obstacle = unsupported();
if (obstacle) {
  console.error(`qa/desktop: not run: ${obstacle}`);
  process.exit(2);
}

// [script, arguments, exit status, standalone marker, exact journey error]
const runs = [["run.mjs", [], 0], ["agent.mjs", [], 0], ["parity.mjs", [], 0], ["profiles.mjs", [], 0], ["transfers.mjs", [], 0], ["ssh.mjs", [], 0]];
if (option === "--failures") {
  const profiles = ", with two live agents and the window hidden";
  runs.push(
    ["run.mjs", ["--fail=agent"], 1, "injected --fail=agent", "waited 15000 ms for the agent to get the prompt"],
    ["run.mjs", ["--fail=page"], 1, "injected --fail=page", "the script did not finish in time"],
    ["agent.mjs", ["--fail=hidden"], 1, "injected --fail=hidden", "waited 15000 ms for delivery while hidden"],
    ["agent.mjs", ["--fail=interrupt"], 1, "injected --fail=interrupt", "interrupted by SIGINT"],
    ["profiles.mjs", ["--fail=timeout"], 1, `injected --fail=timeout${profiles}`, "waited 3000 ms for something that never comes (--fail=timeout)"],
    ["profiles.mjs", ["--fail=interrupt"], 1, `injected --fail=interrupt${profiles}`, "interrupted by SIGINT"],
  );
}

function verify(output, proof, error) {
  const lines = output.split(/\r?\n/);
  const begin = lines.indexOf("Cleanup");
  const totalLines = lines.filter((line) => /^\d+ checks passed, \d+ failed$/.test(line));
  const totals = totalLines.length === 1 ? totalLines[0].match(/^(\d+) checks passed, (\d+) failed$/) : null;
  const end = totals ? lines.indexOf(totals[0]) : -1;
  const cleanup = lines.slice(begin + 1, end);
  const passed = (name) => cleanup.filter((line) => line === `  ok   ${name}`).length === 1;
  const clean = begin >= 0 && lines.lastIndexOf("Cleanup") === begin && end > begin
    && passed("no process of the run is left")
    && (!proof || (passed("no tmux server or socket of any board is left") && passed("and no file")));
  const markers = lines.filter((line) => line.startsWith("injected --fail="));
  const proven = !proof || (markers.length === 1 && markers[0] === proof && lines.indexOf(proof) < begin);
  const failures = lines.filter((line) => line.startsWith("  FAIL "));
  const intended = `  FAIL the journey finishes — Error: ${error}`;
  const checks = proof
    ? totals?.[2] === "1" && failures.length === 1 && failures[0] === intended && lines.indexOf(intended) < begin
    : totals?.[2] === "0" && failures.length === 0;
  return { ok: clean && proven && checks, proven, totals: totals ? `${totals[1]} passed, ${totals[2]} failed` : "no totals" };
}

let child = null;
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) {
  // The journey cleans up after its own signal; this one waits for it.
  process.on(signal, () => { child?.kill(signal); process.exitCode = 1; runs.length = 0; });
}

const results = [];
while (runs.length) {
  const [script, rest, expected, proof, error] = runs.shift();
  const name = [script, ...rest].join(" ");
  console.log(`\n=== ${name}`);
  const began = Date.now();
  let output = "";
  child = spawn(process.execPath, [join(here, script), interactiveFlag, ...rest], { stdio: ["ignore", "pipe", "inherit"] });
  child.stdout.setEncoding("utf8");
  child.stdout.on("data", (data) => { output += data; process.stdout.write(data); });
  let spawnError;
  const code = await new Promise((ok) => {
    child.once("error", (error) => { spawnError = error.code ?? "spawn error"; });
    child.once("close", (status, signal) => ok(spawnError ?? status ?? signal));
  });
  child = null;
  const result = verify(output, proof, error);
  results.push({ name, ...result, ok: code === expected && result.ok, code, expected, seconds: Math.round((Date.now() - began) / 1000) });
}

console.log("\n=== qa/desktop");
for (const r of results) console.log(`  ${r.ok ? "ok  " : "FAIL"} ${r.name}: exit ${r.code} (wanted ${r.expected})${r.proven ? "" : ", not the failure asked for"}, ${r.totals}, ${r.seconds} s`);
if (results.some((r) => !r.ok) || process.exitCode) process.exitCode = 1;
