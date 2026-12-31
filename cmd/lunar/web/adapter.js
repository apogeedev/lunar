// Board API client. loadBoard() resolves to the board read contract:
//   { columns: [{ key, name, count }], lanes: [{ slug, name, cells }], cardCount }
// where cells has one { column, count, cards: [{ id, title }] } per column and
// the first lane, with an empty slug, is Unassigned.
import { host, binding, holdBusy, installUpdate } from "./platform.js";

// Failed requests throw an Error with the HTTP status and, as its code, the
// server's error code, if any.
//
// In the Mac app every request carries the page's binding (platform.js), which
// is the one place it is added: the same call makes the session, settings,
// polling, retries and saves. A request the app refuses as stale_profile belongs
// to a board that is no longer shown, and so does the page: it is never
// repeated, and nothing else is sent after it.
let retired = null; // the stale_profile error of this page, once seen
const pageLifetime = new AbortController();
export const pageSignal = pageLifetime.signal;
const bindingErrors = ["stale_profile", "binding_required", "binding_invalid"];

async function request(path, options = {}) {
  if (retired) throw Object.assign(new Error(`${path}: ${retired.status}`), { status: retired.status, code: retired.code });
  const response = await fetch(path, binding ? { ...options, headers: { ...options.headers, "X-Lunar-Binding": binding } } : options);
  if (response.ok) return response;
  const error = new Error(`${path}: ${response.status}`);
  error.status = response.status;
  const body = await response.json().catch(() => ({}));
  error.code = body.error;
  error.detail = body.message; // words for the person, from a transfer
  error.retry = body.retry === true;
  error.offer = body.offer; // a remote stop awaiting orphan confirmation
  error.run = body.run; // set when the server made or found one
  error.reason = body.reason; // what is wrong with an SSH destination or directory
  error.problem = body.problem; // why a change on an SSH machine has no plan
  if (error.code === "stale_profile" || binding && bindingErrors.includes(error.code)) retirePage(error);
  throw error;
}

export async function loadBoard() {
  // Bounded, so a request that hangs cannot stop later reads.
  return (await request("/api/board", { signal: AbortSignal.timeout(10000) })).json();
}

// Resolves to the running build's { version, commit }.
export async function loadVersion() {
  return (await request("/api/version", { signal: AbortSignal.timeout(10000) })).json();
}

const desktopUpdatePath = "/api/desktop/update";
export const desktopUpdates = host === "mac" && Boolean(binding);

export async function loadDesktopUpdate() {
  if (!desktopUpdates) return { state: "idle" };
  return (await session(desktopUpdatePath, { signal: AbortSignal.timeout(15000) })).json();
}

// Pass the click through synchronously so the host can grant it one request.
export function installDesktopUpdate(event, token) {
  return installUpdate(event, token, async ({ token }) => {
    if (!desktopUpdates) throw new Error("unavailable");
    const response = await session(desktopUpdatePath, { ...json({ token }), signal: AbortSignal.timeout(50000) });
    return response.json();
  });
}

// Adds a project, or restores the removed one of that name.
export async function createProject(name) {
  const response = await request("/api/projects", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ name }),
  });
  return response.json();
}

// Takes a project off the board. Its cards are kept and return with it.
export async function deleteProject(slug) {
  await request(`/api/projects/${encodeURIComponent(slug)}`, { method: "DELETE" });
}

// Puts the project directly before the project before, or last when before is empty.
export async function moveProject(slug, before) {
  await request(`/api/projects/${encodeURIComponent(slug)}/move`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ before }),
  });
}

export async function createCard(project, prompt) {
  const response = await request("/api/cards", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ project, prompt }),
  });
  return response.json();
}

// Opens what the Mac app keeps for the page: { records: [{ kind, id, value }],
// save }. `save` stores one change of a record, null deleting it. Calls must not
// overlap. One that is not answered in time throws, and cannot take effect after
// a later one.
export async function openDesktopState() {
  const wait = () => ({ signal: AbortSignal.timeout(4000) }); // less than Quit waits for
  const { page, records } = await (await session("/api/desktop/state/open", { method: "POST", ...wait() })).json();
  let seq = 0;
  const save = async ({ kind, id, value }) => {
    await session("/api/desktop/state", { ...json({ page, seq: ++seq, kind, id, value }), method: "PUT", ...wait() });
  };
  return { records, save };
}

// The Mac app's notification switches and what the system allows:
// { input, finish, permission }, permission being "granted", "denied", "default"
// (not asked yet) or "unsupported".
export async function loadDesktopNotifications() {
  return (await session("/api/desktop/notifications", { signal: AbortSignal.timeout(10000) })).json();
}

export async function saveDesktopNotifications({ input, finish }) {
  await session("/api/desktop/notifications", { ...json({ input, finish }), method: "PUT", signal: AbortSignal.timeout(10000) });
}

// Asks the system for permission, which may show its question; call it on a
// click only. Resolves to the permission then. Not bounded in time: the person
// may take a while to answer.
export async function requestDesktopNotifications() {
  return (await (await session("/api/desktop/notifications/permission", { method: "POST" })).json()).permission;
}

