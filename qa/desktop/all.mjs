// Run packaged jobs from one mode in sequence. See README.md.
import { spawn } from "node:child_process";
import { dirname, join } from "node:path";
import { performance } from "node:perf_hooks";
import { fileURLToPath } from "node:url";
import { unsupported } from "./harness.mjs";
import { interactiveFlag, invalidArguments } from "./mode.mjs";
import { scenarios } from "./scenarios.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const args = process.argv.slice(2);
const foreground = args.includes(interactiveFlag);
const mode = foreground ? "interactive" : "hidden";
const failures = args.includes("--failures");
const target = args.find((arg) => arg.startsWith("--job="));
if (new Set(args).size !== args.length || args.some((arg) => ![interactiveFlag, "--failures", target].includes(arg))
    || (target && failures)) invalidArguments();
const runs = scenarios.filter((job) => job.mode === mode &&
  (target ? target === `--job=${job.name}` : !job.targeted && (failures || !job.proof)));
if (!runs.length) invalidArguments("no matching job in the selected mode");

const obstacle = unsupported();
if (obstacle) invalidArguments(obstacle);

function verify(output, proof, error, mode) {
  const lines = output.split(/\r?\n/);
  const begin = lines.indexOf("Cleanup");
  const totalLines = lines.filter((line) => /^\d+ checks passed, \d+ failed$/.test(line));
  const totals = totalLines.length === 1 ? totalLines[0].match(/^(\d+) checks passed, (\d+) failed$/) : null;
  const end = totals ? lines.indexOf(totals[0]) : -1;
  const cleanup = lines.slice(begin + 1, end);
  const passed = (name) => cleanup.filter((line) => line === `  ok   ${name}`).length === 1;
  const clean = begin >= 0 && lines.lastIndexOf("Cleanup") === begin && end > begin
    && passed("no process of the run is left")
    && (mode !== "hidden" || (passed("all hidden exits and workspace observation are verified") && passed("and no file")))
    && (!proof || (passed("no tmux server or socket of any board is left") && passed("and no file")));
  const markers = lines.filter((line) => line.startsWith("injected --fail="));
  const proven = !proof ? markers.length === 0 : (markers.length === 1 && markers[0] === proof && lines.indexOf(proof) < begin);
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
const start = performance.now();
while (runs.length) {
  const { script, option, proof, error } = runs.shift();
  const rest = option ? [option] : [];
  const name = [`${script}.mjs`, ...rest].join(" ");
  const expected = proof ? 1 : 0;
  console.log(`\n=== ${name}`);
  const began = performance.now();
  let output = "";
  child = spawn(process.execPath, [join(here, `${script}.mjs`), ...(foreground ? [interactiveFlag] : []), ...rest], { stdio: ["ignore", "pipe", "inherit"] });
  child.stdout.setEncoding("utf8");
  child.stdout.on("data", (data) => { output += data; process.stdout.write(data); });
  let spawnError;
  const code = await new Promise((ok) => {
    child.once("error", (error) => { spawnError = error.code ?? "spawn error"; });
    child.once("close", (status, signal) => ok(spawnError ?? status ?? signal));
  });
  child = null;
  const result = verify(output, proof, error, mode);
  const ok = code === expected && result.ok;
  results.push({ name, ...result, ok, code, expected, seconds: ((performance.now() - began) / 1000).toFixed(2) });
  if (!ok && mode === "hidden" && runs.length) {
    console.log(`  Skipping remaining hidden jobs: ${runs.map((job) => job.name).join(", ")}`);
    break;
  }
}

console.log(`\n=== qa/desktop (${mode}, ${((performance.now() - start) / 1000).toFixed(2)} s total)`);
for (const r of results) console.log(`  ${r.ok ? "ok  " : "FAIL"} ${r.name}: exit ${r.code} (wanted ${r.expected})${r.proven ? "" : ", not the failure asked for"}, ${r.totals}, ${r.seconds} s`);
if (process.exitCode || results.some((r) => !r.ok && r.code !== 2)) process.exitCode = 1;
else if (results.some((r) => r.code === 2)) process.exitCode = 2;
