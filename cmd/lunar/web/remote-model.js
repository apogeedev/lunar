// What the page says about directories on SSH machines: where a machine and its
// runtimes stand, the words for a failure, and whether an agent can be launched.
// No DOM, so it is unit tested in node. remote-targets.js keeps the state, and
// docs/SSH_PAGE_CLIENT.md describes both.

// A launch target is one of
//   { kind: "local", folderId: 3 }
//   { kind: "remote", machine: "m…", target: "t…" }
// The two never stand in for each other. Returns null for anything else, such as
// a stored value of another shape.
export function normalizeTarget(value) {
  if (value?.kind === "local" && Number.isInteger(value.folderId)) return { kind: "local", folderId: value.folderId };
  const id = (text) => typeof text === "string" && text !== "";
  if (value?.kind === "remote" && id(value.machine) && id(value.target)) {
    return { kind: "remote", machine: value.machine, target: value.target };
  }
  return null;
}

export const sameTarget = (a, b) => JSON.stringify(normalizeTarget(a)) === JSON.stringify(normalizeTarget(b));

// ---- Failures ----

// The words for each problem code of docs/SSH_SETUP_API.md. The server's `detail`
// can quote ssh, so neither it nor any other text of the server is shown.
const PROBLEMS = {
  ssh_missing: "OpenSSH isn’t installed on this computer. Install it, then try again.",
  unknown_host_key: "This computer doesn’t know the machine yet. Connect once in a terminal and check its host key.",
  changed_host_key: "The machine’s host key has changed. Find out why before you connect again.",
  authentication: "The machine didn’t accept the sign-in. Connect once in a terminal, then try again.",
  ssh: "SSH couldn’t connect. Try the connection in a terminal.",
  remote: "The machine didn’t answer as expected. Try the connection in a terminal.",
  dns: "The machine’s name couldn’t be found. Check the name and your network.",
  timeout: "The machine didn’t answer in time. Check your network, then try again.",
  unreachable: "The machine can’t be reached. Check that it’s on and your network works.",
  unsupported_platform: "Lunar can’t run agents on this machine. It needs Linux on a 64-bit Intel or ARM processor.",
  identity_changed: "This destination now leads to another machine or account. Review it before you go on.",
  not_authorized: "Lunar isn’t allowed to use this machine yet. Review it to go on.",
  assets: "Part of Lunar is missing. Install Lunar again.",
  disk_full: "The machine’s disk is full. Free some space, then try again.",
  permission: "Your account can’t write Lunar’s files on the machine. Correct the permissions, then try again.",
  noexec: "The machine doesn’t allow programs to run from your home directory.",
  unsafe_path: "Lunar’s directory on the machine isn’t safe to use. Check who owns it and who can write to it.",
  incompatible: "The machine runs another version of Lunar’s relay.",
  recovery_required: "Lunar couldn’t confirm the relay’s recovery. Refresh the connection to check again.",
  transfer: "Lunar’s relay couldn’t be copied to the machine. Try again.",
  start: "Lunar’s relay couldn’t start on the machine. Try again.",
  install: "Lunar’s relay couldn’t be installed on the machine. Try again.",
  connection_lost: "The connection was lost. Try again.",
  machine_changed: "The machine was changed elsewhere meanwhile. Try again.",
  internal: "Something went wrong in Lunar. Try again.",
  directory_absent: "There’s no such directory on the machine. Lunar doesn’t create one.",
  directory_not_directory: "That isn’t a directory. Choose the directory to work in.",
  directory_inaccessible: "Your account on the machine can’t open that directory.",
  directory_invalid: "Lunar can’t use a directory of that name.",
  relay_outdated: "An older Lunar relay is still at work there. End its conversations, then refresh.",
  check_timeout: "The machine took too long to answer. Try again.",
  check_failed: "The machine couldn’t be checked. Try again.",
  plan_changed: "The machine changed since this was planned. Plan it again.",
  change_busy: "This tool is being changed on the machine already. Try again later.",
  change_failed: "The change failed on the machine.",
  change_timeout: "The change took too long on the machine.",
  change_not_found: "The change ran, but the tool wasn’t found afterwards.",
  change_outdated: "The change ran, but the tool is still too old.",
  change_interrupted: "The change was interrupted. Check the machine, then plan it again.",
  change_unknown: "Lunar couldn’t find out what became of the change. Check the machine before you try again.",
  change_unverified: "The change ran, but its result couldn’t be checked. Check the machine.",
  signin_busy: "An earlier sign-in is still ending on the machine. Try again in a minute.",
  signin_failed: "The relay couldn’t start sign-in. Try again.",
  signin_refused: "Lunar couldn’t show the sign-in step. Use the runtime’s sign-in in a terminal on the machine.",
};

