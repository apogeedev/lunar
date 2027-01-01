import { desktopUpdates, installDesktopUpdate, loadDesktopUpdate, pageSignal } from "./adapter.js";
import { updateDismissal } from "./desktop-update-model.js";
import { button, el } from "./dom.js";
import { quitStarted, switchActive } from "./platform.js";

const FOCUS_DELAY = 120;

export function initDesktopUpdate({ openDialog }) {
  if (!desktopUpdates) return;

  const opener = document.getElementById("desktop-update");
  const notice = document.getElementById("desktop-update-notice");
  const message = document.getElementById("desktop-update-message");
  const announcement = document.getElementById("desktop-update-status");
  const update = document.getElementById("desktop-update-action");
  const dismiss = document.getElementById("desktop-update-dismiss");
  const dismissal = updateDismissal(() => localStorage);
  const announced = new Set();
  let offer = null;
  let checking = false;
  let installing = false;
  let focusTimer;
  let paintDialog;

  function setOffer(next) {
    offer = next?.state === "ready" && next.version && next.token ? next : null;
    const showNotice = offer && !dismissal.isDismissed();
    if ((!offer && document.activeElement === opener)
      || (!showNotice && notice.contains(document.activeElement))) focusFooter();
    opener.hidden = !offer;
    notice.hidden = !showNotice;
    if (showNotice) {
      const version = `v${offer.version}`;
      if (message.textContent !== version) message.textContent = version;
      const text = `${version} is ready to update`;
      if (!announced.has(offer.version)) {
        announcement.textContent = text;
        announced.add(offer.version);
      } else if (announcement.textContent !== text) {
        announcement.textContent = "";
      }
    } else {
      announcement.textContent = "";
    }
  }

  function focusFooter() {
    const target = offer ? opener : document.getElementById("report-bug");
    target.focus({ preventScroll: true });
  }

  const inactive = () => pageSignal.aborted || switchActive() || quitStarted();

  async function check() {
    clearTimeout(focusTimer);
    if (checking || installing || inactive()) return;
    checking = true;
    paintDialog?.();
    try {
      setOffer(await loadDesktopUpdate());
    } catch {
      setOffer(null);
    } finally {
      checking = false;
      paintDialog?.();
    }
  }

  window.addEventListener("focus", () => {
    if (checking || installing || inactive()) return;
    clearTimeout(focusTimer);
    focusTimer = setTimeout(check, FOCUS_DELAY);
  }, { signal: pageSignal });

  opener.addEventListener("click", showDialog);
  update.addEventListener("click", showDialog);
  dismiss.addEventListener("click", () => {
    if (notice.hidden) return;
    dismissal.dismiss();
    focusFooter();
    setOffer(offer);
  });

  function showDialog() {
    if (!offer || inactive() || document.querySelector("dialog[open]")) return;

    let failure;
    const heading = el("h2", { id: "desktop-update-title" });
    const description = el("p", { id: "desktop-update-description" });
    const progress = el("p", { role: "status" });
    const error = el("p", { class: "notice", role: "alert" });
    const command = el("code");
    const manual = el("p", { hidden: "" }, "To install manually, quit Lunar and run this command in Terminal.", command);
    const later = button("Later", { autofocus: "" }, () => { if (!installing) dialog.close(); });
    const install = button("Install and restart", { class: "primary" }, apply);
    const dialog = openDialog({
      id: "desktop-update-dialog",
      class: "desktop-update-dialog",
      "aria-labelledby": heading.id,
      "aria-describedby": description.id,
      heldOpen: () => installing,
    }, heading, description, progress, error, manual, el("div", { class: "actions" }, later, install));

    function paint() {
      const result = checking || installing ? null : failedUpdate(failure, offer);
      heading.textContent = offer ? `Update to Lunar ${offer.version}` : "Lunar update";
      description.textContent = offer ? "Lunar will save your work and restart. Your agents will keep running." : "";
      progress.textContent = installing ? "Preparing to restart…" : checking ? "Checking for the update…" : "";
      error.textContent = result?.message ?? "";
      manual.hidden = !result?.manual;
      command.textContent = result?.manual ?? "";
      if (!offer && document.activeElement === install) later.focus();
      install.hidden = !offer;
      // Keep a held button focusable so its status and the eventual retry
      // stay in the same place for someone using the keyboard.
      install.setAttribute("aria-disabled", String(installing || checking));
      later.setAttribute("aria-disabled", String(installing));
    }

    async function apply(event) {
      if (!offer || installing || checking || inactive()) return;
      const { token, version } = offer;
      installing = true;
      failure = null;
      paint();
      try {
        // The host needs the trusted click while this listener is still running.
        await installDesktopUpdate(event, token);
      } catch (error) {
        failure = { code: error.code ?? error.message, status: error.status, version };
        installing = false;
        if (inactive()) {
          setOffer(null);
          paint();
        } else {
          check();
        }
      }
    }

    paintDialog = paint;
    paint();
    later.focus();
    dialog.addEventListener("keydown", (event) => { if (installing && event.key === "Escape") event.preventDefault(); });
    dialog.addEventListener("cancel", (event) => { if (installing) event.preventDefault(); });
    dialog.addEventListener("close", () => {
      paintDialog = null;
      if (!inactive()) focusFooter();
    });
  }

  check();
}

function failedUpdate(failure, offer) {
  if (!offer) return { message: "The update is no longer available." };
  if (failure?.code === "stale_update" || failure && failure.version !== offer.version) {
    return { message: "The update offer changed. Review the version and try again." };
  }
  if (failure?.code === "busy") return { message: "Lunar is busy. Try again." };
  if (failure?.code === "gesture_required") return { message: "Select Install and restart again to confirm." };
  const code = failure?.code ?? offer.previous;
  if (!code) return { message: "" };
  if (failure?.code === "cancelled" && failure.status === undefined) {
    return { message: "Lunar stayed open. Try installing again when you’re ready.", manual: offer.manual };
  }
  return {
    message: code === "permission"
      ? "Lunar couldn’t get permission to install this update. Try again."
      : "Lunar couldn’t install this update. Try again.",
    manual: offer.manual,
  };
}