// Makes an Unassigned Draft card of a bug report. Resolves to { card, prompt },
// the prompt being what to start an agent on the card with. It is checked for
// `runtime`, which makes no card if it could not be sent.
export async function createBugReport(report, url, runtime) {
  return (await session("/api/bug-reports", { ...json({ report, url, runtime }), signal: AbortSignal.timeout(10000) })).json();
}

// Sets the card's project (empty for Unassigned) and column together.
export async function moveCard(id, project, column) {
  await request(`/api/cards/${encodeURIComponent(id)}/move`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ project, column }),
  });
}

// Finds this profile's cards matching query, across projects, columns and
// archived cards. Resolves to [{ id, title, column, archived }], at most 20.
export async function searchCards(query, { signal } = {}) {
  const path = `/api/cards/search?${new URLSearchParams({ q: query })}`;
  return (await (await request(path, { signal })).json()).results;
}

// Resolves to a card with its projectName, columnName, dates and notes.
export async function loadCard(id) {
  return (await request(`/api/cards/${encodeURIComponent(id)}`)).json();
}

export async function archiveCard(id) {
  await request(`/api/cards/${encodeURIComponent(id)}/archive`, { method: "POST" });
}

export async function unarchiveCard(id) {
  await request(`/api/cards/${encodeURIComponent(id)}/unarchive`, { method: "POST" });
}

// The live runs, each with its `activity` (see internal/runs).
export async function loadRuns() {
  return (await loadAgentRuns()).runs;
}

export async function loadAgentRuns() {
  return (await session("/api/runs", { signal: AbortSignal.timeout(10000) })).json();
}

// The card's latest run, live or ended, or null if it never had one.
export async function loadLatestRun(card) {
  return (await session(`/api/cards/${encodeURIComponent(card)}/run`, { signal: AbortSignal.timeout(10000) })).json();
}

// The run a launch key made on a card, or null if Lunar has none.
export async function loadRunByKey(card, key) {
  const path = `/api/cards/${encodeURIComponent(card)}/run?${new URLSearchParams({ key })}`;
  return (await session(path, { signal: AbortSignal.timeout(10000) })).json();
}

// Starts a run on a card. `body` is { key, folderId or targetId, runtime, model, effort,
// prompt, mode }; repeating a key returns the run it first made. A launch that is not
// answered in time throws with the code "timeout": Lunar may have made the run.
export async function launchRun(card, body) {
  try {
    const options = { ...json(body), signal: AbortSignal.timeout(body.targetId ? SSH_CONTACT_MS : 10000) };
    return await (await session(`/api/cards/${encodeURIComponent(card)}/run`, options)).json();
  } catch (error) {
    if (error.name !== "TimeoutError") throw error;
    throw failure("timeout");
  }
}

// Answers the folder trust dialog `request`: "trust" or "cancel" the launch. An
// error marked `lost` leaves open whether the answer took effect.
export async function decideTrust(run, request, decision) {
  try {
    return await (await session(`${runPath(run)}/trust`, jsonAs("POST", { request, decision }))).json();
  } catch (error) {
    // Without a token nothing was sent, and a 4xx is Lunar's own answer.
    error.lost = !error.noToken && !(error.status < 500);
    throw error;
  }
}

// A page of a run's events in ascending order: those after `after`, or else the
// latest ones before `before`.
export async function loadEvents(run, query) {
  const path = `/api/runs/${encodeURIComponent(run)}/events?${new URLSearchParams(query)}`;
  return (await (await session(path, { signal: AbortSignal.timeout(10000) })).json()).events;
}

// A page of the card's runs: the live one first, then ended ones, newest first.
// `before` is the `next` of an earlier page.
export async function loadHistory(card, before) {
  const query = before ? `?${new URLSearchParams({ before })}` : "";
  return (await session(`/api/cards/${encodeURIComponent(card)}/runs${query}`, { signal: AbortSignal.timeout(10000) })).json();
}

// One run of the card as { run, ancestry: [{ run, through }], ancestryBroken }.
// A run that is not this card's fails with run_not_found.
export async function loadCardRun(card, run) {
  const path = `/api/cards/${encodeURIComponent(card)}/runs/${encodeURIComponent(run)}`;
  return (await session(path, { signal: AbortSignal.timeout(10000) })).json();
}

const cardRunPath = (card, run) => `/api/cards/${encodeURIComponent(card)}/runs/${encodeURIComponent(run)}`;

// What an ended run of the card can be continued with now: { run, live?, native,
// nativeReason? }. A run that is not this card's fails with run_not_found.
export async function loadResume(card, run, remote = false) {
  return (await session(`${cardRunPath(card, run)}/resume`, { signal: AbortSignal.timeout(remote ? 30000 : 10000) })).json();
}

export async function loadContinuationCatalog(card, run) {
  return (await session(`${cardRunPath(card, run)}/resume/catalog`, { signal: AbortSignal.timeout(SSH_CONTACT_MS) })).json();
}

