import { ARROW, button, el, icon } from "./dom.js";
import { createRemoteMachines } from "./remote-machines.js";
import { holdBusy } from "./platform.js";
import { machineName } from "./remote-dialog.js";

const MODES = [{ value: "auto", label: "Auto" }, { value: "yolo", label: "YOLO" }];

const FOLDER = "M2 4.5c0-.6.4-1 1-1h3.2l1.4 1.5H13c.6 0 1 .4 1 1V12c0 .6-.4 1-1 1H3c-.6 0-1-.4-1-1z";
export const REFRESH = "M13 8a5 5 0 1 1-1.5-3.6M13 2.5v3h-3";
const PLUS = "M8 3v10M3 8h10";
export const CROSS = "M4.5 4.5l7 7M11.5 4.5l-7 7";

export const PICK_ERRORS = {
  folder_unavailable: "That folder can’t be opened. Check that it exists and that you can read it.",
  picker_busy: "A folder chooser is already open.",
  picker_unsupported: "Choosing a folder needs macOS.",
};

// What /api/settings holds: the folders, shown by panel() in Settings > Targets,
// and the permission mode, shown by modeRow() in Settings > Runtimes. One read
// covers both. `source` is liveFolders from adapter.js; `repaint` redraws the
// dialog.
export function createFolders({ source, remoteAdd, remoteRuntimes, repaint }) {
  let settings = null; // the last settings read
  let permissionMode = null; // as last read or acknowledged; null is unknown
  let loadFailed = false;
  const notices = { folders: "", mode: "" }; // by the section part that shows it
  let picking = false;
  let saving = false;
  let loads = 0;
  const expanded = new Set();
  const machines = remoteRuntimes ? createRemoteMachines(remoteRuntimes, repaint) : null;
  remoteRuntimes?.subscribe(repaint);

  async function load() {
    remoteRuntimes?.load();
    const mine = ++loads;
    let next, failed = false;
    try {
      next = await source.load();
    } catch (error) {
      console.error(error);
      failed = true;
    }
    if (mine !== loads) return; // a newer read owns the result
    loadFailed = failed;
    if (!failed) {
      settings = next;
      permissionMode = next.permissionMode;
    }
    repaint();
  }

  // Runs one change, then rereads what the server holds.
  async function change(part, work, message) {
    notices[part] = "";
    repaint();
    try {
      await work();
    } catch (error) {
      console.error(error);
      notices[part] = message(error);
    }
    await load();
  }

  async function add() {
    if (picking) return;
    picking = true;
    const release = holdBusy("The folder chooser");
    try {
      await change("folders", () => source.pick(), (error) => PICK_ERRORS[error.code] ?? "Couldn’t add that folder. Try again.");
    } finally {
      release();
      picking = false;
    }
    repaint();
  }

  // Always writes, even the mode already shown: another window or process may
  // have changed it since. The acknowledgement updates the display without
  // waiting for the reread, and outdates any read still in flight.
  async function setMode(mode) {
    if (saving) return;
    saving = true;
    await change("mode", async () => {
      let written = false;
      try {
        await source.setPermissionMode(mode);
        written = true;
      } finally {
        loads++;
        permissionMode = written ? mode : null; // a failed write may still have landed
        saving = false;
        repaint();
      }
    }, () => "Couldn’t change the permission mode. Try again.");
  }

  function row(folder) {
    const path = el("p", { class: "folder-path mono" }, folder.path);
    if (!folder.available) path.prepend(el("span", { class: "folder-missing" }, "missing"), " · ");
    const remove = button(icon(CROSS, 12, 1.6, { "stroke-linecap": "round" }),
      { class: "folder-remove", "aria-label": `Remove ${folder.name}`, title: "Remove", "data-focus": `remove:${folder.id}` },
      () => change("folders", () => source.remove(folder.id), () => "Couldn’t remove that folder. Try again."));
    return el("li", { class: `folder-row${folder.available ? "" : " missing"}`, "data-id": String(folder.id) },
      icon(FOLDER, 15, 1.4, { "stroke-linejoin": "round" }),
      el("div", { class: "folder-text" }, el("h3", {}, folder.name), path),
      remove);
  }

  function remoteRow(machine) {
    const { id, label, readiness } = machine;
    const open = expanded.has(id);
    const detailsId = `settings-remote-${id}`;
    const waiting = remoteRuntimes.refreshing(id) || machine.availability === "checking" || readiness.checking;
    const problem = machine.error ?? machine.problem;
    const status = machine.uninstall === "done" ? "Relay uninstalled"
      : machine.uninstall === "pending" ? "Relay cleanup unconfirmed"
      : machine.relay.state === "updating" ? "Updating relay…"
      : machine.relay.state === "recovery_required" ? "Relay recovery required"
      : waiting ? "Checking…"
      : problem ? (machine.error ? "Needs attention" : machine.status)
      : readiness.problem ? "Needs attention" : machine.status;
    const toggle = button(icon(ARROW, 12, 1.6), {
      class: "remote-machine-toggle", "aria-expanded": String(open), "aria-controls": detailsId,
      "data-focus": detailsId,
    }, () => {
      if (expanded.has(id)) expanded.delete(id);
      else {
        expanded.add(id);
        if (machine.consent.relay) remoteRuntimes.read(id);
      }
      repaint();
    });
    toggle.append(el("span", {}, label));
    const retryUpgrade = ["restored", "recovery_required"].includes(machine.relay.state);
    const refreshLabel = retryUpgrade ? `Retry relay upgrade for ${label}` : `Refresh connection for ${label}`;
    const canRefresh = machine.consent.relay && !remoteRuntimes.refreshing(id);
    const refresh = button(icon(REFRESH, 16, 1.6, { "stroke-linecap": "round", "stroke-linejoin": "round" }), {
      class: "icon-button remote-machine-refresh", "aria-label": refreshLabel, title: refreshLabel,
      "aria-disabled": String(!canRefresh), "data-focus": `remote:${id}:refresh`,
    }, () => { if (canRefresh) remoteRuntimes.refresh(id); });
    const managementError = machines.error(id);
    const lastCheck = machine.lastCheck === null ? "Not checked yet"
      : el("time", { datetime: new Date(machine.lastCheck).toISOString() }, new Date(machine.lastCheck).toLocaleString());
    const metadata = [
      ["SSH destination", machineName(machine)],
      ["Linux architecture", machine.arch || "Unknown"],
      [machine.connected ? "Running Lunar relay" : "Last observed Lunar relay", machine.relay.running || "Unknown"],
      ...(machine.relay.expected ? [["Bundled Lunar relay", machine.relay.expected]] : []),
      ["Last check", lastCheck],
    ];
    return el("li", { class: "remote-folder-row", "data-id": id },
      el("div", { class: "remote-machine-head" }, toggle,
        el("span", { class: "remote-machine-status", role: "status" }, status), refresh, machines.actions(machine)),
      ...(machine.relay.notice ? [el("p", { class: "settings-intro", role: "status" }, machine.relay.notice)] : []),
      el("p", { class: "settings-notice", role: "status" }, managementError?.message ?? ""),
      el("div", { class: "remote-machine-details", id: detailsId, ...(open ? {} : { hidden: "" }) }, ...(open ? [
        el("dl", { class: "remote-plan" }, ...metadata.flatMap(([key, value]) => [el("dt", {}, key), el("dd", {}, value)])),
        el("p", { class: "settings-notice", role: "status" }, problem?.message ?? ""),
        ...(problem?.command ? [el("code", { class: "remote-command" }, problem.command)] : []),
        el("h4", {}, "Working directories"),
        machine.folders.length ? el("ul", { class: "remote-directories", "aria-label": "Directories on this machine" },
          ...machine.folders.map((folder) => el("li", { "data-id": folder.id },
            el("span", { class: "mono" }, folder.path), machines.forgetFolder(machine, folder))))
          : el("p", { class: "settings-intro" }, "No folders on this machine."),
        button("Add folder on this machine…", { class: "section-button", "data-focus": `remote:${id}:add-folder` },
          (event) => remoteAdd.open(event.currentTarget, machine)),
        ...(machine.consent.relay ? [remoteRuntimes.panel(machine, { showCheck: false })] : []),
      ] : [])));
  }

  function panel() {
    const add_ = button("Add folder…", { class: "section-button", "data-focus": "add-folder" }, add);
    add_.prepend(icon(PLUS, 11, 1.7, { "stroke-linecap": "round" }));
    if (picking) add_.setAttribute("aria-disabled", "true");
    const local = settings?.folders.length
      ? el("ul", { class: "folder-rows", "aria-label": "Registered folders" }, ...settings.folders.map(row))
      : el("p", { class: "settings-intro" }, settings ? "No folders yet." : loadFailed ? "" : "Loading…");
    const remote = remoteRuntimes?.snapshot();
    return el("section", { id: "targets", "aria-labelledby": "targets-anchor" },
      el("div", { class: "section-head" },
        el("h2", { id: "targets-anchor", tabindex: "-1", "data-anchor": "", "data-focus": "targets-anchor" }, "Targets"), add_),
      el("p", { class: "settings-notice", role: "status" },
        notices.folders || (loadFailed ? "Couldn’t load your folders. Reopen Settings to try again." : "")),
      local,
      ...(remoteAdd && remote ? [el("div", { class: "remote-machines" },
        el("div", { class: "section-head" }, el("h3", {}, "Remote machines"),
          button("Add remote target…", { class: "section-button", "data-focus": "add-remote" },
            (event) => remoteAdd.open(event.currentTarget))),
        el("p", { class: "settings-notice", role: "status" }, remote.error?.message ?? ""),
        el("p", { class: "settings-intro", role: "status" }, machines.notice()),
        remote.machines.length ? el("ul", { class: "remote-folder-rows", "aria-label": "SSH machines" }, ...remote.machines.map(remoteRow))
          : el("p", { class: "settings-intro" }, remote.status === "ready" ? "No remote machines yet." : ""),
      )] : []));
  }

  // Shown even when the settings can't be read, so Auto can always be restored.
  function modeRow() {
    const options = MODES.map((m) => {
      const node = button(m.label, { class: m.value, "aria-pressed": String(permissionMode === m.value), "data-focus": `mode:${m.value}` }, () => setMode(m.value));
      if (saving) node.setAttribute("aria-disabled", "true");
      return node;
    });
    return el("div", { class: "mode" },
      el("div", { class: "mode-row" },
        el("div", {},
          el("h3", { id: "mode-title" }, "Permission mode"),
          el("p", { class: "mono" }, "For agents started from now on")),
        el("div", { class: "segments", role: "group", "aria-labelledby": "mode-title" }, ...options)),
      el("p", { class: "settings-notice", role: "status" },
        notices.mode || (loadFailed && !permissionMode ? "Couldn’t load the permission mode. Choose one to set it." : "")));
  }

  return {
    load,
    panel,
    modeRow,
    count: () => settings ? settings.folders.length + (remoteRuntimes?.snapshot().machines.length ?? 0) : null,
    reset() {
      notices.folders = notices.mode = "";
      expanded.clear();
      machines?.reset();
    },
  };
}
