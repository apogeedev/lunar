// Shared by the onboarding and installed-CLI checks.
import { execFileSync, spawn } from "node:child_process";
import { existsSync, readdirSync } from "node:fs";
import { homedir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
export const binary = join(root, "bin", "lunar");

// Playwright's page.unroute() and context.unroute() do not wait for a handler
// that is still running: they let its request continue. When that handler then
// calls route.continue(), fulfill() or abort(), Playwright throws "Route is
// already handled!", which nothing awaits. That is no failure of the page or the
// check. Playwright gives the error no class or code, so its text has to do; any
// other rejection still ends the script.
process.on("unhandledRejection", (error) => {
  if (!String(error?.message).includes("Route is already handled")) throw error;
});

export function reporter() {
  let passed = 0;
  const failures = [];
  return {
    check(name, ok, detail = "") {
      if (ok) { passed++; console.log(`  ok   ${name}`); }
      else { failures.push(name); console.log(`  FAIL ${name}${detail ? ` — ${detail}` : ""}`); }
    },
    finish() {
      console.log(`\n${passed} checks passed, ${failures.length} failed`);
      if (failures.length) { console.log(failures.map((f) => `  - ${f}`).join("\n")); process.exitCode = 1; }
    },
  };
}

export function findChrome() {
  const candidates = [process.env.CHROME_PATH];
  for (const base of [join(homedir(), "Library/Caches/ms-playwright"), join(homedir(), ".cache/ms-playwright")]) {
    if (!existsSync(base)) continue;
    for (const dir of readdirSync(base).filter((d) => /^chromium-\d+$/.test(d)).sort().reverse()) {
      for (const sub of ["chrome-mac-arm64/Chromium.app/Contents/MacOS/Chromium", "chrome-mac/Chromium.app/Contents/MacOS/Chromium", "chrome-linux/chrome"]) candidates.push(join(base, dir, sub));
    }
  }
  candidates.push("/Applications/Google Chrome.app/Contents/MacOS/Google Chrome");
  const found = candidates.find((p) => p && existsSync(p));
  if (!found) throw new Error("no Chromium found; set CHROME_PATH");
  return found;
}

// Starts bin/lunar with exactly `env`: nothing is inherited from this process.
export async function startLunar(data, env, addr = "127.0.0.1:0", executable = binary) {
  if (!existsSync(executable)) throw new Error(`${executable} missing; run tools/build.sh`);
  const child = spawn(executable, ["-addr", addr, "-data", data], { env, stdio: ["ignore", "pipe", "pipe"] });
  let log = "";
  let out = "";
  child.stderr.on("data", (d) => { log += d; });
  const gone = new Promise((done) => child.once("exit", done));
  const url = await new Promise((ok, fail) => {
    const timer = setTimeout(() => { child.kill("SIGKILL"); fail(new Error("lunar did not start")); }, 15000);
    child.stdout.on("data", (d) => {
      out += d;
      const m = out.match(/Lunar Overview (http:\/\/127\.0\.0\.1:\d+)/);
      if (m) { clearTimeout(timer); ok(m[1]); }
    });
    child.once("exit", (code) => { clearTimeout(timer); fail(new Error(`lunar exited ${code}: ${log}`)); });
  });
  const stop = async () => {
    if (child.exitCode !== null || child.signalCode !== null) return;
    child.kill("SIGINT");
    const force = setTimeout(() => child.kill("SIGKILL"), 8000);
    await gone;
    clearTimeout(force);
  };
  const crash = async () => { child.kill("SIGKILL"); await gone; };
  return { url, stop, crash, output: () => out + log };
}

// Processes still running whose command line or environment names `marker`.
export function processesNaming(marker) {
  return execFileSync("ps", ["-axeww", "-o", "pid=,command="], { encoding: "utf8", maxBuffer: 64 << 20 })
    .split("\n").filter((line) => line.includes(marker) && !line.includes("ps -axeww"))
    .map((line) => Number.parseInt(line, 10)).filter((pid) => pid !== process.pid);
}

export async function until(test, ms = 10000) {
  const end = Date.now() + ms;
  while (!(await test())) {
    if (Date.now() > end) return false;
    await new Promise((r) => setTimeout(r, 100));
  }
  return true;
}

// Chooses the option of `value` in one of the launcher's menus, by its button.
export async function chooseOption(launcher, button, value) {
  await launcher.locator(button).click();
  await launcher.locator(`${button}-menu [role=option][data-value="${value}"]`).click();
}