// What a handoff of the run to `runtime` would make available, without its
// text: { segments: [{ runId, runtime, model, items, omitted }], bytes, omitted }.
export async function loadBriefing(card, run, runtime) {
  const path = `${cardRunPath(card, run)}/briefing?${new URLSearchParams({ runtime })}`;
  return (await session(path, { signal: AbortSignal.timeout(15000) })).json();
}

// Continues the ended run on a new run of the card, with no first turn.
// `body` is { key, mode: "native" } or { key, mode: "handoff", runtime, model,
// effort, permission }. Repeating a key returns the run it made. A failure that
// names a run, such as card_busy, carries it as `run`. An unanswered request
// throws with the code "timeout": Lunar may have made the run.
export async function resumeRun(card, run, body) {
  try {
    const options = { ...json(body), signal: AbortSignal.timeout(body.targetId ? SSH_CONTACT_MS : 15000) };
    return await (await session(`${cardRunPath(card, run)}/resume`, options)).json();
  } catch (error) {
    if (error.name !== "TimeoutError") throw error;
    throw failure("timeout");
  }
}

const runPath = (run) => `/api/runs/${encodeURIComponent(run)}`;
// Bounded, so that a lost answer is reported rather than waited for.
const bounded = (options = {}) => ({ ...options, signal: AbortSignal.timeout(15000) });
const jsonAs = (method, body) => bounded({ method, headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });

// A run's { run, activity?, lastSeq, trust, kickoff, queue, request, awaiting? }.
export async function loadInteraction(run) {
  return (await session(`${runPath(run)}/interaction`, bounded())).json();
}

// Fills the run's queue with { id, replaces, request, text }. Repeating an id
// that was accepted changes nothing.
export async function sendFollowUp(run, input) {
  return (await session(`${runPath(run)}/queue`, jsonAs("PUT", input))).json();
}

// Withdraws a queued or unresolved input and resolves to it. Repeating the same
// `op` resolves to it again; another one is refused.
export async function cancelInput(run, input, op) {
  const path = `${runPath(run)}/inputs/${encodeURIComponent(input)}?op=${encodeURIComponent(op)}`;
  return (await session(path, bounded({ method: "DELETE" }))).json();
}

// Stops the turn in progress; `request` is the outstanding request seen, or "".
// With `unlessQueued`, a waiting follow-up refuses it with the code "queued".
export async function interruptRun(run, request, unlessQueued = false) {
  return (await session(`${runPath(run)}/interrupt`, jsonAs("POST", { request, unlessQueued }))).json();
}

// Opens the local file a link names, in Lunar's own choice of app. `run` is the
// run the link is from, if any: its folder then counts as allowed, and a relative
// target starts from it.
export async function openFile(target, run, outside) {
  await session("/api/files/open", jsonAs("POST", { target, run, outside }));
}

export async function openSavedFile(path) {
  await session("/api/files/open", jsonAs("POST", { target: path, saved: true }));
}

function remoteFileRequest(action, target, run, signal, headers = {}) {
  const options = json({ target, run });
  return session("/api/files/" + action, {
    ...options, headers: { ...options.headers, ...headers }, signal,
  }, () => signal.throwIfAborted());
}

export async function readRemoteFile(target, run, signal) {
  return (await remoteFileRequest("read", target, run, signal)).json();
}

export async function inspectRemoteFile(target, run, signal) {
  const response = await remoteFileRequest("inspect", target, run, signal);
  return { ...await response.json(), tag: response.headers.get("ETag") };
}

