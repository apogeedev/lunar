import { spawn } from "node:child_process";
import { existsSync, mkdirSync, realpathSync } from "node:fs";
import { resolve } from "node:path";
import { performance } from "node:perf_hooks";
import { fileURLToPath } from "node:url";

// Every smoke script, in the order results are printed. A new script is added
// here by hand. `routine` says how `make smoke` runs it: "full", or "quick" for
// its opening journey only; without it, the script runs in `make smoke-full` or
// when SMOKE_EXTRA names it. `seconds` (and `quick`, with --quick) is about how
// long it takes beside another script. It only orders the start, longest first;
// a script without it starts last.
export const registry = [
  { name: "smoke", routine: "full", seconds: 8 },
  { name: "projects", seconds: 28 },
  { name: "refresh", seconds: 105 },
  { name: "collapse", seconds: 31 },
  { name: "overview", routine: "full", seconds: 34 },
  { name: "settings", seconds: 29 },
  { name: "folders", routine: "full", seconds: 3 },
  { name: "live", routine: "full", seconds: 21 },
  { name: "conversation", seconds: 68 },
  { name: "composer", routine: "quick", seconds: 151, quick: 8 },
  { name: "decisions", routine: "quick", seconds: 175, quick: 13 },
  { name: "onboarding", seconds: 33 },
  { name: "launcher", routine: "quick", seconds: 161, quick: 6 },
  { name: "teardown", routine: "full", seconds: 6 },
  { name: "history", seconds: 34 },
  { name: "resume", routine: "full", seconds: 25 },
  { name: "resume-actions", seconds: 15 },
  { name: "bug-report", seconds: 20 },
];

// The order in which the full run starts scripts. One missing here starts where
// its `seconds` puts it.
export const fullOrder = [
  "launcher", "decisions", "composer", "refresh", "conversation", "onboarding", "history", "overview", "collapse",
  "settings", "projects", "resume", "live", "resume-actions", "smoke", "teardown", "folders",
];

// How many scripts may run at once, and how many do unless SMOKE_JOBS says.
const jobLimits = { routine: { most: 2, usual: 2 }, full: { most: 4, usual: 2 } };

const here = fileURLToPath(new URL(".", import.meta.url));

export function smokeJobs(mode, value = process.env.SMOKE_JOBS) {
  const { most, usual } = jobLimits[mode];
  if (value === undefined) return usual;
  const allowed = Array.from({ length: most }, (_, i) => String(i + 1));
  if (!allowed.includes(value)) {
    throw new Error(`SMOKE_JOBS must be ${allowed.slice(0, -1).join(", ")} or ${most} for the ${mode} run (got ${JSON.stringify(value)})`);
  }
  return Number(value);
}

// The names in a SMOKE_EXTRA list such as "projects,refresh", each once.
export function parseExtra(value = "") {
  if (value === "") return [];
  const names = value.split(",");
  if (!names.every((name) => /^[a-z0-9]+(-[a-z0-9]+)*$/.test(name))) {
    throw new Error(`SMOKE_EXTRA must be script names without .mjs, separated by commas only (got ${JSON.stringify(value)})`);
  }
  const unknown = names.filter((name) => !registry.some((entry) => entry.name === name));
  if (unknown.length) {
    throw new Error(`SMOKE_EXTRA names no smoke script: ${unknown.join(", ")}. Known: ${registry.map((entry) => entry.name).join(", ")}`);
  }
  return [...new Set(names)];
}

// What to run, in registry order. Mode "full" is every script in full; "routine"
// is the routine ones, plus those in `extra`, which always run in full.
export function plan(mode, extra = "") {
  if (mode !== "routine" && mode !== "full") throw new Error(`unknown smoke mode ${JSON.stringify(mode)}`);
  if (mode === "full" && extra !== "") {
    throw new Error("SMOKE_EXTRA only adds to the routine run (make smoke); the full run already has every script");
  }
  const named = parseExtra(extra);
  return registry.flatMap(({ name, routine, seconds, quick }) => {
    if (mode === "full" || named.includes(name) || routine === "full") {
      return [{ script: `${name}.mjs`, args: [], variant: "full", seconds }];
    }
    if (routine === "quick") return [{ script: `${name}.mjs`, args: ["--quick"], variant: "quick", seconds: quick }];
    return [];
  });
}

