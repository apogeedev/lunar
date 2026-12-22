// The Mac app's profile button: a round badge at the far right of the Overview's
// header and of every conversation's, whose menu lists the profiles and ends with
// "Create new profile...". Choosing one switches this window through profiles.js;
// creating one opens the shared creation form. A browser has none of it:
// profileButton() returns null there and nothing here asks the server.
//
// Settings uses the same pieces: profileBadge() for a profile's badge,
// refreshProfiles() and onProfiles() for the list, and profileForm() or
// openCreateProfile() to create one.
import { button, dismissOutside, el, icon } from "./dom.js";
import { createMenu } from "./menu.js";
import { host, profile, switchActive } from "./platform.js";
import { CREATE_LABEL, MAX_NAME, NAME_ERRORS, badge, buttonLabel, checkName, createFailure, menuGroups, normalizeName } from "./profile-model.js";
import { createAndSwitch, listProfiles, onSwitch, switchProfile } from "./profiles.js";

export const profilesShown = host === "mac";

const CROSS = "M4.5 4.5l7 7M11.5 4.5l-7 7";
const RETRY_MS = [1000, 3000, 10000, 30000];

let list = null; // the last list read: { active, profiles }
let reading = null; // the newest read under way
let reads = 0; // how many were started
let failures = 0;
let retryTimer = null;
const watchers = new Set();
const shown = new Set(); // the buttons drawn, each a paint function
let say = (text, failed) => (failed ? console.warn(text) : console.info(text));

// A profile's badge: a filled circle with the first letter of its name, in the
// colour its name hashes to (profile-model.js). Decorative: the name is always
// said next to it, or in the label of what holds it.
export function profileBadge(name, { size = "small" } = {}) {
  const { text, color } = badge(name);
  const node = el("span", { class: `profile-badge ${size}`, "aria-hidden": "true" }, text);
  node.style.backgroundColor = color;
  return node;
}

// The profiles as last read, or null before the first read.
export const profileList = () => list;
export const currentProfile = () => list?.profiles.find((p) => p.id === profile) ?? null;

// Calls `watch(list)` after every read of the list. Returns what stops it.
export function onProfiles(watch) {
  watchers.add(watch);
  return () => watchers.delete(watch);
}

function publish(next) {
  list = next;
  paintAll();
  for (const watch of [...watchers]) {
    try { watch(list); } catch (error) { console.error(error); }
  }
}

// Reads the list again, and redraws every button and watcher with it. Reads
// that overlap share one request, unless `fresh`: after a change, a read under
// way may hold what was there before, so a new one is made and the older
// answer is dropped. Resolves with the list; rejects if it couldn't be read,
// keeping the last one shown.
export function refreshProfiles({ fresh = false } = {}) {
  if (!profilesShown) return Promise.resolve(null);
  if (reading && !fresh) return reading;
  const mine = ++reads;
  // A superseded read answers with what the newer one does.
  const superseded = () => reading ?? list;
  const read = listProfiles().then((next) => {
    if (mine !== reads) return superseded();
    failures = 0;
    publish(next);
    return list;
  }, (error) => {
    if (mine !== reads) return superseded();
    // Until a first list arrives the button has nothing to show; keep trying.
    if (!list && !retryTimer) {
      retryTimer = setTimeout(() => { retryTimer = null; refreshProfiles().catch(() => {}); }, RETRY_MS[Math.min(failures, RETRY_MS.length - 1)]);
      failures++;
    }
    throw error;
  }).finally(() => { if (mine === reads) reading = null; });
  reading = read;
  return read;
}

// Drops a profile the app has said is deleted, ahead of the next read.
export function forgetProfile(id) {
  if (list) publish({ ...list, profiles: list.profiles.filter((p) => p.id !== id) });
}

// Whether the focus is still on `node`, on something that holds it, or nowhere,
// so that a late answer may move it without taking it from elsewhere.
export function ownsFocus(node) {
  const active = document.activeElement;
  return !active || node.contains(active) || active.contains(node);
}