// The words for the error codes of the routes.
const ERRORS = {
  setup_not_found: ["This setup has ended. Start it again.", "restart"],
  machine_not_found: ["This machine is no longer in Lunar.", "choose_target"],
  target_not_found: ["This directory is no longer in Lunar.", "choose_target"],
  confirmation_invalid: ["That confirmation no longer counts. Review the machine again.", "restart"],
  confirmation_expired: ["The confirmation has expired. Start again.", "restart"],
  relay_consent_required: ["Lunar needs your agreement to use this machine.", "authorize"],
  board_trust_required: ["Agents there need your trust with this board first.", "authorize"],
  setup_in_progress: ["This machine is being set up already.", "wait"],
  machine_busy: ["An agent is still running on this machine. End it first.", "wait"],
  machine_maintenance: ["Machine maintenance is in progress. Try again shortly.", "retry"],
  orphan_cleanup_pending: ["Lunar is still trying to stop an orphaned session.", "wait"],
  uninstall_cleanup_pending: ["Lunar still has remote cleanup to finish. Let it reconnect and try again.", "wait"],
  uninstall_busy: ["The relay has active work, another controller, or unsynced history. Let it finish and try again.", "retry"],
  uninstall_unsafe: ["Lunar couldn’t verify ownership of the relay’s files. Check the relay state on the original machine.", "review"],
  uninstall_unavailable: ["The installed relay can’t uninstall itself. Refresh the machine to update Lunar’s relay, then try again.", "refresh"],
  uninstall_incomplete: ["Lunar couldn’t confirm cleanup. Reconnect to the original machine and retry uninstall.", "retry"],
  change_not_found: ["This change has ended. Check the machine.", "check"],
  change_in_progress: ["This tool is being changed already.", "wait"],
  signin_not_found: ["This sign-in has ended. Start it again.", "restart"],
  conflict: ["The sign-in has moved on. Check what it asks for now.", "retry"],
  tool_not_ready: ["The machine isn’t set up to run agents yet. Check it again.", "check"],
  runtime_not_ready: ["This runtime isn’t ready on the machine. Check it again.", "check"],
  model_not_offered: ["The machine doesn’t offer that model or effort. Choose another.", "choose_model"],
  remote_unreachable: ["The machine can’t be reached. Check the connection, then refresh.", "refresh"],
  remote_machine_changed: ["This SSH target now leads to another machine. Review it first.", "authorize"],
  remote_relay_unsupported: ["An older Lunar relay is still at work there. End its conversations, then refresh.", "finish_conversations"],
  relay_updating: ["Lunar is updating the relay. New sessions and conversation controls resume after it reconnects.", "wait"],
  recovery_required: [PROBLEMS.recovery_required, "refresh"],
  remote_directory_unavailable: ["That directory can’t be used on the machine. Choose another.", "choose_target"],
  remote_launch_unavailable: ["Agents can’t be started on this machine from here.", "choose_target"],
  shutting_down: ["Lunar is quitting.", "wait"],
  stale_profile: ["Another profile is open now.", "wait"],
  timeout: ["The machine took too long to answer. Try again.", "retry"],
};

const INPUT = {
  invalid_destination: {
    empty: "Enter an SSH alias or user@hostname.",
    too_long: "That SSH target is too long.",
    whitespace: "An SSH target can’t contain spaces.",
    option: "An SSH target can’t start with a dash. Put options in your SSH configuration.",
    "": "Enter an SSH alias or user@hostname, without options.",
  },
  invalid_directory: {
    empty: "Enter a directory on the machine.",
    too_long: "That directory’s path is too long.",
    other_home: "Use ~/ for your own home directory, or a full path.",
    "": "Enter a full path, or one that starts with ~/.",
  },
};

// A failure to show: { code, message, remedy, retry, command? }. `remedy` is what
// to offer, as in docs/SSH_SETUP_API.md, or one of check, refresh, restart, wait,
// choose_target and choose_model. `command` is what to run in a terminal.
const failure = (code, message, remedy, retry = false) => ({ code, message, remedy, retry });