export async function downloadRemoteFile(target, run, tag, signal, progress) {
  const response = await remoteFileRequest("download", target, run, signal, tag ? { "If-Match": tag } : {});
  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let pending = "";
  try {
    while (true) {
      const { value, done } = await reader.read();
      if (done) throw failure("download_interrupted");
      pending += decoder.decode(value, { stream: true });
      let newline;
      while ((newline = pending.indexOf("\n")) !== -1) {
        const record = JSON.parse(pending.slice(0, newline));
        pending = pending.slice(newline + 1);
        if (record.error) throw failure(record.error);
        if (typeof record.path === "string") return record.path;
        progress(record.received, record.size);
      }
    }
  } finally {
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

export async function endRun(run) {
  return (await session(`${runPath(run)}/end`, bounded({ method: "POST" }))).json();
}

export async function resolveOrphan(run, decision) {
  return (await session(`${runPath(run)}/end/orphan`, jsonAs("POST", { decision }))).json();
}

// Answers the outstanding request of a run; resolving means it was written to
// the runtime, not that the runtime accepted it. A runtime form can take a while.
export async function respondRequest(run, request, answer) {
  const path = `${runPath(run)}/requests/${encodeURIComponent(request)}`;
  return (await session(path, {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(answer),
    signal: AbortSignal.timeout(60000),
  })).json();
}

// Runtime status for Settings. Resolves to the /api/runtimes contract with each
// signed-in runtime's models filled in as
//   models: { state: "listed" | "timeout" | "not_probed", groups: [{ id?, provider, models: [{ key, name, efforts, defaultEffort? }] }] }
// `efforts` are the effort levels or variants that model accepts, empty if it
// has no such choice.
// A group's `id` is the provider's identity where its label `provider` is not.
// `key` is the model's identity and `name` only its label, so two models that
// share a label stay distinct. Claude's catalog comes with the row; Codex's and
// OpenCode's come from their own read-only endpoints. A catalog that cannot be
// read is a model timeout, which never affects sign-in. A session token that
// cannot be obtained, or is still refused after renewal, fails the whole check
// instead: it says nothing about any provider.
//
// OpenCode's aggregate credential list cannot tell a signed-in provider from
// the free fallback, so its sign-in state comes from the provider-aware check.
// `refresh` reads every catalog again: it is set for explicit checks and for
// returns from the provider, and left off for background polling.
// Every fully successful read leaves the result as the warm snapshot `peek` returns:
// Settings' landing check preloads it at app start, and its focus and
// post-action checks keep it current. A failed read never replaces one.
let warm = null;
let runtimeReads = 0;

export async function loadRuntimes({ refresh = false } = {}) {
  const read = ++runtimeReads;
  const snapshot = await (await request("/api/runtimes")).json();
  let failed = false;
  await Promise.all(snapshot.runtimes.map(async (row) => {
    const { auth, models, failed: inspectionFailed } = await cachedDetails(row, refresh);
    if (auth) row.auth = auth;
    row.models = models;
    if (inspectionFailed || models.state === "timeout") failed = true;
  }));
  if (!failed && read === runtimeReads) warm = snapshot;
  return snapshot;
}

// Codex and OpenCode catalogs cost a child process, so polling reuses them for
// a short while. Any action, change of version, path or sign-in, and every
// explicit check reads them again; a failed read is never kept. A response that
// was overtaken by a newer request or an invalidation is never stored.
const MODELS_TTL_MS = 2 * 60 * 1000;
const modelCache = new Map(); // runtime id -> { key, at, value }
const modelRequests = new Map(); // runtime id -> sequence of the newest request
const modelReads = new Map(); // runtime id -> the read in flight, so passive checks join it

function invalidateModels(id) {
  modelCache.delete(id);
  modelReads.delete(id);
  modelRequests.set(id, (modelRequests.get(id) ?? 0) + 1); // orphans reads in flight
}

async function cachedDetails(row, refresh) {
  if (row.id === "claude") return { models: await loadModels(row) }; // read with the row itself
  const key = [row.version?.value, row.install?.path, row.auth?.state, row.auth?.method].join("|");
  // A passive check never answers from the cache while a fresh read is under
  // way: it joins that read, so an explicit refresh's result reaches the UI.
  const pending = modelReads.get(row.id);
  if (!refresh && pending && pending.key === key) return pending.read;
  const hit = modelCache.get(row.id);
  if (!refresh && hit && hit.key === key && Date.now() - hit.at < MODELS_TTL_MS) return hit.value;
  const seq = (modelRequests.get(row.id) ?? 0) + 1;
  modelRequests.set(row.id, seq);
  const read = loadDetails(row);
  modelReads.set(row.id, { key, read });
  let value;
  try {
    value = await read;
  } catch (error) {
    if (modelRequests.get(row.id) === seq) modelCache.delete(row.id); // as below
    throw error;
  } finally {
    if (modelRequests.get(row.id) === seq) modelReads.delete(row.id);
  }
  if (modelRequests.get(row.id) === seq) {
    if (value.models.state !== "timeout" && !value.failed) modelCache.set(row.id, { key, at: Date.now(), value });
    else modelCache.delete(row.id); // the newest read failed: an older success must not stand in for it
  }
  return value;
}

const usable = (row) => row.install?.state === "installed" && row.version?.state === "supported";

const modelItem = (key, name, efforts, defaultEffort) => ({
  key: String(key ?? name),
  name: name || String(key),
  efforts: efforts ?? [],
  ...(defaultEffort ? { defaultEffort } : {}),
});

async function loadDetails(row) {
  if (row.id !== "opencode") return { models: await loadModels(row) };
  if (!usable(row)) return { models: { state: "not_probed", groups: [] } };
  try {
    const status = await (await session("/api/runtimes/opencode/signin")).json();
    if (!status.signedIn) {
      // Free-only access and rejected providers are not a login.
      return { auth: { state: "signed_out" }, models: { state: "not_probed", groups: [] } };
    }
    const groups = [...(status.models?.groups ?? []), ...(status.models?.more ?? [])].map((g) => ({
      id: g.provider, // identity: two providers may share a display name
      provider: g.name || g.provider,
      models: (g.models ?? []).map((m) => modelItem(m.key, m.name, m.efforts)),
    }));
    return { auth: { state: "signed_in" }, models: { state: "listed", groups } };
  } catch (error) {
    if (sessionFailure(error)) throw error;
    // A failed or timed-out inspection is not "signed out", and never counts
    // as signed in.
    console.error(error);
    return { auth: { state: error.code === "timeout" ? "timeout" : "failed" }, models: { state: "not_probed", groups: [] }, failed: true };
  }
}

async function loadModels(row) {
  const signedIn = usable(row) && row.auth?.state === "signed_in";
  if (!signedIn) return { state: "not_probed", groups: [] };
  try {
    if (row.id === "claude") {
      if (row.models?.state === "failed") return { state: "timeout", groups: [] };
      const items = (row.models?.items ?? []).map((m) => modelItem(m.value, m.displayName, m.supportedEffortLevels));
      return { state: "listed", groups: [{ provider: "", models: items }] };
    }
    if (row.id === "codex") {
      const { models } = await (await session("/api/onboarding/runtimes/codex/models")).json();
      return { state: "listed", groups: [{ provider: "", models: models.map((m) => modelItem(m.id, m.name, m.efforts, m.defaultEffort)) }] };
    }
  } catch (error) {
    if (sessionFailure(error)) throw error;
    console.error(error);
    return { state: "timeout", groups: [] };
  }
  return { state: "not_probed", groups: [] };
}

// Onboarding calls carry the per-process session token a foreign page cannot
// get. A restarted Lunar refuses the old one with no_session, before doing
// anything else with the request.
const staleSession = (error) => error.status === 403 && error.code === "no_session";
// Either way the request never reached a provider.
const sessionFailure = (error) => error.noToken || staleSession(error);
let sessionToken = null; // promise of the token, shared by every caller

function currentToken() {
  if (!sessionToken) {
    const pending = request("/api/session", { signal: AbortSignal.timeout(10000) })
      .then(async (response) => (await response.json()).token)
      .catch((error) => { throw Object.assign(error, { noToken: true }); });
    pending.catch(() => { if (sessionToken === pending) sessionToken = null; });
    sessionToken = pending;
  }
  return sessionToken;
}

const withToken = (path, options, token) =>
  request(path, { ...options, headers: { ...options.headers, "X-Lunar-Session": token } });

// On no_session only, renews the token and sends the request once more: the
// refused one had no effect. Any other failure is left to the caller, so
// nothing is repeated when its outcome is unknown. `onToken` is told the token
// just before each send, and may throw to stop it.
async function session(path, options = {}, onToken) {
  for (let renewed = false; ; renewed = true) {
    const pending = currentToken();
    const token = await pending;
    onToken?.(token);
    try {
      return await withToken(path, options, token);
    } catch (error) {
      if (renewed || !staleSession(error)) throw error;
      // Callers refused together share one renewal; a late refusal of the old
      // token leaves the new one in place.
      if (sessionToken === pending) sessionToken = null;
    }
  }
}

const json = (body) => ({ method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body ?? {}) });

function post(path, body, onToken) {
  return session(path, json(body), onToken);
}

function failure(code, notice, extra) {
  const error = new Error(code);
  error.code = code;
  if (notice) error.notice = notice;
  return Object.assign(error, extra);
}

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

// The typed action interface Settings calls. Each action takes a runtime id and
// resolves when it is done, after which Settings checks again; a refusal throws
// an Error whose optional `notice` is the text to show. install is a link.
//   { update(id), login(id, { action, onEvent }), answerLogin(id, value),
//     cancelLogin(id), loginMethods(id), retryModels(id) }

// Updates only the runtime named. The server runs that runtime's own updater and
// answers with fixed guidance when it cannot (a managed or elevated install, or
// a binary that is still too old afterwards).
async function update(id) {
  invalidateModels(id);
  const result = await (await post(`/api/runtimes/${encodeURIComponent(id)}/update`)).json();
  if (result.state === "updated") return;
  throw failure(result.state, result.guidance || "That runtime couldn’t be updated from here. Update it yourself, then choose Check again.");
}

// Every sign-in method each runtime declares, the first being the default.
// Everything after the provider step is the CLI's own.
const LOGIN_METHODS = {
  claude: [
    { action: "claude.subscription", label: "Claude subscription" },
    { action: "claude.console", label: "Anthropic Console" },
  ],
  codex: [
    { action: "codex.browser", label: "ChatGPT in the browser" },
    { action: "codex.device", label: "Device code" },
    { action: "codex.apikey", label: "API key" },
  ],
  opencode: [{ action: "opencode.login", label: "Choose a provider" }],
};
const loginMethods = (id) => LOGIN_METHODS[id] ?? [];
const POLL_MISSES = 5; // consecutive failed status reads before a sign-in is abandoned
const logins = new Map(); // runtime id -> the one active attempt

// A sign-in blocks a switch of profile, so one asked for while a profile is
// being made and opened starts only once that has settled.
let deferrals = 0;
const waiting = new Set(); // resolvers of the sign-ins held back
export function deferSignIn() {
  deferrals++;
  let over = false;
  return () => {
    if (over) return;
    over = true;
    if (--deferrals) return;
    for (const go of waiting) go();
    waiting.clear();
  };
}
const stranded = new Map(); // runtime id -> an attempt whose cancel was never acknowledged
const CANCEL_TRIES = 3;
const CANCEL_RETRY_MS = 300;

// Starts a sign-in and resolves once the flow ends; each new question or link is
// handed to onEvent. The attempt is registered before the first await so a
// cancellation can never miss it, and anything that arrives after a
// cancellation is dropped.
async function login(id, { action, onEvent } = {}) {
  invalidateModels(id);
  action ??= loginMethods(id)[0]?.action;
  if (!action) {
    throw failure("terminal_login", "Log in to this runtime with its own command in a terminal, then choose Check again.");
  }
  if (logins.has(id)) throw failure("conflict", "A sign-in is already in progress for this runtime.");
  const attempt = { id, flow: null, nonce: null, token: null, cancelled: false, event: null };
  attempt.finished = new Promise((resolve) => { attempt.finish = resolve; });
  logins.set(id, attempt); // registered before any await so a Cancel always finds it
  const cancelled = () => failure("cancelled");
  let release = () => {};
  try {
    if (deferrals) {
      onEvent?.({ detail: "Sign-in starts once the new profile is ready." });
      // Looked at again after waking: another profile may be under way by then.
      while (deferrals && !attempt.cancelled) {
        await new Promise((resolve) => { waiting.add(resolve); attempt.wake = resolve; });
      }
      if (attempt.cancelled) throw cancelled();
      onEvent?.({});
    }
    release = holdBusy("A runtime sign-in");
    // A flow whose cancellation never got through still holds the runtime.
    const previous = stranded.get(id);
    if (previous && !(await sendCancel(previous))) {
      throw failure("conflict", "The previous sign-in couldn’t be cancelled yet. Try again in a moment.");
    }
    if (attempt.cancelled) throw cancelled(); // cancelled while the old flow was being released
    let status;
    try {
      const path = `/api/onboarding/${encodeURIComponent(id)}/start`;
      status = await (await post(path, { action }, (token) => {
        // A Cancel during token renewal must not start a flow afterwards.
        if (attempt.cancelled) throw cancelled();
        attempt.token = token;
      })).json();
    } catch (error) {
      if (attempt.cancelled) throw cancelled();
      throw error;
    }
    attempt.flow = status.flow;
    attempt.nonce = status.nonce;
    if (attempt.cancelled) {
      await sendCancel(attempt); // the start reply arrived after the cancellation
      throw cancelled();
    }
    let seen = "";
    let opened = "";
    let misses = 0;
    for (;;) {
      const event = status.event ?? {};
      const signature = JSON.stringify(event);
      if (signature !== seen) {
        seen = signature;
        attempt.event = event;
        if (/^https:\/\//.test(event.url ?? "") && event.url !== opened) {
          opened = event.url;
          // A blocked popup is not an error: the panel also shows the link. Nor is
          // a failure of the Mac app to open the page in the browser.
          if (host === "mac") flowRequest(attempt, "/open", json({ nonce: attempt.nonce })).catch(console.warn);
          else window.open(event.url, "_blank", "noopener,noreferrer");
        }
        onEvent?.(event);
      }
      if (status.done) {
        if (event.kind === "success") return;
        throw failure(event.reason || "failed", event.detail, { choices: event.choices });
      }
      await sleep(1000);
      if (attempt.cancelled) throw cancelled();
      try {
        status = await (await flowRequest(attempt)).json();
        misses = 0;
      } catch (error) {
        // The server keeps the flow alive whether or not a status read worked,
        // so a failed read is retried while the attempt stays cancellable. Only
        // a persistent failure gives up, and then the flow is cancelled first so
        // the runtime can start a new sign-in.
        if (attempt.cancelled) throw cancelled();
        if (error.code === "restarted") throw error; // there is no flow left to cancel
        if (++misses >= POLL_MISSES) {
          attempt.cancelled = true;
          await sendCancel(attempt);
          throw error;
        }
        continue;
      }
      if (attempt.cancelled) throw cancelled(); // a status reply that outlived the cancellation
    }
  } finally {
    // The runtime stays unavailable until a cancellation under way has been
    // acknowledged (or failed and left the attempt stranded for a retry).
    if (attempt.cancelling) await attempt.cancelling.catch(() => {});
    if (logins.get(id) === attempt) logins.delete(id);
    release();
    attempt.finish();
  }
}

// A flow lives and dies with the process that started it, so its requests keep
// that process's token and are never renewed or repeated: no_session means the
// attempt is over.
async function flowRequest(attempt, suffix = "", options = {}) {
  try {
    return await withToken(`/api/onboarding/flows/${encodeURIComponent(attempt.flow)}${suffix}`, options, attempt.token);
  } catch (error) {
    if (!staleSession(error)) throw error;
    throw failure("restarted", "Lunar restarted, so that sign-in ended. Start it again.");
  }
}

// Cancels the server-side flow, retrying transient failures. Only an
// acknowledgement (or the server saying the flow no longer exists, or a restart)
// releases it;
// otherwise the attempt is kept in `stranded` so a later Cancel or Start retries.
function sendCancel(attempt) {
  // Overlapping calls for one attempt share a single acknowledgement.
  attempt.cancelling ??= cancelFlow(attempt).finally(() => { attempt.cancelling = null; });
  return attempt.cancelling;
}

async function cancelFlow(attempt) {
  const release = () => { if (stranded.get(attempt.id) === attempt) stranded.delete(attempt.id); };
  for (let tries = 0; tries < CANCEL_TRIES; tries++) {
    if (tries) await sleep(CANCEL_RETRY_MS);
    try {
      await flowRequest(attempt, "/cancel", json({ nonce: attempt.nonce }));
      release();
      return true;
    } catch (error) {
      if (error.code === "restarted" || error.status === 404 || error.status === 410) { release(); return true; }
      console.error(error);
    }
  }
  stranded.set(attempt.id, attempt);
  return false;
}

// Answers the question the flow is waiting on: a choice's action or a typed
// value. The question ID travels with it so a late answer is refused.
async function answerLogin(id, value) {
  const attempt = logins.get(id);
  if (!attempt?.flow || attempt.cancelled) throw failure("conflict", "That sign-in isn’t waiting for an answer.");
  await flowRequest(attempt, "/input", json({
    nonce: attempt.nonce,
    question: attempt.event?.question,
    value,
  }));
}

// Cancels the active sign-in, whether or not the server has replied to its
// start yet, and resolves once the attempt has ended.
async function cancelLogin(id) {
  const attempt = logins.get(id);
  if (!attempt) {
    if (stranded.has(id)) await sendCancel(stranded.get(id));
    return;
  }
  attempt.cancelled = true;
  attempt.wake?.(); // one still held back ends now
  if (attempt.flow) await sendCancel(attempt);
  await attempt.finished;
}

export const runtimeActions = {
  update,
  login,
  answerLogin,
  cancelLogin,
  loginMethods,
  // The check that follows every action rereads the catalog.
  retryModels: (id) => { invalidateModels(id); return Promise.resolve(); },
};

export const liveRuntimes = {
  load: loadRuntimes,
  // The runtimes of the last good read, or null before one. A dialog paints
  // them at once and revalidates behind it; a source without it (a fixture)
  // starts cold.
  peek: () => warm?.runtimes ?? null,
  actions: runtimeActions,
};

// Registered folders and profile-wide settings.
//   load() -> { instance, permissionMode: "auto" | "yolo", summarization, folders: [{ id, name, path, available }] }
//   pick() -> the registered folder, or null when the chooser was cancelled
export const liveFolders = {
  load: async () => (await request("/api/settings", { signal: AbortSignal.timeout(10000) })).json(),
  pick: async () => {
    const response = await request("/api/folders/pick", { method: "POST" });
    return response.status === 204 ? null : response.json();
  },
  remove: async (id) => { await request(`/api/folders/${encodeURIComponent(id)}`, { method: "DELETE" }); },
  setSummarization: async (summarization) => {
    await request("/api/settings/summarization", jsonAs("PUT", { summarization }));
  },
  setPermissionMode: async (mode) => {
    await request("/api/settings/permission-mode", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ mode }),
    });
  },
};