function paintAll() {
  for (const paint of [...shown]) paint();
}

// `notice(text, failed)` says what a switch from the menu could not do; board.js
// passes the page's announce.
export function initProfileMenu({ notice } = {}) {
  if (!profilesShown) return;
  if (notice) say = notice;
  // A failed switch may leave a profile that was created meanwhile.
  onSwitch((event) => { if (event.phase === "failed") refreshProfiles({ fresh: true }).catch(() => {}); });
  // Coming back to the window: a profile may have started, stopped or been made.
  window.addEventListener("focus", () => { if (!switchActive()) refreshProfiles().catch(() => {}); });
  refreshProfiles().catch(console.warn);
}

let made = 0;

// The button for a header, with its menu, or null in a browser. It is kept up to
// date until it leaves the page.
export function profileButton() {
  if (!profilesShown) return null;
  const id = made++ ? `profile-button-${made}` : "profile-button";
  const menu = createMenu({
    id,
    label: "Profiles",
    onChoose: choose,
    decorate: (item) => (item.badge ? profileBadge(item.label) : null),
  }, { class: "profile-button", hidden: "" });
  menu.list.classList.add("profile-menu");
  const node = el("span", { class: "profile-control" }, menu.trigger, menu.list);

  function paint() {
    if (!node.isConnected && node.dataset.placed) return shown.delete(paint);
    const mine = currentProfile();
    menu.trigger.hidden = !mine;
    if (!mine) return;
    const label = buttonLabel(mine.name);
    menu.trigger.title = label;
    menu.trigger.setAttribute("aria-label", label);
    const next = profileBadge(mine.name, { size: "large" });
    const was = menu.trigger.firstChild;
    if (!was || !next.isEqualNode(was)) menu.trigger.replaceChildren(next);
    menu.update(menuGroups(list, profile));
  }

  function choose(value) {
    if (value === "create") return openCreateProfile({ opener: menu.trigger });
    const target = value.slice("profile:".length);
    if (target === profile) return;
    switchProfile(target).catch((error) => {
      // A later selection made while one had committed: the page is going away.
      if (error.code === "switching") return;
      say(error.message, true);
    });
  }

  // The menu shows what the app has now, not what it had when the page loaded.
  menu.trigger.addEventListener("click", () => {
    if (menu.trigger.getAttribute("aria-expanded") === "true") refreshProfiles().catch(console.warn);
  });
  shown.add(paint);
  // Placed by the caller after this returns; from then on, leaving the page ends it.
  queueMicrotask(() => { node.dataset.placed = "true"; });
  paint();
  return node;
}

let forms = 0;

