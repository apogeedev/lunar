import { button, el } from "./dom.js";

const MODES = [
  { value: "auto", label: "Auto", help: "The runtime asks when an action needs your approval." },
  { value: "yolo", label: "YOLO", help: "Permits runtime actions without the usual approval prompts." },
];

export const PICK_ERRORS = {
  folder_unavailable: "That folder can’t be opened. Check that it exists and that you can read it.",
  picker_busy: "A folder chooser is already open.",
  picker_unsupported: "Choosing a folder needs macOS.",
};

// Settings > Folders. `source` is liveFolders from adapter.js; `repaint` redraws
// the dialog with panel() when this section is showing.
export function createFolders({ source, repaint }) {
  let settings = null; // the last settings read
  let permissionMode = null; // as last read or acknowledged; null is unknown
  let loadFailed = false;
  let notice = "";
  let picking = false;
  let saving = false;
  let loads = 0;

  async function load() {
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
  async function change(work, message) {
    notice = "";
    repaint();
    try {
      await work();
    } catch (error) {
      console.error(error);
      notice = message(error);
    }
    await load();
  }

  async function add() {
    if (picking) return;
    picking = true;
    await change(() => source.pick(), (error) => PICK_ERRORS[error.code] ?? "Couldn’t add that folder. Try again.");
    picking = false;
    repaint();
  }

  // Always writes, even the mode already shown: another window or process may
  // have changed it since. The acknowledgement updates the display without
  // waiting for the reread, and outdates any read still in flight.
  async function setMode(mode) {
    if (saving) return;
    saving = true;
    await change(async () => {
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
    const text = el("div", { class: "folder-text" },
      el("h4", {}, folder.name),
      el("p", { class: "folder-path mono" }, folder.path));
    if (!folder.available) text.append(el("p", { class: "runtime-note" }, "Unavailable: missing or can’t be read."));
    return el("li", { class: "folder-row", "data-id": String(folder.id) }, text,
      button("Remove", { "aria-label": `Remove ${folder.name}`, "data-focus": `remove:${folder.id}` },
        () => change(() => source.remove(folder.id), () => "Couldn’t remove that folder. Try again.")));
  }

  function panel() {
    const section = el("section", { id: "folders", "aria-labelledby": "folders-anchor" });
    const add_ = button("Add repo…", { "data-focus": "add-folder" }, add);
    if (picking) add_.setAttribute("aria-disabled", "true");
    section.append(
      el("div", { class: "runtimes-head" },
        el("h3", { id: "folders-anchor", tabindex: "-1", "data-anchor": "", "data-focus": "anchor" }, "Folders"), add_),
      el("p", { class: "runtimes-intro" }, "Agents work in these folders. Removing one only forgets it here; its files stay."),
      el("p", { class: "settings-notice", role: "status" },
        notice || (loadFailed ? "Couldn’t load your folders and permission mode. Reopen this section to try again." : "")),
    );
    if (!settings) {
      if (!loadFailed) section.append(el("p", {}, "Loading…"));
    } else {
      section.append(settings.folders.length
        ? el("ul", { class: "folder-rows" }, ...settings.folders.map(row))
        : el("p", {}, "No folders yet."));
    }
    // Shown even when the settings can't be read, so Auto can always be restored.
    const options = MODES.map((m) => {
      const node = button(m.label, { "aria-pressed": String(permissionMode === m.value), "aria-describedby": `mode-help-${m.value}`, "data-focus": `mode:${m.value}` }, () => setMode(m.value));
      if (saving) node.setAttribute("aria-disabled", "true");
      return node;
    });
    section.append(
      el("h3", { id: "mode-title", class: "mode-title" }, "Permission mode"),
      el("div", { class: "mode-options", role: "group", "aria-labelledby": "mode-title" }, ...options),
      ...MODES.map((m) => el("p", { id: `mode-help-${m.value}` }, `${m.label}: ${m.help}`)),
      el("p", { class: "runtimes-intro" }, "Applies to agents started from now on, in every runtime. A runtime’s folder trust prompt always waits for your decision."),
    );
    return section;
  }

  return { load, panel, reset: () => { notice = ""; } };
}
