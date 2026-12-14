// Tests of the smoke runner: node --test qa/smoke/run.test.mjs. They copy
// run.mjs into a temporary directory beside stub scripts, so no browser, Lunar
// or build is involved.
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { copyFileSync, existsSync, mkdtempSync, readFileSync, readdirSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { parseExtra, plan, registry, runScripts, smokeJobs } from "./run.mjs";

const here = fileURLToPath(new URL(".", import.meta.url));
const everything = [
  "smoke", "projects", "refresh", "collapse", "overview", "settings", "folders", "live", "conversation", "composer",
  "decisions", "onboarding", "launcher", "teardown", "history", "resume", "resume-actions", "bug-report",
];
const routine = [
  "smoke", "overview", "folders", "live", "composer --quick", "decisions --quick", "launcher --quick", "teardown", "resume",
];

const commands = (entries) => entries.map(({ script, args }) => [script.replace(/\.mjs$/, ""), ...args].join(" "));
const sorted = (list) => [...list].sort();

// A stub records its start and end in `events`, prints in two parts with a
// pause between, and then does what `stubs` says for its name.
function fixture(t, stubs = {}) {
  const dir = mkdtempSync(join(tmpdir(), "lunar-run-test-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  copyFileSync(join(here, "run.mjs"), join(dir, "run.mjs"));
  for (const { name } of registry) {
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
    assert.ok(seconds > 0, `${name} has no duration`);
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
  for (const bad of ["0", "3", "", "two", "1.0", " 1"]) assert.throws(() => smokeJobs(bad), /SMOKE_JOBS must be 1 or 2/, bad);
  assert.deepEqual([smokeJobs("1"), smokeJobs("2")], [1, 2]);
  await assert.rejects(runScripts([], { jobs: 1 }), /no smoke scripts selected/);
});

test("refused input starts nothing and exits nonzero", async (t) => {
  const f = fixture(t);
  for (const [args, env] of [
    [["--routine"], { SMOKE_EXTRA: "nope" }],
    [["--routine"], { SMOKE_EXTRA: "composer,$(touch pwned)" }],
    [["--routine"], { SMOKE_JOBS: "3" }],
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

test("without arguments every script runs once in full, serially with SMOKE_JOBS=1", async (t) => {
  const f = fixture(t);
  const { code, out } = await f.run([], { SMOKE_JOBS: "1" });
  assert.equal(code, 0, out);
  assert.deepEqual(sorted(f.ran()), sorted(everything));
  assert.equal(most(f.events()), 1);
  assert.ok(out.includes(`(full mode, ${everything.length}/${everything.length} scripts ran; selected ${everything.length} full, 0 quick)`), out);
});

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
