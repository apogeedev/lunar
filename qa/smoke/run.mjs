import { spawn } from "node:child_process";
import { resolve } from "node:path";
import { performance } from "node:perf_hooks";
import { fileURLToPath } from "node:url";

// Preserve the script membership and order from the original Makefile target.
export const scripts = [
  "smoke.mjs", "projects.mjs", "refresh.mjs", "collapse.mjs",
  "overview.mjs", "settings.mjs", "folders.mjs", "live.mjs",
  "conversation.mjs", "composer.mjs", "decisions.mjs", "onboarding.mjs",
  "launcher.mjs", "teardown.mjs", "history.mjs", "resume.mjs",
  "resume-actions.mjs",
];

export function smokeJobs(value = process.env.SMOKE_JOBS ?? "2") {
  if (value !== "1" && value !== "2") {
    throw new Error(`SMOKE_JOBS must be 1 or 2 (got ${JSON.stringify(value)})`);
  }
  return Number(value);
}

function runScript(script, cwd) {
  const started = performance.now();
  return new Promise((resolve) => {
    const output = [];
    const child = spawn(process.execPath, [script], { cwd, stdio: ["ignore", "pipe", "pipe"] });
    child.stdout.on("data", (chunk) => output.push(chunk));
    child.stderr.on("data", (chunk) => output.push(chunk));
    let error;
    child.on("error", (cause) => { error = cause; });
    child.on("close", (code, signal) => resolve({
      script, duration: performance.now() - started,
      ok: !error && code === 0 && !signal,
      detail: error?.message ?? (signal ? `signal ${signal}` : `exit ${code}`),
      output: Buffer.concat(output).toString(),
    }));
  });
}

export async function runScripts(names = scripts, jobs = smokeJobs(), cwd = fileURLToPath(new URL(".", import.meta.url))) {
  const started = performance.now();
  const results = Array(names.length);
  let next = 0;
  let failed = false;
  async function worker() {
    while (!failed && next < names.length) {
      const index = next++;
      const result = await runScript(names[index], cwd);
      results[index] = result;
      if (!result.ok) failed = true;
    }
  }
  await Promise.all(Array.from({ length: Math.min(jobs, names.length) }, worker));
  for (const result of results) {
    if (!result) continue;
    console.log(`[${result.ok ? "PASS" : "FAIL"}] ${result.script} ${(result.duration / 1000).toFixed(2)}s${result.ok ? "" : ` (${result.detail})`}`);
    if (result.output) process.stdout.write(result.output.endsWith("\n") ? result.output : `${result.output}\n`);
  }
  console.log(`[${failed ? "FAIL" : "PASS"}] smoke total ${((performance.now() - started) / 1000).toFixed(2)}s (${results.filter(Boolean).length}/${names.length} scripts ran)`);
  return !failed;
}

if (process.argv[1] && fileURLToPath(import.meta.url) === resolve(process.argv[1])) {
  try {
    if (!(await runScripts())) process.exitCode = 1;
  } catch (error) {
    console.error(error.message);
    process.exitCode = 1;
  }
}
