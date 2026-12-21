import { liveRemote } from "./adapter.js";
import { button, el } from "./dom.js";
import { holdBusy } from "./platform.js";
import { describeError } from "./remote-model.js";

export function createRemoteMachines(runtimes, client = liveRemote) {
  let notice = "";
  let working = false;
  const openMenus = new Set();

  function confirm(label, message) {
    const opener = document.activeElement;
    const dialog = el("dialog", { class: "remote-add", "aria-label": label });
    const cancel = button("Cancel", {}, () => dialog.close());
    const accept = button(label, { class: "primary" }, () => dialog.close("confirmed"));
    dialog.append(el("div", { class: "dialog-strip" }, el("h2", {}, label)),
      el("div", { class: "dialog-body" }, el("p", {}, message),
        el("div", { class: "remote-actions" }, cancel, accept)));
    document.body.append(dialog);
    dialog.showModal();
    cancel.focus();
    return new Promise((resolve) => dialog.addEventListener("close", () => {
      dialog.remove();
      opener?.focus();
      resolve(dialog.returnValue === "confirmed");
    }, { once: true }));
  }

  async function act(machine, action) {
    if (working) return;
    working = true;
    const release = holdBusy("Remote machine management");
    try {
      if (await action()) await runtimes.load();
    } catch (error) {
      notice = describeError(error, machine.destination)?.message ?? "";
      await runtimes.load();
    } finally {
      working = false;
      release();
    }
  }

  function actions(machine) {
    const name = machine.label || machine.destination;
    const folderAction = (folder) => async () => {
      if (await confirm("Forget folder", `Remove ${folder.path} from Lunar? The folder stays on the machine.`)) {
        await client.forgetFolder(machine.id, folder.id);
        notice = "Folder forgotten.";
        return true;
      }
    };
    const uninstall = async () => {
      if (await confirm("Uninstall Lunar relay",
        `Remove this profile’s relay state on ${name}? Lunar requires the original SSH machine and will refuse if there is active or unsynced work. Saved folders and local history are kept.`)) {
        await client.uninstall(machine.id, machine.uninstallToken);
        notice = "Lunar relay uninstalled for this profile.";
        return true;
      }
    };
    const forgetMachine = async () => {
      if (!await confirm("Forget machine", `Remove ${name} and its folder associations from Lunar? The relay and folders stay on the machine.`)) return;
      try {
        await client.remove(machine.id);
      } catch (error) {
        if (error.code !== "orphan_cleanup_pending") throw error;
        if (!await confirm("Abandon cleanup and forget machine",
          "Lunar will stop trying to clean up orphaned sessions. They may still be running on the machine.")) return;
        await client.abandonCleanup(machine.id);
      }
      notice = "Machine forgotten.";
      return true;
    };
    const summary = el("summary", { "aria-label": `Actions for ${name}`, "data-focus": `remote:${machine.id}` }, "⋯");
    const actions = el("details", { class: "remote-machine-actions",
      ...(openMenus.has(machine.id) ? { open: "" } : {}) }, summary);
    summary.addEventListener("click", () => {
      if (actions.open) openMenus.delete(machine.id);
      else openMenus.add(machine.id);
    });
    const item = (label, action) => button(label, { class: "section-button" }, () => {
      act(machine, action);
    });
    const canUninstall = machine.consent.relay || machine.uninstall === "pending";
    const canRefresh = machine.consent.relay;
    actions.append(el("div", { class: "remote-actions" },
      ...(machine.folders).map((folder) => item(`Forget ${folder.label || folder.path}…`, folderAction(folder))),
      ...(canRefresh ? [item("Refresh connection", async () => {
        const result = await runtimes.refresh(machine.id);
        notice = result.error?.message ?? "";
        return true;
      })] : []),
      ...(canUninstall ? [item("Uninstall Lunar relay…", uninstall)] : []),
      item("Forget machine…", forgetMachine)));
    return actions;
  }

  function status(machine) {
    if (!machine.uninstall) return [];
    return [el("p", {}, machine.uninstall === "done" ? "Relay uninstalled" : "Uninstall needs confirmation of cleanup")];
  }

  return {
    actions,
    status,
    notices: () => notice ? [el("p", { class: "settings-notice", role: "status" }, notice)] : [],
    reset: () => { notice = ""; openMenus.clear(); },
  };
}