// Words for a `problem` of the API, or null for none.
export function describeProblem(problem, destination = "") {
  if (!problem) return null;
  const code = Object.hasOwn(PROBLEMS, problem.code) ? problem.code : "unknown";
  let message = PROBLEMS[code] ?? "Something went wrong with this machine. Try again.";
  if (code === "incompatible" && problem.remedy === "update_lunar") message = "The machine runs a newer Lunar relay. Update this Lunar.";
  if (code === "incompatible" && problem.remedy === "finish_conversations") message = PROBLEMS.relay_outdated;
  const out = failure(code, message, problem.remedy || "retry", problem.retry === true);
  if (out.remedy === "open_terminal" && destination) out.command = `ssh ${destination}`;
  return out;
}

// Words for an error thrown by the client in adapter.js, or null for a request
// that was cancelled.
export function describeError(error, destination = "") {
  if (error?.name === "AbortError") return null;
  if (error?.problem) return describeProblem(error.problem, destination);
  const input = INPUT[error?.code];
  if (input) return failure(error.code, input[error.reason] ?? input[""], error.code === "invalid_directory" ? "edit_directory" : "choose_machine");
  if (Object.hasOwn(ERRORS, error?.code ?? "")) {
    const [message, remedy] = ERRORS[error.code];
    return failure(error.code, message, remedy, remedy === "retry");
  }
  // Another code of the server is not known here, and its text is not shown.
  if (error?.code === "identity_changed") return describeProblem({ code: error.code, remedy: "authorize" }, destination);
  if (Object.hasOwn(PROBLEMS, error?.code ?? "")) return describeProblem({ code: error.code }, destination);
  return failure("unknown", "Lunar couldn’t do that. Try again.", "retry", true);
}

// ---- Machines ----

const AVAILABILITY = {
  probing: "checking",
  never_checked: "never_checked",
  reachable: "online",
  disconnected: "offline",
  unsupported: "unavailable",
  action_needed: "action_needed",
};

export const AVAILABILITY_LABELS = {
  checking: "Checking…",
  never_checked: "Not checked yet",
  online: "Online",
  offline: "Offline",
  unavailable: "Not supported",
  action_needed: "Needs attention",
};

// The time of an API date in milliseconds, or null.
const time = (text) => { const at = Date.parse(text ?? ""); return Number.isNaN(at) ? null : at; };

const UPGRADE_REASONS = {
  handover_busy: "The relay was busy when asked to switch builds.",
  handover_legacy_busy: "This older relay can switch after its conversations finish. Let them finish, then refresh.",
  handover_unsupported: "This older relay must exit after its conversations finish and it becomes idle. Refresh after it exits.",
  handover_unconfirmed: "Lunar could not confirm that the relay agreed to switch builds.",
  handover_incompatible: "The running relay’s state format can’t be safely transferred to this build.",
  build_still_differs: "The supervisor still reported a different build after handover.",
};

function relayDiagnostics(machine) {
  const running = machine.relayBuild ?? "";
  const expected = machine.expectedRelayBuild ?? "";
  let length = 12;
  if (running && expected && running !== expected) {
    while (running.slice(0, length) === expected.slice(0, length)) length++;
  }
  const identity = (version, build) => [version, build && build.slice(0, length)].filter(Boolean).join(" · ");
  const pending = machine.upgradePending === true;
  const state = machine.upgradeState ?? (pending ? "deferred" : "");
  const message = state === "updating" ? ERRORS.relay_updating[0]
    : state === "recovery_required" ? ERRORS.recovery_required[0]
    : state === "restored" && machine.connected ? "The previous relay was restored. New sessions use that build. Retry the upgrade when ready."
    : "";
  const reason = Object.hasOwn(UPGRADE_REASONS, machine.upgradeReason) ? UPGRADE_REASONS[machine.upgradeReason] : "";
  const impact = machine.connected === true
    ? "New sessions on this connection use the running relay build."
    : "Refresh to check which build will handle new sessions.";
  return {
    running: identity(machine.relayVersion, running),
    expected: identity(machine.expectedRelayVersion, expected),
    state,
    notice: message || (pending ? [
      machine.connected === true ? "Relay upgrade pending." : "A relay upgrade was pending at the last successful connection.",
      reason, impact,
    ].filter(Boolean).join(" ") : ""),
  };
}

