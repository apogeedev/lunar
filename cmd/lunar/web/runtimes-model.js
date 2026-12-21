// Pure view model for Settings > Runtimes. No DOM, so it is unit tested in node.
//
// A snapshot is the /api/runtimes contract: { runtimes: [{ id, name, install,
// version, auth, models }] }. auth.state is "signed_in", "signed_out",
// "failed", "timeout" or "unknown". The live adapter and the fixtures give
// models as { state: "listed" | "timeout", groups: [{ id?, provider, models }] }.

export const INSTALL_LINKS = {
  claude: "https://docs.claude.com/en/docs/claude-code/setup",
  codex: "https://github.com/openai/codex#installing-and-running-codex-cli",
  opencode: "https://opencode.ai/docs/#install",
};

export const MODEL_PILL_LIMIT = 9;

// Row states, in the words shown to people.
const STATUS = {
  missing: "Not installed",
  outdated: "Update required",
  version_unknown: "Couldn’t read version",
  signed_out: "Signed out",
  auth_failed: "Sign-in check failed",
  auth_timeout: "Sign-in check timed out",
  auth_unknown: "Couldn’t check sign-in",
  ready: "Ready",
};

export function describeRow(row) {
  const installed = row.install?.state === "installed";
  const version = row.version?.value ? `v${row.version.value}` : "";
  let state;
  if (!installed) state = "missing";
  else if (row.version?.state === "outdated") state = "outdated";
  else if (row.version?.state !== "supported") state = "version_unknown";
  else if (row.auth?.state === "signed_in") state = "ready";
  else if (row.auth?.state === "signed_out") state = "signed_out";
  else if (row.auth?.state === "failed") state = "auth_failed";
  else if (row.auth?.state === "timeout") state = "auth_timeout";
  else state = "auth_unknown";

  const modelsTimedOut = state === "ready" && row.models?.state === "timeout";
  let action = null;
  if (state === "missing") action = { kind: "install", label: "Install", href: INSTALL_LINKS[row.id] };
  else if (state === "outdated") action = { kind: "update", label: "Update" };
  else if (state === "signed_out") action = { kind: "login", label: "Sign in" };
  else if (state === "ready") action = modelsTimedOut ? { kind: "retryModels", label: "Retry" } : null;
  else action = { kind: "check", label: "Check again" };

  return {
    id: row.id,
    name: row.name,
    version,
    state,
    status: STATUS[state],
    note: modelsTimedOut ? "Model list timed out." : "",
    action,
    installed,
    configured: state === "ready",
    // An uninstalled optional CLI never needs attention.
    attention: installed && state !== "ready",
    pills: state === "ready" ? modelPills(row.models) : null,
  };
}

export function launchRuntime(row) {
  const { id, name, configured, status, action } = describeRow(row);
  return { id, name, ready: configured, status,
    guidance: !configured && action ? `Open Settings → Runtimes to ${action.label.toLowerCase()}.` : "" };
}

// Distinct models of the whole row, in stable display order, grouped by
// provider. Returns { total, visible: groups, hidden: groups } where the first
// nine models are visible and the rest are hidden behind "+N more".
export function modelPills(models) {
  const seen = new Set();
  const groups = [];
  for (const group of models?.groups ?? []) {
    const provider = group.provider ?? "";
    const id = group.id ?? provider; // labels may repeat across providers
    const names = [];
    // A model is a name, or { key, name } when its identity differs from its
    // label; only identical identities collapse, never identical labels.
    for (const model of group.models ?? []) {
      const item = typeof model === "string" ? { key: model, name: model } : { key: model.key ?? model.name, name: model.name ?? model.key };
      const key = `${id}\0${item.key}`;
      if (seen.has(key)) continue;
      seen.add(key);
      names.push(item);
    }
    if (!names.length) continue;
    const existing = groups.find((g) => g.id === id);
    if (existing) existing.models.push(...names);
    else groups.push({ id, provider, models: names });
  }
  const total = seen.size;
  const split = (from, to) => {
    const out = [];
    let index = 0;
    for (const group of groups) {
      const picked = [];
      for (const item of group.models) {
        if (index >= from && index < to) picked.push({ name: item.name, key: item.key, index });
        index++;
      }
      if (picked.length) out.push({ id: group.id, provider: group.provider, models: picked });
    }
    return out;
  };
  const limit = total >= MODEL_PILL_LIMIT + 1 ? MODEL_PILL_LIMIT : total;
  return { total, visible: split(0, limit), hidden: split(limit, total) };
}

// The overall situation the Overview reacts to.
//   checking | check_failed | none_installed | none_ready | attention | ready
export function classify(snapshot) {
  if (!snapshot) return { state: "checking", rows: [], affected: [], key: "checking" };
  const rows = snapshot.runtimes.map(describeRow);
  const affected = rows.filter((r) => r.attention);
  let state;
  if (!rows.some((r) => r.installed)) state = "none_installed";
  else if (!rows.some((r) => r.configured)) state = "none_ready";
  else state = affected.length ? "attention" : "ready";
  const key = `${state}|${affected.map((r) => `${r.id}:${r.state}`).join(",")}`;
  return { state, rows, affected, key };
}

export function introText(summary) {
  const { state, rows } = summary;
  if (state === "checking") return "Checking runtimes…";
  if (state === "none_installed") return "Install an agent runtime to get started.";
  if (state === "none_ready") {
    const installed = rows.filter((r) => r.installed);
    if (installed.some((r) => r.state === "signed_out")) return "Log in to a runtime to continue.";
    if (installed.some((r) => r.state === "outdated")) return "Update required. Update a runtime to continue.";
    return "Couldn’t check your runtimes. Check again to continue.";
  }
  return "";
}

export function bannerText(summary) {
  const { state, affected } = summary;
  if (state === "none_installed") return "Install an agent runtime to get started.";
  if (state === "none_ready") return introText(summary);
  if (state !== "attention") return "";
  const names = affected.map((r) => r.name);
  const list = names.length > 1 ? `${names.slice(0, -1).join(", ")} and ${names.at(-1)}` : names[0];
  return `${list} ${names.length > 1 ? "need" : "needs"} attention.`;
}

export const needsAttention = (summary) => ["none_installed", "none_ready", "attention"].includes(summary.state);
// An empty detection response does not establish that the supported tools are missing.
export const autoOpens = (summary) => summary.rows.length > 0 && (summary.state === "none_installed" || summary.state === "none_ready");