// One request of the SSH setup API. Aborting `signal` gives up waiting at once,
// also for the session, whose renewal goes on for the others who share it.
// Nothing is sent after it. A request without an
// answer within `limit` throws with the code "timeout", and its outcome is then
// unknown. Combined by hand, as WebKit of macOS 13 may lack AbortSignal.any.
async function sshRequest(path, { method = "GET", body, signal, limit = 15000 } = {}) {
  signal?.throwIfAborted();
  const controller = new AbortController();
  const abort = () => controller.abort(signal.reason);
  const aborted = new Promise((_, reject) => {
    controller.signal.addEventListener("abort", () => reject(controller.signal.reason), { once: true });
  });
  signal?.addEventListener("abort", abort, { once: true });
  const timer = setTimeout(() => controller.abort(failure("timeout")), limit);
  try {
    const options = { ...(body ? json(body) : {}), method, signal: controller.signal };
    const sent = session(`/api/ssh${path}`, options, () => controller.signal.throwIfAborted());
    const response = await Promise.race([sent, aborted]);
    const value = response.status === 204 ? null : await response.json();
    controller.signal.throwIfAborted();
    return value;
  } catch (error) {
    if (controller.signal.aborted) throw controller.signal.reason;
    throw error.name === "TimeoutError" ? failure("timeout") : error; // of the session
  } finally {
    clearTimeout(timer);
    signal?.removeEventListener("abort", abort);
  }
}