// A machine of GET /api/ssh/machines as the page shows it. `refreshing` is
// whether this page is asking it now, and `error` why the last request failed.
export function describeMachine(machine, { refreshing = false, error = null } = {}) {
  const availability = refreshing ? "checking" : AVAILABILITY[machine.state] ?? "never_checked";
  return {
    id: machine.id,
    destination: machine.destination,
    label: machine.label || machine.destination,
    canonical: machine.canonical ?? null,
    availability,
    status: AVAILABILITY_LABELS[availability],
    connected: machine.connected === true,
    lastCheck: time(machine.lastCheck),
    arch: machine.arch ?? "",
    relayVersion: machine.relayVersion ?? "",
    relay: relayDiagnostics(machine),
    nextRetry: time(machine.nextRetry),
    problem: describeProblem(machine.problem, machine.destination),
    error,
    consent: { relay: machine.consent?.relay?.granted === true, board: machine.consent?.board?.granted === true },
    launch: { allowed: machine.launch?.allowed === true, reason: machine.launch?.reason ?? "" },
    uninstall: machine.uninstall,
    uninstallToken: machine.uninstallToken,
    folders: (machine.targets ?? []).filter((t) => !t.removed)
      .map((t) => ({ id: t.id, machine: machine.id, path: t.path, original: t.original, label: t.label || t.path })),
  };
}

// ---- Runtimes ----

const KNOWN = {
  tools: [{ id: "tmux", name: "tmux" }],
  runtimes: [{ id: "claude", name: "Claude Code" }, { id: "codex", name: "Codex" }, { id: "opencode", name: "OpenCode" }],
};
const TOOL_NAMES = Object.fromEntries([...KNOWN.tools, ...KNOWN.runtimes].map(({ id, name }) => [id, name]));
const CHANGEABLE = ["tmux", "claude", "codex", "opencode"]; // what /changes accepts

const VERSION_NUMBER = "(0|[1-9][0-9]*)";
const PRERELEASE_ID = "(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)";
const VERSION_TOKEN = new RegExp(
  `^v?${VERSION_NUMBER}\\.${VERSION_NUMBER}\\.${VERSION_NUMBER}` +
  `(?:-(${PRERELEASE_ID}(?:\\.${PRERELEASE_ID})*))?(?:\\+[0-9A-Za-z-]+(?:\\.[0-9A-Za-z-]+)*)?$`,
);
const MAX_UINT64 = (1n << 64n) - 1n;
const order = (a, b) => a < b ? -1 : a > b ? 1 : 0;

function versionNumber(value) {
  if (!/^[0-9]+$/.test(value) || value.length > 20) return null;
  const number = BigInt(value);
  return number <= MAX_UINT64 ? number : null;
}

function parseVersion(value) {
  // Match the first version-like token, as in internal/runtimes/version.go.
  const token = typeof value === "string" && value.split(/\s+/).find((part) => /^v?[0-9]/.test(part));
  const match = token && VERSION_TOKEN.exec(token);
  if (!match) return null;
  const core = match.slice(1, 4).map(versionNumber);
  return core.includes(null) ? null : { core, pre: match[4]?.split(".") ?? [] };
}

export function compareVersions(left, right) {
  const a = parseVersion(left);
  const b = parseVersion(right);
  if (!a || !b) return null;
  for (let i = 0; i < a.core.length; i++) {
    const compared = order(a.core[i], b.core[i]);
    if (compared) return compared;
  }
  if (!a.pre.length || !b.pre.length) return order(!a.pre.length, !b.pre.length);
  for (let i = 0; i < Math.min(a.pre.length, b.pre.length); i++) {
    const an = versionNumber(a.pre[i]);
    const bn = versionNumber(b.pre[i]);
    const compared = an !== null && bn !== null ? order(an, bn)
      : an !== null ? -1 : bn !== null ? 1 : order(a.pre[i], b.pre[i]);
    if (compared) return compared;
  }
  return order(a.pre.length, b.pre.length);
}

// A null map means the first local check is still pending. An empty map means
// it finished without any versions to compare.
export function remoteUpdateLabel(row, localVersions) {
  if (!CHANGEABLE.includes(row.id)) return "";
  if (row.state === "outdated") return "Update";
  if (row.id === "tmux" || !localVersions || !["ready", "signed_out"].includes(row.state)) return "";
  const compared = compareVersions(row.version, localVersions.get(row.id));
  if (compared === null) return "Check and update";
  return compared < 0 ? "Update" : "";
}

