// Board API client. loadBoard() resolves to the board read contract:
//   { columns: [{ key, name, count }], lanes: [{ slug, name, cells }], cardCount }
// where cells has one { column, count, cards: [{ id, title }] } per column and
// the lane with an empty slug is Unassigned.

// Failed requests throw an Error whose code is the server's error code, if any.
async function request(path, options) {
  const response = await fetch(path, options);
  if (response.ok) return response;
  const error = new Error(`${path}: ${response.status}`);
  error.code = (await response.json().catch(() => ({}))).error;
  throw error;
}

export async function loadBoard() {
  return (await request("/api/board")).json();
}

export async function createProject(name) {
  const response = await request("/api/projects", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ name }),
  });
  return response.json();
}

export async function deleteProject(slug) {
  await request(`/api/projects/${encodeURIComponent(slug)}`, { method: "DELETE" });
}

export async function createCard(project, prompt) {
  const response = await request("/api/cards", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ project, prompt }),
  });
  return response.json();
}

// Sets the card's project (empty for Unassigned) and column together.
export async function moveCard(id, project, column) {
  await request(`/api/cards/${encodeURIComponent(id)}/move`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ project, column }),
  });
}

// Resolves to a card with its projectName and columnName.
export async function loadCard(id) {
  return (await request(`/api/cards/${encodeURIComponent(id)}`)).json();
}

export async function archiveCard(id) {
  await request(`/api/cards/${encodeURIComponent(id)}/archive`, { method: "POST" });
}

// Runtime status for Settings. Resolves to the /api/runtimes contract with each
// signed-in runtime's models filled in as
//   models: { state: "listed" | "timeout" | "not_probed", groups: [{ provider, models: [name] }] }
// Claude's catalog comes with the row; Codex's and OpenCode's come from their
// own read-only endpoints. A catalog that cannot be read is a model timeout,
// which never affects sign-in.
export async function loadRuntimes() {
  const snapshot = await (await request("/api/runtimes")).json();
  await Promise.all(snapshot.runtimes.map(async (row) => {
    row.models = await cachedModels(row);
  }));
  return snapshot;
}

// Codex and OpenCode catalogs cost a child process, so polling reuses them for
// a short while. Any action, and any change of version, path or sign-in, reads
// them again, and a failed read is never kept.
const MODELS_TTL_MS = 2 * 60 * 1000;
const modelCache = new Map(); // runtime id -> { key, at, value }

async function cachedModels(row) {
  if (row.id === "claude") return loadModels(row); // read with the row itself
  const key = [row.version?.value, row.install?.path, row.auth?.state, row.auth?.method].join("|");
  const hit = modelCache.get(row.id);
  if (hit && hit.key === key && Date.now() - hit.at < MODELS_TTL_MS) return hit.value;
  const value = await loadModels(row);
  if (value.state === "timeout") modelCache.delete(row.id);
  else modelCache.set(row.id, { key, at: Date.now(), value });
  return value;
}

async function loadModels(row) {
  const signedIn = row.install?.state === "installed" && row.version?.state === "supported" && row.auth?.state === "signed_in";
  if (!signedIn) return { state: "not_probed", groups: [] };
  try {
    if (row.id === "claude") {
      if (row.models?.state === "failed") return { state: "timeout", groups: [] };
      const names = (row.models?.items ?? []).map((m) => m.displayName || m.value);
      return { state: "listed", groups: [{ provider: "", models: names }] };
    }
    if (row.id === "codex") {
      const { models } = await (await session("/api/onboarding/runtimes/codex/models")).json();
      return { state: "listed", groups: [{ provider: "", models: models.map((m) => m.name || m.id) }] };
    }
    if (row.id === "opencode") {
      const { models } = await (await session("/api/runtimes/opencode/signin")).json();
      const groups = [...(models?.groups ?? []), ...(models?.more ?? [])]
        .map((g) => ({ provider: g.name || g.provider, models: (g.models ?? []).map((m) => m.name) }));
      return { state: "listed", groups };
    }
  } catch (error) {
    console.error(error);
    return { state: "timeout", groups: [] };
  }
  return { state: "not_probed", groups: [] };
}

// Onboarding calls carry the per-process session token a foreign page cannot get.
let sessionToken = null;
async function session(path, options = {}) {
  sessionToken ??= (await (await request("/api/session")).json()).token;
  return request(path, { ...options, headers: { ...options.headers, "X-Lunar-Session": sessionToken } });
}

function post(path, body) {
  return session(path, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body ?? {}) });
}

function failure(code, notice) {
  const error = new Error(code);
  error.code = code;
  if (notice) error.notice = notice;
  return error;
}

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

// The typed action interface Settings calls. Each action takes a runtime id and
// resolves when it is done, after which Settings checks again; a refusal throws
// an Error whose optional `notice` is the text to show. install is a link.
//   { update(id), login(id), cancelLogin(id), retryModels(id) }

// Updates only the runtime named. The server runs that runtime's own updater and
// answers with fixed guidance when it cannot (a managed or elevated install).
async function update(id) {
  modelCache.delete(id);
  const result = await (await post(`/api/runtimes/${encodeURIComponent(id)}/update`)).json();
  if (result.state === "updated") return;
  throw failure(result.state, result.guidance || "That runtime couldn’t be updated from here. Update it yourself, then choose Check again.");
}

// The sign-in each runtime starts from Settings. Everything after the browser
// step is the CLI's own; Lunar only opens the provider page and waits.
const LOGIN_ACTIONS = { claude: "claude.subscription", codex: "codex.browser" };
const logins = new Map(); // runtime id -> { flow, nonce, cancelled }

// Starts the runtime's sign-in, opens the provider page and resolves once the
// flow ends. Success or not, Settings then checks the runtime again.
async function login(id) {
  modelCache.delete(id);
  const action = LOGIN_ACTIONS[id];
  if (!action) {
    throw failure("terminal_login", "Log in to this runtime with its own command in a terminal, then choose Check again.");
  }
  const started = await (await post(`/api/onboarding/${encodeURIComponent(id)}/start`, { action })).json();
  const attempt = { flow: started.flow, nonce: started.nonce, cancelled: false };
  logins.set(id, attempt);
  let status = started;
  let opened = "";
  try {
    for (;;) {
      const event = status.event ?? {};
      if (event.url && event.url !== opened) {
        opened = event.url;
        window.open(event.url, "_blank", "noopener,noreferrer");
      }
      if (status.done) {
        if (event.kind === "success") return;
        throw failure(event.reason || "failed", event.detail);
      }
      await sleep(1000);
      if (attempt.cancelled) throw failure("cancelled");
      status = await (await session(`/api/onboarding/flows/${encodeURIComponent(attempt.flow)}`)).json();
    }
  } finally {
    if (logins.get(id) === attempt) logins.delete(id);
  }
}

async function cancelLogin(id) {
  const attempt = logins.get(id);
  if (!attempt) return;
  attempt.cancelled = true;
  await post(`/api/onboarding/flows/${encodeURIComponent(attempt.flow)}/cancel`, { nonce: attempt.nonce });
}

export const runtimeActions = {
  update,
  login,
  cancelLogin,
  // The check that follows every action rereads the catalog.
  retryModels: (id) => { modelCache.delete(id); return Promise.resolve(); },
};

export const liveRuntimes = { load: loadRuntimes, actions: runtimeActions };