// What asks a machine connects first, and may install Lunar's relay there.
const SSH_CONTACT_MS = 5 * 60 * 1000;
const sshPost = (path, body = {}, options) => sshRequest(path, { ...options, method: "POST", body });
const machinePath = (id) => `/machines/${encodeURIComponent(id)}`;
const setupPath = (id) => `/setups/${encodeURIComponent(id)}`;
const changePath = (id) => `/changes/${encodeURIComponent(id)}`;
const signInPath = (id) => `/signins/${encodeURIComponent(id)}`;
const signInMethodsPath = (id, runtime) => `${machinePath(id)}/runtimes/${encodeURIComponent(runtime)}/signin`;

// Machines and directories reached over SSH: the routes of docs/SSH_SETUP_API.md
// for remote-targets.js and remote-runtimes.js.
// Reads and checks take { signal }. Nothing here is repeated, except after a
// refused session, which had no effect.
export const liveRemote = {
  aliases: async (options) => (await sshRequest("/aliases", options)).aliases,
  machines: async (options) => (await sshRequest("/machines", options)).machines,
  suggestDirectories: async (machine, prefix, options) =>
    (await sshPost(`${machinePath(machine)}/directories/suggest`, { prefix }, { limit: 200, ...options })).names,
  refresh: (machine, options) => sshPost(`${machinePath(machine)}/refresh`, {}, { limit: SSH_CONTACT_MS, ...options }),
  revokeTrust: (machine) => sshRequest(`${machinePath(machine)}/trust`, { method: "DELETE" }),
  remove: (machine) => sshRequest(machinePath(machine), { method: "DELETE" }),
  checkFolder: (machine, target, options) =>
    sshPost(`${machinePath(machine)}/folders/${encodeURIComponent(target)}/check`, {}, options),
  forgetFolder: (machine, target) =>
    sshRequest(`${machinePath(machine)}/folders/${encodeURIComponent(target)}`, { method: "DELETE" }),
  uninstall: (machine, token) => sshPost(`${machinePath(machine)}/uninstall`, { confirmed: true, token }, { limit: SSH_CONTACT_MS }),
  abandonCleanup: (machine) => sshPost(`${machinePath(machine)}/abandon-cleanup`, { confirmed: true }),
  runtimes: (machine, options) => sshRequest(`${machinePath(machine)}/runtimes`, options),
  checkRuntimes: (machine, options) => sshPost(`${machinePath(machine)}/runtimes/check`, {}, { limit: SSH_CONTACT_MS, ...options }),

  startSetup: ({ destination, directory }) => sshPost("/setups", { destination, directory }),
  authorize: (machine) => sshPost(`${machinePath(machine)}/authorize`),
  setup: (id, options) => sshRequest(setupPath(id), options),
  confirmSetup: (id, { token, relay, board }) => sshPost(`${setupPath(id)}/confirm`, { token, relay, board }),
  cancelSetup: (id) => sshPost(`${setupPath(id)}/cancel`),

  planChange: (machine, tool) => sshPost(`${machinePath(machine)}/changes`, { tool }, { limit: SSH_CONTACT_MS }),
  changes: async (machine, options) => (await sshRequest(`${machinePath(machine)}/changes`, options)).changes,
  change: (id, options) => sshRequest(changePath(id), options),
  confirmChange: (id, { token }) => sshPost(`${changePath(id)}/confirm`, { token }),
  cancelChange: (id) => sshPost(`${changePath(id)}/cancel`),

  signInMethods: (id, runtime, options) => sshRequest(signInMethodsPath(id, runtime), options),
  startSignIn: (id, runtime, action) => sshPost(signInMethodsPath(id, runtime), { action }),
  signIn: (id, options) => sshRequest(signInPath(id), options),
  confirmSignIn: (id, nonce) => sshPost(`${signInPath(id)}/confirm`, { nonce }),
  answerSignIn: (id, nonce, question, value) => sshPost(`${signInPath(id)}/input`, { nonce, question, value }),
  openSignIn: (id, nonce) => sshPost(`${signInPath(id)}/open`, { nonce }),
  cancelSignIn: (id, nonce) => sshPost(`${signInPath(id)}/cancel`, { nonce }),
};