const READINESS = {
  never_checked: "Not checked yet",
  checking: "Checking…",
  missing: "Not installed",
  outdated: "Update required",
  timeout: "Check timed out",
  unknown: "Couldn’t check",
  signed_out: "Signed out",
  unsupported: "Not supported",
  ready: "Ready",
};

function rowMessage(row, name) {
  switch (row.state) {
    case "missing": return `${name} isn’t installed on this machine.`;
    case "outdated": return row.floor ? `${name} is too old there. Lunar needs ${row.floor} or later.` : `${name} is too old there.`;
    case "signed_out": return `${name} isn’t signed in on this machine.`;
    case "timeout": return `${name} didn’t answer in time.`;
    case "unsupported":
      return row.reason === "not_served" ? `Lunar can’t run ${name} on SSH machines yet.` : `The ${name} on this machine lacks something Lunar needs.`;
    case "unknown":
      if (row.reason === "interpreter_missing") return `${name} needs ${row.interpreter || "a program"}, which wasn’t found on this machine.`;
      if (row.reason === "environment") return "What agents get on this machine couldn’t be read.";
      return `${name} couldn’t be checked.`;
    default: return "";
  }
}

const ACTIONS = { missing: "install", outdated: "update", signed_out: "sign_in", timeout: "check", unknown: "check", never_checked: "check" };

// The models in the shape of /api/runtimes that launch-model.js modelGroups()
// takes, grouped by provider.
function remoteModels(row) {
  const names = new Map((row.auth?.providers ?? []).map((p) => [p.id, p.name || p.id]));
  const groups = new Map();
  for (const m of row.models?.items ?? []) {
    const id = m.provider ?? "";
    if (!groups.has(id)) groups.set(id, { id, provider: names.get(id) ?? id, models: [] });
    groups.get(id).models.push({
      key: m.id, name: m.name || m.id, efforts: m.efforts ?? [],
      ...(m.defaultEffort ? { defaultEffort: m.defaultEffort } : {}),
      ...(m.resolved ? { resolved: m.resolved } : {}),
      ...(m.effortsTruncated ? { effortsTruncated: true } : {}),
      ...(m.free ? { free: true } : {}),
    });
  }
  return { state: row.models?.state ?? "not_checked", truncated: row.models?.truncated === true, groups: [...groups.values()] };
}

function describeTool(row, machine) {
  const name = row.name || TOOL_NAMES[row.id] || row.id;
  const state = Object.hasOwn(READINESS, row.state) ? row.state : "unknown";
  const kind = ACTIONS[state];
  // A tool that Lunar cannot install, such as ps, can only be checked again.
  const offered = (kind === "install" || kind === "update") && !CHANGEABLE.includes(row.id) ? "check" : kind;
  const authStatus = state === "timeout" ? "Sign-in check timed out" : "Sign-in check failed";
  const status = row.reason === "auth" && (state === "timeout" || state === "unknown") ? authStatus : READINESS[state];
  return {
    id: row.id, name, state, status, reason: row.reason ?? "", message: rowMessage({ ...row, state }, name),
    version: row.version ?? "", floor: row.floor ?? "", path: row.path ?? "",
    action: offered ? { kind: offered, machine, tool: row.id } : null,
  };
}

// What is known of a machine's tools and runtimes. `view` is the answer of
// /runtimes, or null before one was read. `checking` is whether this page asks
// now, and `error` why its last request failed.
//
// Every row stands by itself. `state` is "checking" or "never_checked" while
// nothing was found, "failed" when a check found nothing, and else "known"; with
// `current` false the rows are only what was last known.
export function describeReadiness(machine, view, { checking = false, error = null, destination = "" } = {}) {
  const busy = checking || view?.checking === true;
  const problem = error ?? describeProblem(view?.problem, destination);
  const found = view?.found ?? null;
  const state = found ? "known" : busy ? "checking" : problem ? "failed" : "never_checked";
  const blank = { state: busy ? "checking" : problem ? "unknown" : "never_checked" };
  const rows = found ?? { tools: KNOWN.tools.map((r) => ({ ...r, ...blank })), runtimes: KNOWN.runtimes.map((r) => ({ ...r, ...blank })) };
  return {
    machine, state, checking: busy, current: Boolean(found) && view.current === true, checkedAt: time(view?.checkedAt), problem,
    tools: (rows.tools ?? []).map((row) => describeTool(row, machine)),
    runtimes: (rows.runtimes ?? []).map((row) => ({
      ...describeTool(row, machine),
      auth: { state: row.auth?.state ?? "unknown", method: row.auth?.method ?? "", expiresAt: time(row.auth?.expiresAt) },
      models: remoteModels(row),
    })),
  };
}

