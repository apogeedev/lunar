// Tests of the smoke runner: node --test qa/smoke/run.test.mjs. They copy
// run.mjs into a temporary directory beside stub scripts, so no browser, Lunar
// or build is involved.
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, readdirSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { dispatchOrder, fullOrder, parseExtra, plan, registry, runScripts, smokeJobs } from "./run.mjs";

const here = fileURLToPath(new URL(".", import.meta.url));
const everything = [
  "smoke", "projects", "refresh", "collapse", "overview", "settings", "folders", "live", "conversation", "composer",
  "decisions", "onboarding", "launcher", "teardown", "history", "resume", "resume-actions", "bug-report",
];
const routine = [
  "smoke", "overview", "folders", "live", "composer --quick", "decisions --quick", "launcher --quick", "teardown", "resume",
];

// What a full run starts, first to last. bug-report is not in fullOrder: its
// duration places it.
const started = [
  "launcher", "decisions", "composer", "refresh", "conversation", "onboarding", "history", "overview", "collapse",
  "settings", "projects", "resume", "live", "bug-report", "resume-actions", "smoke", "teardown", "folders",
];

const commands = (entries) => entries.map(({ script, args }) => [script.replace(/\.mjs$/, ""), ...args].join(" "));
const sorted = (list) => [...list].sort();