// The Mac app's profiles, for the controller in profiles.js. A browser serves one
// board, and has no such routes. Every call is bound to this page like any other.
export async function loadProfiles() {
  return (await session("/api/desktop/profiles", bounded())).json();
}

// Creates an empty board. Not repeated if its outcome is unknown: the controller
// lists the profiles again and selects the one it finds.
export async function createProfile(name) {
  return (await post("/api/desktop/profiles", { name })).json();
}

// Asks the app to show the board `id`: { id, changed, generation }.
export async function switchProfileCommand(id) {
  return (await post("/api/desktop/profiles/commands/switch", { id })).json();
}

// The import and export commands: { action: "choose" | "confirm" | "cancel", … },
// as cmd/lunar/profiles_import.go and profiles_export.go describe them. A choose
// is held while the Mac's folder panel is open, and aborting `signal` dismisses
// it. None is repeated when its outcome is unknown.
async function profileCommand(command, body, signal) {
  const response = await session(`/api/desktop/profiles/commands/${command}`, { ...json(body), signal });
  return response.status === 204 ? null : response.json();
}
export const importProfileCommand = (body, signal) => profileCommand("import", body, signal);
export const exportProfileCommand = (body, signal) => profileCommand("export", body, signal);

// { id, name } asks for the confirmation token, and with it as `confirm` deletes.
export const deleteProfileCommand = (body) => profileCommand("delete", body);

// Ends every later request of this page, once it has been replaced by another
// that shows another board.
export function retirePage(error = Object.assign(new Error("switched"), { status: 409, code: "stale_profile" })) {
  retired ??= error;
  pageLifetime.abort();
}