// The order to start `selected` in, each entry once. It has no bearing on the
// order of the report, which is that of `selected`.
export function dispatchOrder(selected, mode) {
  const longestFirst = [...selected].sort((a, b) => (b.seconds ?? 0) - (a.seconds ?? 0));
  if (mode !== "full") return longestFirst;
  const rank = (entry) => fullOrder.indexOf(entry.script.replace(/\.mjs$/, ""));
  const order = selected.filter((entry) => rank(entry) >= 0).sort((a, b) => rank(a) - rank(b));
  for (const entry of longestFirst.filter((other) => rank(other) < 0)) {
    const at = order.findIndex((other) => (other.seconds ?? 0) < (entry.seconds ?? 0));
    order.splice(at < 0 ? order.length : at, 0, entry);
  }
  return order;
}

// Resolves once the script has ended and its output is complete. A process it
// left behind can hold the output open, so onFailure is called before that, as
// soon as the failure is seen.
function runScript({ script, args }, cwd, onFailure) {
  const started = performance.now();
  return new Promise((resolve) => {
    const output = [];
    const child = spawn(process.execPath, [script, ...args], { cwd, stdio: ["ignore", "pipe", "pipe"] });
    child.stdout.on("data", (chunk) => output.push(chunk));
    child.stderr.on("data", (chunk) => output.push(chunk));
    let error;
    child.on("error", (cause) => {
      error = cause;
      onFailure();
    });
    child.on("exit", (code) => { if (code !== 0) onFailure(); }); // null after a signal
    child.on("close", (code, signal) => resolve({
      duration: performance.now() - started,
      ok: !error && code === 0 && !signal,
      detail: error?.message ?? (signal ? `signal ${signal}` : `exit ${code}`),
      output: Buffer.concat(output).toString(),
    }));
  });
}

// Runs the selected scripts, each in its own process, at most `jobs` at once.
// After a failure no other script starts, and those running finish their cleanup.
export async function runScripts(selected, { mode = "full", jobs = smokeJobs(mode), cwd = here } = {}) {
  if (!selected.length) throw new Error("no smoke scripts selected");
  const started = performance.now();
  const queue = dispatchOrder(selected, mode);
  const results = new Map();
  let failed = false;
  async function worker() {
    while (!failed && queue.length) {
      const entry = queue.shift();
      results.set(entry, await runScript(entry, cwd, () => { failed = true; }));
    }
  }
  await Promise.all(Array.from({ length: Math.min(jobs, selected.length) }, worker));
  for (const entry of selected) {
    const result = results.get(entry);
    if (!result) continue;
    console.log(`[${result.ok ? "PASS" : "FAIL"}] ${entry.script} (${entry.variant}) ${(result.duration / 1000).toFixed(2)}s${result.ok ? "" : ` (${result.detail})`}`);
    if (result.output) process.stdout.write(result.output.endsWith("\n") ? result.output : `${result.output}\n`);
  }
  const quick = selected.filter((entry) => entry.variant === "quick").length;
  console.log(`[${failed ? "FAIL" : "PASS"}] smoke total ${((performance.now() - started) / 1000).toFixed(2)}s (${mode} mode, ${results.size}/${selected.length} scripts ran; selected ${selected.length - quick} full, ${quick} quick)`);
  return !failed;
}

// node run.mjs runs every script in full; --routine runs what make smoke does.
async function main(args) {
  const unknown = args.filter((arg) => arg !== "--routine");
  if (unknown.length) throw new Error(`unknown argument ${unknown.join(" ")}; only --routine is accepted`);
  const mode = args.length ? "routine" : "full";
  const selected = plan(mode, process.env.SMOKE_EXTRA);
  const jobs = smokeJobs(mode);
  // Some scripts write screenshots without creating the directory. They take a
  // relative one from this directory, where they run.
  if (process.env.SMOKE_SHOTS) mkdirSync(resolve(here, process.env.SMOKE_SHOTS), { recursive: true });
  return runScripts(selected, { mode, jobs });
}

// Real paths, so that reaching this file through a symlink still runs it. The
// argument need not be a file: it is "-" for a program read from stdin.
if (process.argv[1] && existsSync(process.argv[1]) && fileURLToPath(import.meta.url) === realpathSync(process.argv[1])) {
  try {
    if (!(await main(process.argv.slice(2)))) process.exitCode = 1;
  } catch (error) {
    console.error(error.message);
    process.exitCode = 1;
  }
}
