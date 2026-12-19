// The Mac app's one controller of the board its window shows. Everything that
// changes the board goes through switchProfile() or createAndSwitch(): the menu,
// Settings, an imported profile and a click on a notification of another board.
// None of them has any control here; they call this.
//
// A switch is, in order: refuse if something modal is open; block edits; run the
// saves the app runs before Quit and wait for them; ask the app to commit the
// switch (POST /api/desktop/profiles/commands/switch, see cmd/lunar/switch.go);
// and load the window's page afresh, which the app serves with the binding of the
// board now shown. Until the app has committed, nothing has changed: a failure at
// any step leaves the board, its page and the stored last selection as they were,
// unblocks edits, says what went wrong and may be tried again. The controller
// never asks the app to quit.
//
// After the commit this page is stale: every request it still makes is refused
// (adapter.js retirePage), so no late answer, timer or retry of the old board can
// touch the new one, and the new page has no history entry, dialog, timer or
// cached promise of the old.
import { createProfile, deferSignIn, loadProfiles, retirePage, switchProfileCommand } from "./adapter.js";
import { beginSwitch, busyReason, host, openAfterSwitch, profile, quitStarted, registerSwitch, saveAll } from "./platform.js";

// Why a switch did not happen, as error.code.
//   unsupported       not the Mac app
//   invalid_selection nothing, or no board with that ID
//   busy              a dialog, folder chooser or sign-in is open
//   save_failed       what the page holds could not be saved
//   unavailable       the board does not run: opening, busy, damaged, maintenance
//   stale             the board shown changed meanwhile; this page reloads
//   quitting          the app is quitting
//   switching         an earlier switch has committed; this page is reloading
//   handoff_failed    the conversation to open there could not be kept for it
//   failed            anything else, including a request that failed
const MESSAGES = {
  unsupported: "Switching profiles is only available in the Mac app.",
  invalid_selection: "That profile no longer exists.",
  busy: "Close the open dialog before switching profiles.",
  save_failed: "Lunar couldn’t save your changes, so it stayed on this profile.",
  unavailable: "That profile isn’t available right now, so Lunar stayed on this profile.",
  stale: "The profile shown changed. Lunar is reloading.",
  quitting: "Lunar is quitting.",
  switching: "Lunar is already switching profiles.",
  handoff_failed: "Lunar couldn’t carry the conversation over to that profile, so it stayed on this profile.",
  failed: "Couldn’t switch profiles. Lunar stayed on this profile.",
};

export class SwitchError extends Error {
  constructor(code, detail, extra) {
    super(detail ? `${MESSAGES[code]} ${detail}` : MESSAGES[code]);
    this.name = "SwitchError";
    this.code = code;
    Object.assign(this, extra);
  }
}

const CODES = {
  profile_not_found: "invalid_selection",
  invalid: "invalid_selection",
  profile_unavailable: "unavailable",
  maintenance: "unavailable",
  stale_profile: "stale",
  binding_invalid: "stale",
  binding_required: "stale",
  shutting_down: "quitting",
};
const classify = (error) => CODES[error?.code] ?? "failed";