// A stub records its start and end in `events`, prints in two parts with a
// pause between, and then does what `stubs` says for its name. `added` entries
// join the start of the copied registry.
function fixture(t, stubs = {}, added = []) {
  const dir = mkdtempSync(join(tmpdir(), "lunar-run-test-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const head = "export const registry = [\n";
  const source = readFileSync(join(here, "run.mjs"), "utf8");
  assert.ok(source.includes(head));
  writeFileSync(join(dir, "run.mjs"), source.replace(head, () => head + added.map((entry) => `${JSON.stringify(entry)},\n`).join("")));
  for (const { name } of [...added, ...registry, { name: "helper" }]) {
    const { ms = 20, end = "" } = stubs[name] ?? {};
    writeFileSync(join(dir, `${name}.mjs`), `
      import { appendFileSync, rmSync, writeFileSync } from "node:fs";
      const log = (what) => appendFileSync("events", what + " " + ${JSON.stringify(name)} + "\\n");
      appendFileSync("commands", [${JSON.stringify(name)}, ...process.argv.slice(2)].join(" ") + "\\n");
      log("start");
      writeFileSync(${JSON.stringify(`${name}.tmp`)}, "");
      console.log(${JSON.stringify(`${name} out`)});
      await new Promise((r) => setTimeout(r, ${ms}));
      console.error(${JSON.stringify(`${name} err`)});
      rmSync(${JSON.stringify(`${name}.tmp`)});
      log("end");
      ${end}
    `);
  }
  const lines = (file) => (existsSync(join(dir, file)) ? readFileSync(join(dir, file), "utf8").trim().split("\n") : []);
  return {
    dir,
    ran: () => lines("commands"),
    events: () => lines("events"),
    leftovers: () => readdirSync(dir).filter((name) => name.endsWith(".tmp")),
    run: (args = [], env = {}, file = join(dir, "run.mjs")) => new Promise((resolve, reject) => {
      const clean = { ...process.env };
      for (const name of ["SMOKE_EXTRA", "SMOKE_JOBS", "SMOKE_SHOTS"]) delete clean[name];
      const child = spawn(process.execPath, [file, ...args], { env: { ...clean, ...env }, stdio: ["ignore", "pipe", "pipe"] });
      let out = "";
      let err = "";
      child.stdout.on("data", (chunk) => { out += chunk; });
      child.stderr.on("data", (chunk) => { err += chunk; });
      child.on("error", reject);
      child.on("close", (code) => resolve({ code, out, err }));
    }),
  };
}

// The most stubs running at once.
function most(events) {
  let now = 0;
  return Math.max(...events.map((event) => (now += event.startsWith("start") ? 1 : -1)));
}

test("the registry names every script once, and each file exists", () => {
  assert.deepEqual(registry.map((entry) => entry.name), everything);
  for (const { name, routine: how, seconds, quick } of registry) {
    assert.ok(existsSync(join(here, `${name}.mjs`)), name);
    assert.ok(seconds === undefined || seconds > 0, `${name} duration`);
    assert.equal(quick > 0, how === "quick", `${name} quick duration`);
  }
});

test("routine selection: nine scripts, three of them quick", () => {
  const selected = plan("routine");
  assert.deepEqual(commands(selected), routine);
  assert.deepEqual(selected.filter((entry) => entry.variant === "quick").map((entry) => entry.script), ["composer.mjs", "decisions.mjs", "launcher.mjs"]);
});

test("full selection: every script once, without arguments", () => {
  assert.deepEqual(commands(plan("full")), everything);
  assert.ok(plan("full").every((entry) => entry.variant === "full"));
});

test("SMOKE_EXTRA promotes quick scripts, adds others and drops repeats", () => {
  assert.deepEqual(commands(plan("routine", "composer")), routine.map((c) => (c === "composer --quick" ? "composer" : c)));
  assert.deepEqual(commands(plan("routine", "refresh,projects,refresh,smoke")), ["smoke", "projects", "refresh", ...routine.slice(1)]);
  assert.deepEqual(parseExtra("resume-actions,history,resume-actions"), ["resume-actions", "history"]);
  assert.deepEqual(parseExtra(""), []);
});

test("bad lists, modes, jobs and empty plans are refused", async () => {
  for (const bad of [",", "composer,", ",composer", "composer,,history", "composer, history", " ", "composer history", "composer.mjs", "../composer", "$(id)", "--quick", "Composer"]) {
    assert.throws(() => plan("routine", bad), /SMOKE_EXTRA must be/, bad);
  }
  assert.throws(() => plan("routine", "composer,nope,real"), /names no smoke script: nope, real\./);
  assert.throws(() => plan("full", "composer"), /only adds to the routine run/);
  assert.throws(() => plan("quick"), /unknown smoke mode/);
  await assert.rejects(runScripts([], { jobs: 1 }), /no smoke scripts selected/);
});

test("the routine run takes one or two jobs, the full run up to four", () => {
  for (const bad of ["0", "-1", "", "two", "1.0", "1.5", " 1", "2 ", "+2", "02", "1e0", "Infinity"]) {
    assert.throws(() => smokeJobs("routine", bad), /SMOKE_JOBS must be 1 or 2 for the routine run/, bad);
    assert.throws(() => smokeJobs("full", bad), /SMOKE_JOBS must be 1, 2, 3 or 4 for the full run/, bad);
  }
  for (const bad of ["3", "4"]) assert.throws(() => smokeJobs("routine", bad), /must be 1 or 2/, bad);
  for (const bad of ["5", "17"]) assert.throws(() => smokeJobs("full", bad), /must be 1, 2, 3 or 4/, bad);
  assert.deepEqual(["1", "2"].map((n) => smokeJobs("routine", n)), [1, 2]);
  assert.deepEqual(["1", "2", "3", "4"].map((n) => smokeJobs("full", n)), [1, 2, 3, 4]);
});

test("dispatch order: the full run's own, longest first otherwise, and the plan is left as it is", () => {
  const full = plan("full");
  assert.deepEqual(commands(dispatchOrder(full, "full")), started);
  assert.deepEqual(commands(full), everything);
  // Entries may be missing from fullOrder, but it names no other script, and none twice.
  assert.deepEqual(fullOrder.filter((name) => !everything.includes(name)), []);
  assert.equal(new Set(fullOrder).size, fullOrder.length);
  const selected = plan("routine", "composer,refresh");
  const order = dispatchOrder(selected, "routine");
  assert.deepEqual(sorted(commands(order)), sorted(commands(selected)));
  assert.deepEqual(commands(order).slice(0, 3), ["composer", "refresh", "overview"]);
  assert.ok(order.every((entry, i) => i === 0 || order[i - 1].seconds >= entry.seconds));
});

test("dispatch order places new entries by duration, and those without one last", () => {
  const entry = (name, seconds) => ({ script: `${name}.mjs`, args: [], variant: "full", seconds });
  const selected = [entry("unknown-b"), entry("longest", 900), entry("middling", 50), entry("unknown-a"), entry("same", 50), ...plan("full"), entry("brief", 1)];
  const at = started.indexOf("onboarding");
  assert.deepEqual(commands(dispatchOrder(selected, "full")), [
    "longest", ...started.slice(0, at), "middling", "same", ...started.slice(at), "brief", "unknown-b", "unknown-a",
  ]);
  assert.deepEqual(commands(dispatchOrder([entry("unknown"), entry("brief", 1)], "routine")), ["brief", "unknown"]);
});

test("refused input starts nothing and exits nonzero", async (t) => {
  const f = fixture(t);
  for (const [args, env] of [
    [["--routine"], { SMOKE_EXTRA: "nope" }],
    [["--routine"], { SMOKE_EXTRA: "composer,$(touch pwned)" }],
    [["--routine"], { SMOKE_JOBS: "3" }],
    [["--routine"], { SMOKE_JOBS: "4", SMOKE_EXTRA: "composer" }],
    [[], { SMOKE_JOBS: "5" }],
    [[], { SMOKE_JOBS: "0" }],
    [[], { SMOKE_EXTRA: "composer" }],
    [["--quick"], {}],
  ]) {
    const { code, err } = await f.run(args, env);
    assert.equal(code, 1, JSON.stringify([args, env]));
    assert.notEqual(err, "");
  }
  assert.deepEqual(f.ran(), []);
  assert.ok(!existsSync(join(f.dir, "pwned")));
});

test("--routine runs the routine commands two at a time and reports in order", async (t) => {
  const f = fixture(t, { smoke: { ms: 400 }, overview: { ms: 200 }, live: { ms: 100 } });
  const { code, out } = await f.run(["--routine"], { SMOKE_SHOTS: "new/shots" });
  assert.equal(code, 0, out);
  assert.deepEqual(sorted(f.ran()), sorted(routine));
  assert.equal(most(f.events()), 2);
  assert.ok(existsSync(join(f.dir, "new/shots")), "the screenshot directory is made");
  // Each result line is followed by the output of that script alone.
  const expected = routine.flatMap((command) => {
    const [name, quick] = command.split(" ");
    return [`[PASS] ${name}.mjs (${quick ? "quick" : "full"}) Ns`, `${name} out`, `${name} err`];
  });
  const lines = out.trim().split("\n").map((line) => line.replace(/\d+\.\d\ds/, "Ns"));
  assert.deepEqual(lines, [...expected, "[PASS] smoke total Ns (routine mode, 9/9 scripts ran; selected 6 full, 3 quick)"]);
});

const starts = (f) => f.events().filter((event) => event.startsWith("start")).map((event) => event.slice(6));
const reported = (out) => [...out.matchAll(/^\[\w+\] ([\w-]+)\.mjs /gm)].map((match) => match[1]);

test("with SMOKE_JOBS=1 the full run starts scripts in dispatch order, one at a time", async (t) => {
  const f = fixture(t);
  const { code, out } = await f.run([], { SMOKE_JOBS: "1" });
  assert.equal(code, 0, out);
  assert.deepEqual(f.ran(), started);
  assert.equal(most(f.events()), 1);
  assert.deepEqual(reported(out), everything);
  assert.ok(out.includes(`(full mode, ${everything.length}/${everything.length} scripts ran; selected ${everything.length} full, 0 quick)`), out);
});

for (const jobs of [undefined, 2, 3, 4]) {
  test(`the full run with SMOKE_JOBS ${jobs ?? "unset"} runs everything once and reports in registry order`, async (t) => {
    // The first to start ends last, and the others end out of order.
    const f = fixture(t, { launcher: { ms: 1500 }, decisions: { ms: 400 }, composer: { ms: 300 }, refresh: { ms: 350 }, conversation: { ms: 200 } });
    const { code, out } = await f.run([], jobs ? { SMOKE_JOBS: String(jobs) } : {});
    assert.equal(code, 0, out);
    assert.deepEqual(sorted(f.ran()), sorted(everything));
    assert.equal(most(f.events()), jobs ?? 2);
    // Those started together log in any order.
    assert.deepEqual(sorted(starts(f).slice(0, jobs ?? 2)), sorted(started.slice(0, jobs ?? 2)));
    const lines = out.trim().split("\n").map((line) => line.replace(/\d+\.\d\ds/, "Ns"));
    assert.deepEqual(lines.slice(0, -1), everything.flatMap((name) => [`[PASS] ${name}.mjs (full) Ns`, `${name} out`, `${name} err`]));
  });
}

test("new registry entries join the full run once; other files in the directory do not", async (t) => {
  const f = fixture(t, {}, [{ name: "new-untimed" }, { name: "new-long", seconds: 900 }]);
  const { code, out } = await f.run([], { SMOKE_JOBS: "1" });
  assert.equal(code, 0, out);
  assert.deepEqual(f.ran(), ["new-long", ...started, "new-untimed"]);
  assert.deepEqual(reported(out), ["new-untimed", "new-long", ...everything]);
  assert.ok(existsSync(join(f.dir, "helper.mjs")));
});

for (const jobs of [1, 2, 3, 4]) {
  test(`with ${jobs} at once, a failure in the full run starts nothing else and the others finish`, async (t) => {
    const [bad, ...others] = started.slice(0, jobs);
    const f = fixture(t, { [bad]: { ms: 100, end: "process.exit(7);" }, ...Object.fromEntries(others.map((name) => [name, { ms: 1500 }])) });
    const { code, out } = await f.run([], { SMOKE_JOBS: String(jobs) });
    assert.equal(code, 1, out);
    assert.deepEqual(sorted(f.ran()), sorted([bad, ...others]));
    assert.deepEqual(sorted(f.events().filter((event) => event.startsWith("end"))), sorted([bad, ...others].map((name) => `end ${name}`)));
    assert.deepEqual(f.leftovers(), []);
    assert.deepEqual(reported(out), everything.filter((name) => [bad, ...others].includes(name)));
    assert.match(out, new RegExp(`\\[FAIL\\] ${bad}\\.mjs \\(full\\) [\\d.]+s \\(exit 7\\)`));
    assert.match(out, new RegExp(`\\[FAIL\\] smoke total .*${jobs}/${everything.length} scripts ran`));
  });
}

test("SMOKE_EXTRA reaches the children as complete scripts", async (t) => {
  const f = fixture(t);
  const { code, out } = await f.run(["--routine"], { SMOKE_EXTRA: "composer,projects,composer" });
  assert.equal(code, 0, out);
  assert.deepEqual(sorted(f.ran()), sorted(["composer", "projects", ...routine.filter((c) => c !== "composer --quick")]));
});

test("run through a symlink, the runner still runs", async (t) => {
  const f = fixture(t);
  const link = join(f.dir, "link.mjs");
  symlinkSync(join(f.dir, "run.mjs"), link);
  assert.equal((await f.run(["--routine"], {}, link)).code, 0);
  assert.equal(f.ran().length, 9);
});

test("imported by a program read from stdin, the runner runs nothing", (t) => {
  const f = fixture(t);
  const { status, stdout, stderr } = spawnSync(process.execPath, ["--input-type=module", "-"], {
    cwd: f.dir,
    input: 'import { plan } from "./run.mjs"; console.log(plan("routine").length);',
    encoding: "utf8",
  });
  assert.equal(status, 0, stderr);
  assert.equal(stdout, "9\n");
  assert.deepEqual(f.ran(), []);
});

for (const [how, end, detail] of [
  ["a nonzero exit", "process.exit(7);", "exit 7"],
  ["a signal", 'process.kill(process.pid, "SIGKILL"); await new Promise((r) => setTimeout(r, 10000));', "signal SIGKILL"],
]) {
  test(`${how} fails the run, starts nothing else and lets the other script finish`, async (t) => {
    // The first two to start: one fails at once, the other is still at work.
    const [bad, slow] = [...plan("routine")].sort((a, b) => b.seconds - a.seconds).map((entry) => entry.script.replace(/\.mjs$/, ""));
    const f = fixture(t, { [bad]: { ms: 100, end }, [slow]: { ms: 1500 } });
    const { code, out } = await f.run(["--routine"]);
    assert.equal(code, 1, out);
    assert.deepEqual(sorted(f.ran().map((c) => c.split(" ")[0])), sorted([bad, slow]));
    assert.equal(f.events().at(-1), `end ${slow}`, "the runner waited for the other script");
    assert.deepEqual(f.leftovers(), []);
    assert.match(out, new RegExp(`\\[FAIL\\] ${bad}\\.mjs \\(\\w+\\) [\\d.]+s \\(${detail}\\)`));
    assert.match(out, new RegExp(`\\[PASS\\] ${slow}\\.mjs`));
    assert.match(out, /\[FAIL\] smoke total .*2\/9 scripts ran/);
  });
}

test("a failed script whose output is still held open stops the queue at once", async (t) => {
  // The failed script leaves a process with its stdout, so its output ends only
  // after the other script has, when the freed worker would start a third.
  const [bad, other] = [...plan("routine")].sort((a, b) => b.seconds - a.seconds).map((entry) => entry.script.replace(/\.mjs$/, ""));
  const holder = 'setTimeout(() => console.log("late output"), 2500)';
  const end = `
    const { spawn } = await import("node:child_process");
    spawn(process.execPath, ["-e", ${JSON.stringify(holder)}], { stdio: ["ignore", "inherit", "ignore"] });
    process.exit(7);`;
  const f = fixture(t, { [bad]: { end }, [other]: { ms: 800 } });
  const { code, out } = await f.run(["--routine"]);
  assert.equal(code, 1, out);
  assert.deepEqual(sorted(f.ran().map((c) => c.split(" ")[0])), sorted([bad, other]));
  assert.equal(f.events().at(-1), `end ${other}`, "the other script finished");
  assert.deepEqual(f.leftovers(), []);
  assert.match(out, new RegExp(`\\[FAIL\\] ${bad}\\.mjs .*\\(exit 7\\)\\n${bad} out\\n${bad} err\\nlate output\\n`));
  assert.match(out, new RegExp(`\\[PASS\\] ${other}\\.mjs`));
  assert.match(out, /\[FAIL\] smoke total .*2\/9 scripts ran/);
});

test("a script that cannot be spawned fails the run", async (t) => {
  t.mock.method(console, "log", () => {});
  const ok = await runScripts(plan("routine"), { mode: "routine", jobs: 1, cwd: join(here, "no-such-directory") });
  assert.equal(ok, false);
  assert.match(console.log.mock.calls[0].arguments[0], /^\[FAIL\] .*ENOENT/);
});
