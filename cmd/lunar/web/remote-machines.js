import { liveRemote } from "./adapter.js";
import { button, el } from "./dom.js";
import { remoteClose } from "./remote-dialog.js";
import { holdBusy } from "./platform.js";
import { describeError } from "./remote-model.js";

export function createRemoteMachines(runtimes, repaint, client = liveRemote) {
  let notice = "";
  let working = false;
  const errors = new Map();
  const openMenus = new Set();

  function confirm(opener, label, message) {
    const owner = opener?.closest("dialog");
    const key = opener?.dataset.focus;
    const dialog = el("dialog", { class: "remote-add remote-setup", "aria-label": label });
    const cancel = button("Cancel", { class: "remote-cancel" }, () => dialog.close());
    const accept = button(label, { class: "primary" }, () => dialog.close("confirmed"));
    dialog.append(el("div", { class: "dialog-strip" }, el("h2", {}, label), remoteClose(() => dialog.close())),
      el("div", { class: "dialog-body remote-setup-body" }, el("p", {}, message)),
      el("div", { class: "remote-actions" }, cancel, accept));
    document.body.append(dialog);
    dialog.showModal();
    cancel.focus();
    return new Promise((resolve) => dialog.addEventListener("close", () => {
      dialog.remove();
      const focus = opener?.isConnected ? opener : owner?.querySelector(`[data-focus="${CSS.escape(key ?? "")}"]`);
      focus?.focus({ preventScroll: true });
      resolve(dialog.returnValue === "confirmed");
    }, { once: true }));
  }

  async function act(machine, action) {
    if (working) return;
    working = true;
    notice = "";
    errors.delete(machine.id);
    const release = holdBusy("Remote machine management");
    try {
      if (await action()) await runtimes.load();
    } catch (error) {
      const problem = describeError(error, machine.destination);
      if (problem) errors.set(machine.id, problem);
      await runtimes.load();
    } finally {
      working = false;
      release();
      repaint();
    }
  }

  function forgetFolder(machine, folder) {
    return button("Forget…", {
      "aria-label": `Forget… ${folder.path}`,
      class: "section-button", "data-focus": `remote:${machine.id}:forget:${folder.id}`,
      "data-focus-fallback": `settings-remote-${machine.id}`,
    }, (event) => act(machine, async () => {
      if (!await confirm(event.currentTarget, "Forget folder", `Remove ${folder.path} from Lunar? The folder stays on the machine.`)) return;
      await client.forgetFolder(machine.id, folder.id);
      notice = "Folder forgotten.";
      return true;
    }));
  }

  function actions(machine) {
    const name = machine.label;
    const uninstall = async (trigger) => {
      if (await confirm(trigger, "Uninstall Lunar relay",
        `Remove this profile’s relay state on ${name}? Lunar requires the original SSH machine and will refuse if there is active or unsynced work. Saved folders and local history are kept.`)) {
        await client.uninstall(machine.id, machine.uninstallToken);
        notice = "Lunar relay uninstalled for this profile.";
        return true;
      }
    };
    const forgetMachine = async (trigger) => {
      if (!await confirm(trigger, "Forget machine", `Remove ${name} and its folder associations from Lunar? The relay and folders stay on the machine.`)) return;
      try {
        await client.remove(machine.id);
      } catch (error) {
        if (error.code !== "orphan_cleanup_pending") throw error;
        if (!await confirm(trigger, "Abandon cleanup and forget machine",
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
    const item = (id, label, action) => button(label, {
      class: "section-button", "data-focus": `remote:${machine.id}:${id}`,
      "data-focus-fallback": `remote:${machine.id}`,
    }, (event) => {
      const trigger = event.currentTarget;
      act(machine, () => action(trigger));
    });
    const canUninstall = machine.consent.relay || machine.uninstall === "pending";
    actions.append(el("div", { class: "remote-actions" },
      ...(canUninstall ? [item("uninstall", "Uninstall Lunar relay…", uninstall)] : []),
      item("forget", "Forget machine…", forgetMachine)));
    return actions;
  }

  return {
    actions, forgetFolder,
    error: (id) => errors.get(id),
    notice: () => notice,
    reset: () => { notice = ""; errors.clear(); openMenus.clear(); },
  };
}