// Listeners of { phase: "started" | "failed" | "committed", id, error?, created? }.
const listeners = new Set();
export function onSwitch(listener) {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

function emit(event) {
  document.documentElement.dataset.profileSwitch = event.phase;
  for (const listener of [...listeners]) {
    try {
      listener(event);
    } catch (error) {
      console.error(error);
    }
  }
  document.dispatchEvent(new CustomEvent("lunar:profile-switch", { detail: event }));
}

// The page is ready once the board it shows has loaded; board.js calls
// pageReady() then. `ready` resolves with the profile the page is bound to.
let markReady;
export const ready = new Promise((resolve) => { markReady = resolve; });
// Called when the board failed to load: the page is not ready, and says so.
export function pageFailed() {
  document.documentElement.dataset.profileReady = "failed";
  document.dispatchEvent(new CustomEvent("lunar:profile-failed", { detail: { profile } }));
}
export function pageReady() {
  document.documentElement.dataset.profile = profile ?? "";
  document.documentElement.dataset.profileReady = "true";
  markReady({ profile });
  document.dispatchEvent(new CustomEvent("lunar:profile-ready", { detail: { profile } }));
}

// The refusal while something goes on that no switch may interrupt, or null.
export function blocked(outcome = "") {
  const reason = busyReason();
  if (!reason) return null;
  const error = new SwitchError("busy");
  error.message = `${reason} is still open. Finish or cancel it, then try again.${outcome}`;
  return error;
}

let chain = Promise.resolve(); // selections run one at a time, in the order made
let committed = false; // a switch has committed and the page is going away
const created = new Map(); // name -> id of a profile made here whose switch failed

export const listProfiles = () => loadProfiles();

// The page of the board now shown, from the start.
function reload() {
  retirePage();
  location.replace(new URL("/", location.href));
}

// Whether the app switched although the answer was lost.
async function switchedAnyway(id) {
  try {
    return (await loadProfiles()).active === id;
  } catch (error) {
    return classify(error) === "stale";
  }
}

// Every refusal and failure, early or late, reaches the listeners as "failed",
// with `native` set if the app's own command asked.
async function attempt(id, options = {}) {
  try {
    return await perform(id, options);
  } catch (error) {
    if (error.code !== "switching") emit({ phase: "failed", id, error, native: Boolean(options.native) });
    throw error;
  }
}

async function perform(id, { open, from } = {}) {
  if (host !== "mac") throw new SwitchError("unsupported");
  if (committed) throw new SwitchError("switching");
  if (quitStarted()) throw new SwitchError("quitting");
  if (typeof id !== "string" || !id) throw new SwitchError("invalid_selection");
  // The board this page shows: nothing to do, and nothing saved or reloaded.
  if (id === profile) return { ok: true, changed: false, id };
  if ([...document.querySelectorAll("dialog[open]")].some((dialog) => dialog !== from)) throw new SwitchError("busy");
  // A chooser or sign-in that outlives the dialog it started from.
  const blocker = blocked();
  if (blocker) throw blocker;

  // The fence goes up before anything is announced, so no listener, delayed read
  // or ownership query can present a dialog once the switch has begun.
  const flight = beginSwitch();
  const root = document.documentElement;
  const wasInert = root.inert;
  root.inert = true; // no edit while the saves run and the app decides
  emit({ phase: "started", id });
  // The dialog the switch started from is in the top layer, which the inert root
  // does not reach.
  const fenced = from && !from.inert ? from : null;
  if (fenced) fenced.inert = true;
  let unhand = () => {};
  try {
    try {
      await saveAll();
    } catch (error) {
      throw new SwitchError("save_failed", error.message);
    }
    // The notification's conversation is kept for the page the switch loads, as a
    // precondition: if it cannot be kept, nothing changes. It is kept after the
    // saves. It is bound to the activation generation, not to a clock, so a slow
    // save or a slow answer cannot lose it.
    if (open?.card) {
      try {
        unhand = openAfterSwitch(id, open.card, open.run);
      } catch (error) {
        console.warn(error);
        throw new SwitchError("handoff_failed");
      }
    }
    let answer;
    try {
      answer = await switchProfileCommand(id);
    } catch (error) {
      const code = classify(error);
      if (code === "stale") throw new SwitchError("stale", "", { reloading: true });
      if (code === "failed" && !error.status && (await switchedAnyway(id))) answer = { changed: true };
      else throw new SwitchError(code);
    }
    if (!answer.changed) {
      unhand();
      root.inert = wasInert;
      if (fenced) fenced.inert = false;
      return { ok: true, changed: false, id };
    }
    committed = true;
    flight.commit();
    emit({ phase: "committed", id });
    reload();
    return { ok: true, changed: true, id };
  } catch (error) {
    if (!committed && !error.reloading) unhand();
    if (!committed) {
      root.inert = wasInert;
      if (fenced) fenced.inert = false;
    }
    if (error.reloading) {
      committed = true;
      flight.commit();
      reload();
    }
    throw error;
  } finally {
    flight.end();
  }
}

// Shows the board `id` in this window. Resolves { ok: true, changed, id } once
// the app has committed it, or at once, with changed false, if it is the board
// shown; the window then reloads. Rejects with a SwitchError, having changed
// nothing, and may be called again. Calls run one after the other.
export function switchProfile(id, options) {
  const run = chain.then(() => attempt(id, options));
  chain = run.catch(() => {});
  return run;
}

// Creates an empty profile named `name`, then switches to it. If the profile was
// created and the switch failed, the error says so in error.created ({ id, name }),
// and calling this again with the name, or switchProfile with the ID, selects it
// without creating another.
export function createAndSwitch(name, options) {
  const run = chain.then(async () => {
    if (host !== "mac") throw new SwitchError("unsupported");
    if (committed) throw new SwitchError("switching");
    let made = created.has(name) ? { id: created.get(name), name } : null;
    if (made) {
      // Still there? A profile removed meanwhile is made again.
      const listed = await loadProfiles().catch(() => null);
      if (listed && !listed.profiles.some(({ id }) => id === made.id)) made = null;
    }
    // Asked before anything is made, as the switch would refuse it afterwards.
    const blocker = blocked(made ? "" : " No profile was created.");
    if (blocker) {
      emit({ phase: "failed", id: made?.id ?? null, error: blocker, native: Boolean(options?.native) });
      throw blocker;
    }
    const resume = deferSignIn();
    let changed = false;
    try {
      const result = await make(made, name, options);
      changed = result.changed;
      return result;
    } finally {
      // After a switch this page is going away, and no sign-in starts in it.
      if (!changed) resume();
    }
  });
  chain = run.catch(() => {});
  return run;
}

async function make(made, name, options) {
  if (!made) {
    try {
      made = await createProfile(name);
    } catch (error) {
      const code = classify(error);
      const failure = Object.assign(new SwitchError(code, error.code === "name_exists" ? "A profile with that name already exists." : ""), { stage: "create", cause: error });
      emit({ phase: "failed", id: null, error: failure, native: Boolean(options?.native) });
      throw failure;
    }
    created.set(name, made.id);
  }
  if (made.available === false) {
    const failure = new SwitchError("unavailable", `“${made.name}” was created; select it once it is available.`, { created: made });
    emit({ phase: "failed", id: made.id, error: failure, native: Boolean(options?.native) });
    throw failure;
  }
  try {
    const result = await perform(made.id, options);
    created.delete(name);
    return { ...result, created: made };
  } catch (error) {
    error.created = made;
    error.message = `“${made.name}” was created, but Lunar couldn’t open it. ${error.message} Select it to try again.`;
    if (error.code !== "switching") emit({ phase: "failed", id: made.id, error, native: Boolean(options?.native) });
    throw error;
  }
}

if (host === "mac") {
  registerSwitch((id, open) => switchProfile(id, { open, native: true }));
  // For downstream controls and the QA driver.
  globalThis.lunarProfiles = { switchProfile, createAndSwitch, listProfiles, onSwitch, ready };
}