// ---- Launching ----

function launchTargetBlock(target, machine) {
  const at = normalizeTarget(target);
  if (!at) return failure("no_target", "Choose where the agent works.", "choose_target");
  if (at.kind === "local") return null;
  if (!machine || machine.id !== at.machine) return failure("machine_not_found", ERRORS.machine_not_found[0], "choose_target");
  if (!machine.folders.some((f) => f.id === at.target)) return failure("target_not_found", ERRORS.target_not_found[0], "choose_target");
  if (!machine.launch.allowed) {
    return describeError({ code: machine.launch.reason || "relay_consent_required" }, machine.destination);
  }
  return null;
}

const BLOCKING_TOOL_STATES = ["missing", "outdated", "signed_out", "unsupported"];

// The new-conversation launch can check the connection and unknown tools
// itself. Honor the last definite tool failures even when the catalog is stale.
export function conversationLaunchBlock(target, machine, runtime) {
  const block = launchTargetBlock(target, machine);
  if (block || target.kind === "local") return block;
  const relay = machine.relay?.state;
  if (relay === "updating" || relay === "recovery_required") {
    return describeError({ code: relay === "updating" ? "relay_updating" : relay }, machine.destination);
  }
  const readiness = machine.readiness;
  if (runtime === undefined || readiness?.machine !== machine.id) return null;
  const tmux = readiness.tools.find((tool) => tool.id === "tmux");
  const agent = readiness.runtimes.find((row) => row.id === runtime);
  const row = [tmux, agent].find((row) => BLOCKING_TOOL_STATES.includes(row?.state));
  return row ? failure(row.state, row.message, row.action?.kind ?? "fix_machine") : null;
}

// Why an agent cannot be started on `target`, as a failure to show, or null if
// nothing known here is against it. The server decides again at the launch.
// `machine` and `readiness` are those of the target's machine, or null.
// `choice` is { runtime, model, effort }; without a runtime only the machine and
// the directory are looked at. A local folder has rules of its own, in the
// launcher, and a remote target is never answered with one.
export function launchBlock(target, machine, readiness, choice = {}) {
  const block = launchTargetBlock(target, machine);
  if (block || target.kind === "local") return block;
  switch (machine.availability) {
    case "checking": return failure("checking", "Lunar is checking this machine.", "wait");
    case "never_checked": return failure("never_checked", "This machine hasn’t been checked yet.", "check");
    case "offline": return machine.problem ?? failure("offline", "This machine is offline. Refresh it to try again.", "refresh", true);
    case "unavailable":
    case "action_needed": return machine.problem ?? failure(machine.availability, "This machine can’t be used now. Refresh it to see why.", "refresh");
  }
  if (!choice.runtime) return null;
  if (!readiness || readiness.machine !== machine.id || readiness.state === "never_checked") {
    return failure("never_checked", "The runtimes on this machine haven’t been checked yet.", "check");
  }
  if (readiness.checking) return failure("checking", "Lunar is checking this machine’s runtimes.", "wait");
  if (readiness.problem) return readiness.problem;
  if (!readiness.current) return failure("not_current", "This machine has to be checked again.", "check");
  const wanted = readiness.runtimes.find((r) => r.id === choice.runtime);
  if (!wanted) return failure("runtime_not_ready", "This runtime isn’t available on the machine.", "choose_model");
  for (const row of [...readiness.tools, wanted]) {
    if (row.state !== "ready") return { ...failure(row.state, row.message, row.action?.kind ?? "fix_machine"), action: row.action };
  }
  // An effort needs a model, also when the models are not known.
  if (!choice.model) return choice.effort ? failure("model_not_offered", "Choose a model to set an effort.", "choose_model") : null;
  if (wanted.models.state !== "ready") return null;
  const model = wanted.models.groups.flatMap((g) => g.models).find((m) => m.key === choice.model || m.resolved === choice.model);
  const offered = model ? !choice.effort || model.effortsTruncated || model.efforts.includes(choice.effort) : wanted.models.truncated;
  return offered ? null : failure("model_not_offered", ERRORS.model_not_offered[0], "choose_model");
}