// The form that names a new profile and creates it, then opens it in this window.
// Settings shows it in its own dialog; openCreateProfile() shows it in one of its
// own. `onCancel` is called by its Cancel button. The form switches with the
// dialog it is in as the one the switch started from.
//
// The name is checked before it is sent: blank, too long, with a control
// character or the name of a known profile is refused inline, and the text
// stays. While it is sent, no second submission is taken. A refusal by the app
// is shown in the same place; a profile created whose switch then failed is said
// so, and submitting the same name again opens it without making another.
export function profileForm({ onCancel } = {}) {
  const n = ++forms;
  const ids = { name: `profile-name-${n}`, error: `profile-name-error-${n}`, hint: `profile-name-hint-${n}` };
  const input = el("input", {
    id: ids.name, class: "text-field", type: "text", name: "name", autocomplete: "off", spellcheck: "false", autofocus: "",
    "aria-describedby": `${ids.hint} ${ids.error}`,
  });
  const error = el("p", { id: ids.error, class: "notice profile-error", role: "alert" });
  const status = el("p", { class: "notice profile-status", role: "status" });
  const cancel = button("Cancel", {}, () => onCancel?.());
  const create = el("button", { type: "submit", class: "primary" }, "Create");
  let saving = false;
  let composing = false;
  let createdName = null; // the name of a profile made here whose switch failed

  const setSaving = (value) => {
    saving = value;
    input.readOnly = value;
    create.disabled = value;
    form.setAttribute("aria-busy", String(value));
  };
  const fieldError = (text) => {
    error.textContent = text;
    if (text) input.setAttribute("aria-invalid", "true");
    else input.removeAttribute("aria-invalid");
  };

  const form = el("form", { class: "profile-form", novalidate: "" },
    el("label", { for: ids.name }, "Name"),
    input,
    el("p", { id: ids.hint, class: "profile-hint" }, `Up to ${MAX_NAME} characters. It opens as a new, empty board.`),
    error,
    status,
    el("div", { class: "actions" }, cancel, create));

  input.addEventListener("input", () => {
    fieldError("");
    status.textContent = "";
  });
  // Enter that ends an input method's composition chooses the text; it does not
  // submit. Safari reports that key with isComposing false but keyCode 229.
  input.addEventListener("compositionstart", () => { composing = true; });
  input.addEventListener("compositionend", () => { setTimeout(() => { composing = false; }); });
  input.addEventListener("keydown", (event) => {
    if (!(composing || event.isComposing || event.keyCode === 229)) return;
    if (event.key === "Enter" || event.key === "Escape") {
      event.preventDefault();
      event.stopPropagation();
    }
  });

  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (saving) return;
    status.textContent = "";
    const names = (list?.profiles ?? []).map((p) => p.name).filter((name) => normalizeName(name) !== normalizeName(createdName));
    const problem = checkName(input.value, names);
    if (problem) {
      fieldError(NAME_ERRORS[problem]);
      input.focus();
      return;
    }
    fieldError("");
    // Focus stays in the form, where Escape and Enter are guarded while it saves.
    input.focus();
    setSaving(true);
    try {
      const result = await createAndSwitch(input.value, { from: form.closest("dialog") ?? undefined });
      // The window loads the new profile's board; this page is going away.
      if (result.changed) return;
      setSaving(false);
    } catch (failure) {
      console.warn(failure);
      setSaving(false);
      if (failure.created) createdName = failure.created.name;
      const shown = createFailure(failure);
      if (shown.field) fieldError(shown.field);
      else status.textContent = shown.notice;
      if (ownsFocus(form)) input.focus();
      refreshProfiles({ fresh: true }).catch(() => {});
    }
  });

  return {
    form,
    input,
    saving: () => saving,
    focus: () => input.focus(),
  };
}

// Opens the creation form in a dialog of its own, from `opener`, which gets the
// focus back when it closes without a switch. Escape, Cancel, the close button or
// a click outside close it, except while it saves.
export function openCreateProfile({ opener } = {}) {
  if (!profilesShown || switchActive()) return null;
  const close = button("", { class: "icon-button", "aria-label": "Close" }, () => { if (!held()) dialog.close(); });
  close.append(icon(CROSS, 12, 1.6, { "stroke-linecap": "round" }));
  const shape = profileForm({ onCancel: () => dialog.close() });
  const dialog = el("dialog", { class: "profile-create", "aria-labelledby": "profile-create-title" },
    el("div", { class: "dialog-strip" }, el("h2", { id: "profile-create-title" }, CREATE_LABEL.replace(/\.+$/, "")), close),
    el("div", { class: "dialog-body" }, shape.form));
  const held = () => shape.saving();
  dialog.addEventListener("cancel", (event) => { if (held()) event.preventDefault(); });
  dialog.addEventListener("keydown", (event) => { if (event.key === "Escape" && held()) event.preventDefault(); });
  dialog.addEventListener("close", () => {
    dialog.remove();
    if (!switchActive() && opener?.isConnected && !opener.hidden) opener.focus();
  });
  dismissOutside(dialog, { heldOpen: held });
  document.body.append(dialog);
  try {
    dialog.showModal();
  } catch (error) {
    dialog.remove();
    console.warn(error);
    return null;
  }
  shape.focus();
  return dialog;
}
