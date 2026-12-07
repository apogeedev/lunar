// The packaged binary against the installed claude, codex and opencode, with a
// disposable HOME and profiles and an environment built from nothing, so no
// provider variable is inherited. `make integration` runs it under offline.sh;
// proxies also point at a closed port, so CLIs fail fast. It submits no model turn, starts no
// authorization and runs no upgrade.
//
// Claude Code reads the OS credential store, which a temporary HOME does not
// move on macOS: there it is only started for sign-in checks when
// LUNAR_ISOLATED_CREDENTIAL_STORE=1 attests to a disposable user or VM.
// Otherwise the run fails, after checking the other two.
import { accessSync, constants, mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { delimiter, isAbsolute, join } from "node:path";
import { processesNaming, reporter, startLunar, until } from "./harness.mjs";

const { check, finish } = reporter();
const work = mkdtempSync(join(tmpdir(), "lunar-real-"));
const [bin, home, data, tmp, codexHome] = ["bin", "home", "data", "tmp", "codex"].map((d) => {
  mkdirSync(join(work, d));
  return join(work, d);
});
writeFileSync(join(codexHome, "config.toml"), 'cli_auth_credentials_store = "file"\n');

const which = (name) => (process.env.PATH ?? "").split(delimiter).filter(isAbsolute).map((d) => join(d, name))
  .find((p) => { try { accessSync(p, constants.X_OK); return true; } catch { return false; } });
const isolated = process.platform === "linux" || process.env.LUNAR_ISOLATED_CREDENTIAL_STORE === "1";
const ids = ["claude", "codex", "opencode"];
const usable = [];
for (const id of ids) {
  const found = which(id);
  check(`preflight: ${id} is on PATH`, Boolean(found));
  if (!found) continue;
  if (id === "claude" && !isolated) {
    check("claude through the packaged binary", false, "not run: needs an isolated OS credential store (disposable user or VM, LUNAR_ISOLATED_CREDENTIAL_STORE=1)");
    continue;
  }
  symlinkSync(found, join(bin, id));
  usable.push(id);
}
const node = which("node");
if (node) symlinkSync(node, join(bin, "node")); // npm-installed CLIs start with `env node`

const dead = "http://127.0.0.1:9";
const env = {
  PATH: [bin, "/usr/bin", "/bin"].join(delimiter), HOME: home, TMPDIR: tmp, CI: "1", NO_COLOR: "1",
  CODEX_HOME: codexHome, CLAUDE_CONFIG_DIR: join(home, "claude"),
  XDG_CONFIG_HOME: join(home, ".config"), XDG_DATA_HOME: join(home, ".local/share"),
  XDG_CACHE_HOME: join(home, ".cache"), XDG_STATE_HOME: join(home, ".local/state"),
  HTTP_PROXY: dead, HTTPS_PROXY: dead, http_proxy: dead, https_proxy: dead,
  NO_PROXY: "127.0.0.1,localhost", no_proxy: "127.0.0.1,localhost",
};

let lunar;
try {
  lunar = await startLunar(data, env);
  const call = async (path, options = {}) => {
    const response = await fetch(`${lunar.url}${path}`, { ...options, signal: AbortSignal.timeout(90000) });
    return { status: response.status, body: await response.json().catch(() => null) };
  };
  const token = (await call("/api/session")).body.token;
  const session = (path, body) => call(path, {
    method: body ? "POST" : "GET",
    headers: { "X-Lunar-Session": token, "Content-Type": "application/json" },
    body: body && JSON.stringify(body),
  });

  console.log("\nDetection and sign-in state");
  const rows = Object.fromEntries((await call("/api/runtimes")).body.runtimes.map((r) => [r.id, r]));
  for (const id of usable) {
    const r = rows[id];
    check(`${id} is installed and supported`, r.install.state === "installed" && r.version.state === "supported",
      `${r.install.state}, ${r.version.state} ${r.version.value ?? ""} (floor ${r.version.floor})`);
  }
  for (const id of usable.filter((i) => i !== "opencode")) {
    check(`${id} reads signed out`, rows[id].auth.state === "signed_out", rows[id].auth.state);
  }

  if (usable.includes("codex")) {
    console.log("\nCodex");
    const models = await session("/api/onboarding/runtimes/codex/models");
    check("no account models without a sign-in", models.status === 409, `${models.status}`);
  }

  if (usable.includes("opencode")) {
    console.log("\nOpenCode");
    const signin = await session("/api/runtimes/opencode/signin");
    check("fresh profile is not signed in, free access aside", signin.status === 200 && signin.body.signedIn === false && signin.body.providers.length === 0,
      `${signin.status} ${JSON.stringify(signin.body?.providers ?? signin.body)}`);
    // Choosing a provider is as far as a flow goes without starting authorization.
    const start = await session("/api/onboarding/opencode/start", { action: "opencode.login" });
    check("a login flow starts", start.status === 201, `${start.status}`);
    const { flow, nonce } = start.body;
    let event;
    await until(async () => {
      const now = (await session(`/api/onboarding/flows/${flow}`)).body;
      event = now.event;
      return now.done || event.kind === "choice";
    }, 60000);
    check("it offers the installed CLI's providers", event.kind === "choice" && event.choices.some((c) => c.action === "openai"), `${event.kind} ${event.reason ?? ""}`);
    const cancel = await session(`/api/onboarding/flows/${flow}/cancel`, { nonce });
    check("it cancels", cancel.status === 204, `${cancel.status}`);
  }

  await lunar.stop();
  check("no child outlives Lunar", await until(() => processesNaming(work).length === 0), String(processesNaming(work)));
} catch (error) {
  check("harness", false, error.stack ?? String(error));
} finally {
  await lunar?.stop();
  for (const pid of processesNaming(work)) { try { process.kill(pid, "SIGKILL"); } catch { /* gone */ } }
  rmSync(work, { recursive: true, force: true });
}
finish();
