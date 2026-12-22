// Settings > Profiles, in the Mac app only: every profile with Switch, Export to
// folder… and Delete, and Create new profile... and Import from folder….
//
// The section is one node that lasts as long as the dialog is open. Unlike the
// other sections, which are redrawn, it updates itself, so a repaint of Settings
// never touches a form, a choice under way or what is being confirmed. Each of
// those is a "flow": Create and Import appear below the list, and Export and
// Delete replace it. Only one runs at a time, in the same dialog.
//
// Nothing here is confirmed by Escape, Enter in a field, a click outside or
// closing Settings: they only ever cancel, and are ignored while the app works.
import { deferSignIn, deleteProfileCommand, exportProfileCommand, importProfileCommand } from "./adapter.js";
import { button, el, icon } from "./dom.js";
import { holdBusy, profile, saveAll } from "./platform.js";
import { CREATE_LABEL, NAME_ERRORS, checkName } from "./profile-model.js";
import { forgetProfile, onProfiles, ownsFocus, profileBadge, profileForm, profileList, profilesShown, refreshProfiles } from "./profile-menu.js";
import * as words from "./profile-settings-model.js";
import { blocked, switchProfile } from "./profiles.js";

const PLUS = "M8 3v10M3 8h10";
const IMPORT_LABEL = "Import from folder…";

