import { button, el, icon } from "./dom.js";
import { createRemoteMachines } from "./remote-machines.js";
import { holdBusy } from "./platform.js";
import { machineName } from "./remote-runtimes.js";

const MODES = [{ value: "auto", label: "Auto" }, { value: "yolo", label: "YOLO" }];

const FOLDER = "M2 4.5c0-.6.4-1 1-1h3.2l1.4 1.5H13c.6 0 1 .4 1 1V12c0 .6-.4 1-1 1H3c-.6 0-1-.4-1-1z";
const PLUS = "M8 3v10M3 8h10";
export const CROSS = "M4.5 4.5l7 7M11.5 4.5l-7 7";

export const PICK_ERRORS = {
  folder_unavailable: "That folder can’t be opened. Check that it exists and that you can read it.",
  picker_busy: "A folder chooser is already open.",
  picker_unsupported: "Choosing a folder needs macOS.",
};

// What /api/settings holds: the folders, shown by panel() in Settings > Folders,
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
  const machines = remoteRuntimes ? createRemoteMachines(remoteRuntimes) : null;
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
    const open = expanded.has(machine.id);
    const id = `settings-remote-${machine.id}`;
    const toggle = button(machineName(machine), { "aria-expanded": String(open), "aria-controls": id,
      "data-focus": id }, () => {
      if (expanded.delete(machine.id)) repaint();
      else {
        expanded.add(machine.id);
        repaint();
        remoteRuntimes.read(machine.id);
      }
    });
    return el("li", { class: "remote-folder-row", "data-id": machine.id },
      el("div", { class: "remote-machine-head" }, toggle, machines.actions(machine)),
      ...machines.status(machine),
      el("div", { id, ...(open ? {} : { hidden: "" }) }, ...(open ? [
        el("ul", { class: "remote-directories", "aria-label": "Directories on this machine" }, ...machine.folders.map((folder) =>
          el("li", { class: "mono", "data-id": folder.id }, folder.path))),
        ...(!machine.uninstall ? [remoteRuntimes.panel(machine)] : []),
      ] : [])));
  }

  function panel() {
    const add_ = button("Add folder…", { class: "section-button", "data-focus": "add-folder" }, add);
    add_.prepend(icon(PLUS, 11, 1.7, { "stroke-linecap": "round" }));
    if (picking) add_.setAttribute("aria-disabled", "true");
    let body;
    if (settings?.folders.length) body = el("ul", { class: "folder-rows", "aria-label": "Registered folders" }, ...settings.folders.map(row));
    else body = el("p", { class: "settings-intro" }, settings ? "No folders yet." : loadFailed ? "" : "Loading…");
    const remote = remoteRuntimes?.snapshot();
    return el("section", { id: "folders", "aria-labelledby": "folders-anchor" },
      el("div", { class: "section-head" },
        el("h2", { id: "folders-anchor", tabindex: "-1", "data-anchor": "", "data-focus": "folders-anchor" }, "Folders"), add_,
        ...(remoteAdd ? [button("Add remote target…", { class: "section-button", "data-focus": "add-remote" },
          (event) => remoteAdd.open(event.currentTarget))] : [])),
      el("p", { class: "settings-notice", role: "status" },
        notices.folders || (loadFailed ? "Couldn’t load your folders. Reopen Settings to try again." : "")),
      body,
      ...(machines?.notices() ?? []),
      ...(remote?.error ? [el("p", { role: "status" }, remote.error.message)] : []),
      ...(remote?.machines.length ? [el("ul", { class: "remote-folder-rows", "aria-label": "SSH machines" },
        ...remote.machines.map(remoteRow))] : []));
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
    count: () => settings?.folders.length ?? null, // null until the first read
    reset: () => { notices.folders = notices.mode = ""; machines?.reset(); },
  };
}
