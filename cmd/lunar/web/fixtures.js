// Fixture runtime snapshots, selected with ?runtimes=<name>. They let Settings
// be developed and tested without any CLI installed. The source records every
// action in window.__runtimeCalls, and window.__runtimes.set(name) swaps the
// snapshot the next check sees.

const FLOORS = { claude: "2.1.337", codex: "0.174.0", opencode: "2.5.1" };
const NAMES = { claude: "Claude Code", codex: "Codex", opencode: "OpenCode" };

const models = (provider, count, prefix = "model") => ({
  provider,
  models: Array.from({ length: count }, (_, i) => `${prefix}-${String(i + 1).padStart(2, "0")}`),
});

function row(id, { install = "installed", version = "supported", auth = "signed_in", groups, modelState } = {}) {
  return {
    id,
    name: NAMES[id],
    executable: id,
    install: { state: install },
    version: { state: install === "installed" ? version : "unavailable", value: install === "installed" ? FLOORS[id] : undefined, floor: FLOORS[id] },
    auth: { state: install === "installed" ? auth : "unknown" },
    models: { state: modelState ?? (groups ? "listed" : "not_probed"), groups },
  };
}

const snapshot = (claude, codex, opencode) => ({ runtimes: [row("claude", claude), row("codex", codex), row("opencode", opencode)] });
const openCodeModels = (count) => ({
  provider: "Example",
  models: Array.from({ length: count }, (_, i) => ({ key: `example/model-${i + 1}`, name: `Model ${i + 1}` })),
});

const ready = (groups = [models("", 3, "claude")]) => ({ groups });
const missing = { install: "missing" };

export const FIXTURES = {
  allReady: () => snapshot(ready(), ready([models("", 2, "gpt")]), ready([models("", 4, "glm")])),
  summaryModels4: () => snapshot(ready(), ready(), ready([openCodeModels(4)])),
  summaryModels11: () => snapshot(ready(), ready(), ready([openCodeModels(11)])),
  summaryModels12: () => snapshot(ready(), ready(), ready([openCodeModels(12)])),
  newerClaude: () => {
    const value = FIXTURES.allReady();
    value.runtimes[0].version.value = "2.9.2";
    return value;
  },
  noneInstalled: () => snapshot(missing, missing, missing),
  zeroLoggedIn: () => snapshot({ auth: "signed_out" }, { auth: "signed_out" }, missing),
  allOutdated: () => snapshot({ version: "outdated" }, { version: "outdated" }, missing),
  checkFailed: () => snapshot({ auth: "failed" }, { auth: "timeout" }, missing),
  oneHealthyOneUnhealthy: () => snapshot(ready(), { auth: "signed_out" }, missing),
  twoUnhealthy: () => snapshot(ready(), { auth: "signed_out" }, { version: "outdated" }),
  missingOptional: () => snapshot(ready(), missing, missing),
  modelTimeout: () => snapshot({ modelState: "timeout" }, ready([models("", 2, "gpt")]), missing),
  models9: () => snapshot(ready([models("", 9)]), missing, missing),
  models10: () => snapshot(ready([models("", 10)]), missing, missing),
  models10NewerClaude: () => { const s = FIXTURES.models10(); s.runtimes[0].version.value = `${s.runtimes[0].version.value}.1`; return s; },
  models10CodexSignedOut: () => snapshot(ready([models("", 10)]), { auth: "signed_out" }, missing),
  models150CodexSignedOut: () => snapshot(ready([models("", 150)]), { auth: "signed_out" }, missing),
  models12: () => snapshot(ready([models("", 12)]), missing, missing),
  multiProvider: () => snapshot(ready(), missing, ready([models("OpenRouter", 6, "or"), models("Anthropic", 5, "an")])),
  checking: () => null,
};

export function fixtureSource(name) {
  let current = name;
  const calls = (window.__runtimeCalls = []);
  let actionGate = null;
  const record = (kind) => (id) => { calls.push({ kind, id }); return actionGate ?? Promise.resolve(); };
  let gate = null;
  window.__runtimes = {
    set: (next) => { current = next; },
    // hold() makes the next loads wait until release(), like slow probes.
    hold: () => { gate = new Promise((resolve, reject) => { window.__runtimes.release = () => { gate = null; resolve(); }; window.__runtimes.failHeld = () => { gate = null; reject(new Error("held load failed")); }; }); },
    // pass() lets later loads through while loads already held stay pending.
    pass: () => { gate = null; },
    // holdActions() makes later actions wait until releaseActions().
    holdActions: () => { actionGate = new Promise((resolve, reject) => { window.__runtimes.releaseActions = () => { actionGate = null; resolve(); }; window.__runtimes.failActions = () => { actionGate = null; reject(new Error("held action failed")); }; }); },
  };
  // ?hold starts with the first load held, like slow initial probes.
  if (new URLSearchParams(location.search).has("hold")) window.__runtimes.hold();
  return {
    async load({ refresh = false } = {}) {
      (window.__runtimeLoads ??= []).push({ refresh });
      if (gate) await gate;
      const make = FIXTURES[current];
      if (!make) return Promise.reject(new Error(`unknown fixture ${current}`));
      const value = make();
      // "checking" never settles, standing in for slow bounded probes.
      return value ? Promise.resolve(value) : new Promise(() => {});
    },
    actions: {
      update: record("update"),
      login: record("login"),
      cancelLogin: record("cancelLogin"),
      retryModels: record("retryModels"),
    },
  };
}