// What Settings needs of the section, or null in a browser, which has no
// profiles and asks for none.
export function createProfileSettings({ repaint }) {
  if (!profilesShown) return null;
  let section, head, notice, body; // the node, built anew for each dialog
  let createButton, importButton;
  let rowList, rows; // the list and its rows by profile ID
  let flow = null; // { node, inline?, focus(), held(), dispose(), valid?(list) }
  let loadFailed = false;
  let switching = false;
  let loads = 0;
  onProfiles(() => { loadFailed = false; repaint(); });

  // `fresh` after a change, so that an older read cannot answer for it.
  async function load({ fresh = false } = {}) {
    const mine = ++loads;
    try {
      await refreshProfiles({ fresh });
      if (mine === loads) loadFailed = false;
    } catch (error) {
      console.warn(error);
      if (mine === loads) loadFailed = true;
    }
    repaint();
  }

  function say(text, failed = true) {
    if (!notice) return;
    notice.className = failed ? "settings-notice" : "settings-intro";
    notice.textContent = text;
  }

  const dialogOf = () => section?.closest("dialog") ?? undefined;
  const find = (key) => section?.querySelector(`[data-focus="${CSS.escape(key)}"]`);
  const focus = (node) => {
    node?.focus({ preventScroll: true });
    node?.scrollIntoView({ block: "nearest", behavior: "instant" });
  };

  // Replaces what a panel shows after an answer, moving the focus to `target`
  // only if the panel still has it.
  function show(node, content, target) {
    const owned = ownsFocus(node);
    node.replaceChildren(content);
    if (owned) focus(target);
  }

  // --- The list ---

  function build() {
    createButton = button(CREATE_LABEL, { class: "section-button", "data-focus": "profile-new" }, () => start(createFlow));
    createButton.prepend(icon(PLUS, 11, 1.7, { "stroke-linecap": "round" }));
    importButton = button(IMPORT_LABEL, { class: "section-button", "data-focus": "profile-import" }, () => start(importFlow));
    head = el("div", { class: "section-head" },
      el("h2", { id: "profiles-anchor", tabindex: "-1", "data-anchor": "", "data-focus": "profiles-anchor" }, "Profiles"),
      createButton, importButton);
    notice = el("p", { class: "settings-notice", role: "status" });
    body = el("div", { class: "profile-body" });
    rows = new Map();
    rowList = el("ul", { class: "profile-rows", "aria-label": "Profiles" });
    section = el("section", { id: "profiles", "aria-labelledby": "profiles-anchor" },
      head,
      el("p", { class: "profile-intro settings-intro" }, "Profiles maintain separate boards"),
      notice, body);
  }

  const setAttr = (node, name, value) => {
    if (!value) node.removeAttribute(name);
    else if (node.getAttribute(name) !== value) node.setAttribute(name, value);
  };
  const setText = (node, text) => { if (node.textContent !== text) node.textContent = text; };

  function action(label, key, run) {
    const node = button(label, { "data-focus": key }, () => {
      if (node.getAttribute("aria-disabled") !== "true" && !switching) run();
    });
    return node;
  }

  // A row's nodes last as long as its profile is listed, and are only changed
  // where they differ, so a poll cannot interrupt a press on a button.
  function makeRow(id) {
    const nameNow = () => profileList()?.profiles.find((p) => p.id === id)?.name;
    const name = el("span", { class: "profile-name" });
    const current = el("span", { class: "profile-current" }, "Current");
    const title = el("h3", {}, name);
    const why = el("p", { id: `profile-hint-${id}`, class: "profile-why" });
    const text = el("div", { class: "profile-text" }, title);
    const go = action("Switch", `profile-switch:${id}`, () => switchTo(id));
    const save = action("Export to folder…", `profile-export:${id}`, () => start(exportFlow, id, nameNow()));
    const remove = action("Delete", `profile-delete:${id}`, () => askDelete(id, nameNow()));
    remove.classList.add("profile-delete");
    let badge = el("span");
    const node = el("li", { class: "profile-row", "data-id": id }, badge, text, el("div", { class: "profile-actions" }, go, save, remove));

    function paint(entry, profiles) {
      const state = words.rowState(entry, profiles, profile);
      const nextBadge = profileBadge(entry.name, { size: "large" });
      if (!badge.isEqualNode(nextBadge)) {
        badge.replaceWith(nextBadge);
        badge = nextBadge;
      }
      setText(name, entry.name);
      if (!state.current) current.remove();
      else if (!current.isConnected && current.parentNode !== title) title.append(current);
      setAttr(node, "aria-current", state.current ? "true" : "");
      setText(why, state.hint);
      if (!state.hint) why.remove();
      else if (why.parentNode !== text) text.append(why);
      for (const [control, label, off] of [
        [go, `Switch to ${entry.name}`, state.switch],
        [save, `Export to folder: ${entry.name}`, state.export],
        [remove, `Delete ${entry.name}`, state.delete],
      ]) {
        setAttr(control, "aria-label", label);
        setAttr(control, "aria-disabled", off || switching || flow?.inline ? "true" : "");
        setAttr(control, "title", off);
        setAttr(control, "aria-describedby", off && state.hint ? why.id : "");
      }
    }
    return { node, paint };
  }

  // The list's rows, brought up to date without moving those that stay.
  function paintRows({ profiles }) {
    const listed = new Set(profiles.map((p) => p.id));
    for (const [id, row] of rows) {
      if (listed.has(id)) continue;
      row.node.remove();
      rows.delete(id);
    }
    let next = rowList.firstChild;
    for (const entry of profiles) {
      if (!rows.has(entry.id)) rows.set(entry.id, makeRow(entry.id));
      const row = rows.get(entry.id);
      row.paint(entry, profiles);
      if (row.node === next) next = next.nextSibling;
      else rowList.insertBefore(row.node, next);
    }
    return rowList;
  }

  function listing() {
    const list = profileList();
    if (list) return paintRows(list);
    if (!loadFailed) return el("p", { class: "settings-intro" }, "Loading…");
    return el("div", { class: "profile-failed" },
      el("p", { class: "settings-notice" }, "Couldn’t load your profiles."),
      button("Try again", { "data-focus": "profile-reload" }, load));
  }

  // Brings the node up to date, keeping the focused control focused.
  function update() {
    const active = document.activeElement;
    const key = section.contains(active) ? active.dataset.focus : null;
    if (flow?.valid && !flow.held() && profileList() && !flow.valid(profileList())) {
      flow.dispose();
      flow = null;
      say("The profiles changed, so nothing was done.");
    }
    createButton.hidden = importButton.hidden = Boolean(flow);
    const inline = flow?.inline ? flow.node : null;
    const next = flow && !inline ? flow.node : listing();
    const shown = body.firstChild;
    // Update the list independently of the form that follows it.
    if (body.lastChild !== shown && body.lastChild !== inline) body.lastChild.remove();
    if (!shown) body.append(next);
    else if (shown !== next && (next === flow?.node || !shown.isEqualNode(next))) shown.replaceWith(next);
    if (inline && body.lastChild !== inline) body.append(inline);
    if (key && !section.contains(document.activeElement)) focus(find(key) ?? find("profiles-anchor"));
  }

  function panel() {
    if (!section) build();
    update();
    return section;
  }

  // --- Switching ---

  async function switchTo(id) {
    switching = true;
    say("");
    repaint();
    try {
      // The window loads the other profile's board; this page is going away.
      if ((await switchProfile(id, { from: dialogOf() })).changed) return;
    } catch (error) {
      console.warn(error);
      if (error.code !== "switching") say(error.message);
      load({ fresh: true });
    }
    switching = false;
    repaint();
    // The switch fenced the dialog, which took the focus from the button.
    if (section) focus(find(`profile-switch:${id}`) ?? find("profiles-anchor"));
  }

  // --- Flows ---

  function start(make, ...args) {
    if (flow || switching) return;
    say("");
    flow = make(...args);
    if (flow.inline) flow.node.classList.add("profile-inline");
    repaint();
    flow.focus();
  }

  // Ends the flow and returns to the list, with the focus on `key`.
  function end(mine, key, message = "", failed = true) {
    if (flow !== mine) return;
    const owned = ownsFocus(mine.node);
    flow.dispose();
    flow = null;
    say(message, failed);
    repaint();
    if (owned) focus(find(key) ?? find("profiles-anchor"));
  }

  function frame(title, ...children) {
    const id = "profile-flow-title";
    return el("div", { class: "profile-flow", role: "group", "aria-labelledby": id },
      el("h3", { id, tabindex: "-1", "data-anchor": "", "data-focus": "profile-flow-title" }, title), ...children);
  }

  const paragraphs = (...lines) => lines.map((line) => el("p", {}, line));
  const actions = (...buttons) => el("div", { class: "actions" }, ...buttons);
  const disable = (nodes, value) => {
    for (const node of nodes) {
      if (value) node.setAttribute("aria-disabled", "true");
      else node.removeAttribute("aria-disabled");
    }
  };

  function createFlow() {
    const mine = {};
    const shape = profileForm({ onCancel: () => { if (!shape.saving()) end(mine, "profile-new"); } });
    return Object.assign(mine, {
      inline: true,
      node: frame("Create a new profile", shape.form),
      focus: () => shape.focus(),
      held: () => shape.saving(),
      cancel: () => end(mine, "profile-new"),
      dispose: () => {},
    });
  }

  // Import: a name, the Mac's folder panel, a review of what was chosen, and the
  // copy, after which the window shows the new profile.
  function importFlow() {
    const mine = {};
    let step = "name"; // name, choosing, review, copying
    let abort = null;
    let selection = null;
    let name = "";
    const node = el("div");

    const drop = () => {
      if (!selection) return;
      importProfileCommand({ action: "cancel", selection }).catch(console.warn);
      selection = null;
    };
    // A disabled button still gets clicks: nothing leaves a copy under way.
    const leave = () => {
      if (step !== "copying") end(mine, "profile-import", step === "name" ? "" : "Import cancelled. Nothing was changed.", false);
    };

    function askName(message = "", field = "") {
      drop();
      step = "name";
      const input = el("input", {
        id: "profile-import-name", class: "text-field", type: "text", autocomplete: "off", spellcheck: "false",
        "aria-describedby": "profile-import-error", "data-focus": "profile-import-name",
      });
      input.value = name;
      const problem = el("p", { id: "profile-import-error", class: "notice profile-error", role: "alert" }, field);
      if (field) input.setAttribute("aria-invalid", "true");
      input.addEventListener("input", () => {
        problem.textContent = "";
        input.removeAttribute("aria-invalid");
      });
      const submit = el("button", { type: "submit", class: "primary", "data-focus": "profile-import-choose" }, "Choose folder…");
      const form = el("form", { class: "profile-form", novalidate: "" },
        el("label", { for: "profile-import-name" }, "Name"), input, problem,
        el("p", { class: "notice profile-status", role: "status" }, message),
        actions(button("Cancel", { "data-focus": "profile-cancel" }, leave), submit));
      // Enter that ends an input method's composition does not submit.
      // Nor does its Escape reach Settings.
      input.addEventListener("keydown", (event) => {
        if (!(event.isComposing || event.keyCode === 229) || (event.key !== "Enter" && event.key !== "Escape")) return;
        event.preventDefault();
        event.stopPropagation();
      });
      form.addEventListener("submit", (event) => {
        event.preventDefault();
        name = input.value;
        const wrong = checkName(name, (profileList()?.profiles ?? []).map((p) => p.name));
        if (wrong) {
          problem.textContent = NAME_ERRORS[wrong];
          input.setAttribute("aria-invalid", "true");
          input.focus();
          return;
        }
        choose();
      });
      show(node, frame("Import from a folder", form), input);
    }

    async function choose() {
      step = "choosing";
      abort = new AbortController();
      const signal = abort.signal;
      const release = holdBusy("The folder chooser");
      node.replaceChildren(frame("Import from a folder",
        el("p", { role: "status" }, "Choose the folder in the Mac panel. Lunar then checks it."),
        actions(button("Cancel", { "data-focus": "profile-cancel" }, leave))));
      focus(node.querySelector("button"));
      try {
        const answer = await importProfileCommand({ action: "choose", name }, signal);
        if (flow !== mine) {
          if (answer.selection) importProfileCommand({ action: "cancel", selection: answer.selection }).catch(console.warn);
          return;
        }
        if (answer.status !== "ready") return askName("No folder was chosen. Nothing was changed.");
        selection = answer.selection;
        review(answer);
      } catch (error) {
        if (flow !== mine) return;
        console.warn(error);
        const text = words.transferError(error, "import");
        if (error.code === "name_exists" || error.code === "invalid_name") askName("", text);
        else askName(text);
      } finally {
        release();
      }
    }

    function review(found) {
      step = "review";
      const facts = el("dl", { class: "profile-facts" });
      for (const [term, value] of [["New profile", found.name], ["Folder", found.source], ...words.importFacts(found.settings)]) {
        facts.append(el("dt", {}, term), el("dd", {}, value));
      }
      const cancel = button("Cancel", { "data-focus": "profile-cancel" }, leave);
      const back = button("Back", { "data-focus": "profile-back" }, () => { if (step === "review") askName(); });
      const confirm = button("Import", { class: "primary", "data-focus": "profile-confirm" }, (event) => {
        if (event.detail <= 1) copy(found, [cancel, back, confirm]);
      });
      show(node, frame("Review the folder",
        ...paragraphs("Import only a folder you trust: its saved folder paths and permission mode apply to the new profile.",
          "This makes an independent copy. Later changes to one never reach the other."),
        facts,
        ...(found.settings.yolo ? [el("p", { class: "profile-yolo" }, words.YOLO_WARNING)] : []),
        ...found.notes.map((line) => el("p", {}, line)),
        el("p", { class: "notice profile-status", role: "status" }),
        actions(cancel, back, confirm)), cancel);
    }

    async function copy(found, buttons) {
      if (step !== "review") return;
      const status = node.querySelector(".profile-status");
      // What would refuse the switch afterwards refuses the copy now, and the
      // review stays to be confirmed again.
      const blocker = blocked(" Nothing was imported.");
      if (blocker) {
        status.textContent = blocker.message;
        return;
      }
      step = "copying";
      disable(buttons, true);
      status.classList.remove("notice");
      status.textContent = "Copying…";
      const resume = deferSignIn();
      let changed = false;
      try {
        changed = await importAndOpen(found);
      } finally {
        // After a switch this page is going away, and no sign-in starts in it.
        if (!changed) resume();
      }
    }

    // Whether the window is switching to the imported profile.
    async function importAndOpen(found) {
      const release = holdBusy("A profile import");
      const token = selection;
      selection = null;
      let made;
      try {
        made = await importProfileCommand({ action: "confirm", selection: token });
      } catch (error) {
        release();
        console.warn(error);
        await load({ fresh: true });
        if (flow !== mine) return false;
        if (!error.status) return end(mine, "profile-import", `Lunar couldn’t tell whether “${found.name}” was imported. Check the list before trying again.`);
        const text = words.transferError(error, "import");
        if (error.code === "name_exists") askName("", text);
        else askName(text);
        return;
      }
      release();
      await load({ fresh: true });
      // Settings was closed meanwhile: the profile is in the list, not opened.
      if (flow !== mine) return;
      if (!made.available) return end(mine, "profile-import", `“${made.name}” was imported, but isn’t available yet.`);
      try {
        if ((await switchProfile(made.id, { from: dialogOf() })).changed) return true;
        end(mine, `profile-switch:${made.id}`, `“${made.name}” was imported.`, false);
      } catch (error) {
        console.warn(error);
        end(mine, `profile-switch:${made.id}`, `“${made.name}” was imported, but Lunar couldn’t open it. ${error.message}`);
      }
    }

    Object.assign(mine, {
      inline: true,
      node,
      focus: () => focus(node.querySelector("input")),
      held: () => step === "copying",
      cancel: leave,
      dispose: () => {
        abort?.abort();
        drop();
      },
    });
    askName();
    return mine;
  }

  // Export: what a copy holds, the Mac's panel for the parent folder, the new
  // folder's path to confirm, and the copy.
  function exportFlow(id, name) {
    const mine = {};
    let step = "intro"; // intro, choosing, confirm, copying, done
    let abort = null;
    let selection = null;
    const own = id === profile;
    const back = `profile-export:${id}`;
    const title = `Export “${name}”`;
    const node = el("div");

    const drop = () => {
      if (!selection) return;
      exportProfileCommand({ action: "cancel", selection }).catch(console.warn);
      selection = null;
    };
    const leave = () => {
      if (step !== "copying") end(mine, back, step === "intro" || step === "done" ? "" : "Export cancelled. Nothing was copied.", false);
    };

    // What the current board holds unsent is stored before it is copied.
    async function saved() {
      if (!own) return false;
      try {
        await saveAll();
      } catch (error) {
        throw Object.assign(new Error("unsaved"), { detail: `${error.message} Nothing was copied.`, retry: true, status: 409 });
      }
      return true;
    }

    function intro(message = "") {
      drop();
      step = "intro";
      const choose = button("Choose destination folder…", { class: "primary", "data-focus": "profile-choose" }, pick);
      show(node, frame(title,
        ...paragraphs("Lunar makes a new folder, in one you choose, with an independent copy of this profile.",
          words.COPY_WARNING, words.COPY_LIMITS, words.COPY_SSH, words.NO_LIVE_AGENTS),
        el("p", { class: "notice profile-status", role: "status" }, message),
        actions(button("Cancel", { "data-focus": "profile-cancel" }, leave), choose)), choose);
    }

    async function pick() {
      if (step !== "intro") return;
      step = "choosing";
      abort = new AbortController();
      const signal = abort.signal;
      const release = holdBusy("The folder chooser");
      node.replaceChildren(frame(title,
        el("p", { role: "status" }, "Choose where to put the new folder in the Mac panel."),
        actions(button("Cancel", { "data-focus": "profile-cancel" }, leave))));
      focus(node.querySelector("button"));
      try {
        const answer = await exportProfileCommand({ action: "choose", profile: id, saved: await saved() }, signal);
        if (flow !== mine) {
          if (answer.selection) exportProfileCommand({ action: "cancel", selection: answer.selection }).catch(console.warn);
          return;
        }
        if (answer.status !== "ready") return intro("No folder was chosen. Nothing was copied.");
        selection = answer.selection;
        review(answer);
      } catch (error) {
        if (flow !== mine) return;
        console.warn(error);
        intro(words.transferError(error, "export"));
      } finally {
        release();
      }
    }

    function review(found, message = "") {
      step = "confirm";
      const cancel = button("Cancel", { "data-focus": "profile-cancel" }, leave);
      const confirm = button(message ? "Try again" : "Export", { class: "primary", "data-focus": "profile-confirm" }, (event) => {
        if (event.detail <= 1) copy(found, [cancel, confirm]);
      });
      show(node, frame(title,
        el("p", {}, "The copy goes into this new folder:"),
        el("p", { class: "profile-path mono" }, found.destination),
        ...found.notes.map((line) => el("p", {}, line)),
        el("p", { class: "notice profile-status", role: "status" }, message),
        actions(cancel, confirm)), cancel);
    }

    async function copy(found, buttons) {
      if (step !== "confirm") return;
      step = "copying";
      disable(buttons, true);
      const status = node.querySelector(".profile-status");
      status.classList.remove("notice");
      status.textContent = "Copying…";
      const release = holdBusy("A profile export");
      try {
        const answer = await exportProfileCommand({ action: "confirm", selection, saved: await saved() });
        selection = null;
        if (flow === mine) done(answer);
      } catch (error) {
        console.warn(error);
        if (flow !== mine) return;
        if (!error.status) {
          selection = null;
          intro(`Lunar couldn’t tell whether the export finished. Look for “${found.destination}” before trying again.`);
        } else if (error.retry) {
          review(found, words.transferError(error, "export"));
        } else {
          selection = null;
          intro(words.transferError(error, "export"));
        }
      } finally {
        release();
        // The copy holds the board in maintenance, which a read made meanwhile
        // says: one begun now supersedes it.
        load({ fresh: true });
      }
    }

    function done(answer) {
      step = "done";
      const close = button("Done", { class: "primary", "data-focus": "profile-done" }, leave);
      show(node, frame(title,
        el("p", { role: "status" }, "Exported to:"),
        el("p", { class: "profile-path mono" }, answer.path),
        ...answer.notes.map((line) => el("p", {}, line)),
        actions(close)), close);
    }

    Object.assign(mine, {
      node,
      focus: () => focus(node.querySelector("button.primary")),
      held: () => step === "copying",
      cancel: leave,
      valid: (list) => step === "done" || list.profiles.some((p) => p.id === id),
      dispose: () => {
        abort?.abort();
        drop();
      },
    });
    intro();
    return mine;
  }

  // --- Deleting ---

  // Asks the app first, so that why not is said before the person is asked.
  async function askDelete(id, name) {
    if (flow) return;
    say("");
    const mine = {};
    let step = "checking"; // checking, confirm, deleting
    let token = null;
    const back = `profile-delete:${id}`;
    const node = frame(`Delete “${name}”?`,
      el("p", {}, el("strong", { class: "profile-name" }, name), " will be deleted. ", words.DELETE_WARNING),
      el("p", {}, words.DELETE_KEPT),
      el("p", { class: "profile-status", role: "status" }, "Checking…"));
    const leave = () => { if (step !== "deleting") end(mine, back); };
    const cancel = button("Cancel", { "data-focus": "profile-cancel" }, leave);
    const confirm = button(`Delete “${name}”`, { class: "danger", "data-focus": "profile-confirm", "aria-disabled": "true" }, (event) => {
      // Not the second click of the double click that asked.
      if (event.detail <= 1) remove();
    });
    const abandon = el("input", { type: "checkbox", "data-focus": "profile-abandon-orphans" });
    const cleanup = el("div", {},
      el("p", {}, words.ORPHAN_WARNING),
      el("label", {}, abandon, " Abandon remote cleanup"));
    cleanup.hidden = true;
    abandon.addEventListener("change", () => {
      if (step !== "confirm") return;
      if (abandon.checked) confirm.removeAttribute("aria-disabled");
      else confirm.setAttribute("aria-disabled", "true");
    });
    node.append(cleanup, actions(cancel, confirm));
    Object.assign(mine, {
      node,
      focus: () => focus(cancel),
      held: () => step === "deleting",
      cancel: leave,
      valid: (list) => list.profiles.some((p) => p.id === id && p.name === name)
        && !words.rowState(list.profiles.find((p) => p.id === id), list.profiles, profile).delete,
      dispose: () => { token = null; },
    });
    flow = mine;
    repaint();
    mine.focus();

    const failed = async (error) => {
      console.warn(error);
      await load({ fresh: true });
      end(mine, back, words.deleteError(error.code, name, Boolean(error.status)));
    };

    async function remove() {
      if (step !== "confirm" || flow !== mine || (!cleanup.hidden && !abandon.checked)) return;
      step = "deleting";
      disable([cancel, confirm], true);
      abandon.disabled = true;
      node.querySelector(".profile-status").textContent = "Deleting…";
      const release = holdBusy("A profile deletion");
      let result;
      try {
        result = await deleteProfileCommand({ id, name, confirm: token, ...(!cleanup.hidden && { abandon_orphans: true }) });
      } catch (error) {
        release();
        // Settings may be gone, so this is not asked of the flow.
        return failed(error);
      }
      release();
      forgetProfile(id);
      await load({ fresh: true });
      end(mine, "profiles-anchor", result.cleanup === "incomplete"
        ? `“${name}” was deleted, but some of its files are still on disk. Lunar tries again to remove them at the next start.`
        : `“${name}” was deleted.`, result.cleanup === "incomplete");
    }

    try {
      const answer = await deleteProfileCommand({ id, name });
      if (flow !== mine) return;
      token = answer.confirm;
      step = "confirm";
      node.querySelector(".profile-status").textContent = "";
      cleanup.hidden = answer.orphan_cleanup !== true;
      if (cleanup.hidden) confirm.removeAttribute("aria-disabled");
    } catch (error) {
      if (flow === mine) await failed(error);
    }
  }

  return {
    panel,
    load,
    count: () => profileList()?.profiles.length ?? null,
    // Whether something is open that a click outside must not dismiss.
    open: () => flow !== null || switching,
    // Whether the app is working, so Settings stays open.
    held: () => switching || Boolean(flow?.held()),
    // Escape: cancels what is open. False if there is nothing.
    escape() {
      if (!flow && !switching) return false;
      if (!this.held()) flow.cancel();
      return true;
    },
    // Settings closed: what waits for the person is cancelled.
    closed() {
      flow?.dispose();
      flow = null;
      switching = false;
      section = head = notice = body = null;
    },
  };
}
