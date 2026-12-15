import { button, el } from "./dom.js";
import { baseline, prefsKey, readPrefs, transitions, writePrefs } from "./notify-model.js";

const HIDDEN_MS = 15000;
const TITLES = { input: "Needs your input", finish: "Agent finished" };
const SWITCHES = [
  { kind: "input", title: "When an agent needs input", text: "A browser notification; clicking it opens the conversation" },
  { kind: "finish", title: "When an agent finishes", text: "Only while Lunar is in the background" },
];
// Why notifications that were asked for cannot be shown, by permission.
const PROBLEMS = {
  unsupported: "This browser doesn’t support notifications.",
  denied: "Notifications are blocked for this site in your browser settings.",
  default: "Your browser hasn’t allowed notifications. Turn this on to be asked again.",
};

const storage = () => localStorage;
const inBackground = () => document.hidden || !document.hasFocus();

// Browser notifications about the live runs, and their switches, shown by panel()
// in Settings > Notifications. `loadSettings` reads /api/settings, `loadRuns` the
// live runs. `cardTitle(card)` resolves to a card's title, and `open(card, run)`
// shows that run's conversation. observe() takes each read of the live runs made
// while the page is visible; while it is hidden, and a switch is on, they are
// read here.
export function createNotifications({ loadSettings, loadRuns, cardTitle, open }) {
  let instance = null; // of Lunar, which the preferences belong to; null until read
  let loadFailed = false;
  let prefs = { input: false, finish: false }; // as stored, whatever the permission
  let runs = null; // the baseline the next read is compared with
  let asking = false; // the browser is asking for permission
  let refused = false; // a switch could not be turned on since Settings opened
  let broken = false; // the browser has the API but cannot show from a page
  let repaint = () => {};

  const permission = () => broken || !("Notification" in window) ? "unsupported" : Notification.permission;
  // What is in effect: a preference counts only while the browser allows it.
  function enabled() {
    const granted = permission() === "granted";
    return { input: granted && prefs.input, finish: granted && prefs.finish };
  }
  const watching = () => Object.values(enabled()).includes(true);

  async function load() {
    try {
      instance = (await loadSettings()).instance;
      loadFailed = false;
      prefs = readPrefs(storage, instance);
    } catch (error) {
      console.warn(error);
      loadFailed = true;
    }
    schedule();
    repaint();
  }

  // Returns whether the notification could be made. Some browsers have the API
  // but throw here, as they only show notifications of a service worker.
  function show(title, options, onClick) {
    try {
      const notification = new Notification(title, options);
      notification.onclick = () => {
        window.focus();
        onClick?.();
        notification.close();
      };
      return true;
    } catch (error) {
      console.warn(error);
      broken = true;
      repaint();
      return false;
    }
  }

  async function notify({ kind, runId, cardId }) {
    const body = await cardTitle(cardId);
    // A later one of the same run replaces it, and alerts again.
    show(TITLES[kind], { body, tag: runId, renotify: true }, () => open(cardId, runId));
  }

  function observe(next) {
    const found = transitions(runs, next, enabled(), inBackground());
    runs = baseline(runs, next);
    for (const each of found) notify(each).catch(console.error);
  }

  // --- Reading the runs while the page is hidden ---

  let timer;
  let turns = 0; // of the page between visible and hidden

  function schedule() {
    clearTimeout(timer);
    if (document.hidden && watching()) timer = setTimeout(poll, HIDDEN_MS);
  }

  async function poll() {
    const turn = turns;
    let next = null;
    try {
      next = await loadRuns();
    } catch (error) {
      console.warn(error);
    }
    // Once the page has been shown, newer reads may have been observed.
    if (turn !== turns) return;
    observe(next);
    schedule();
  }

  // --- The switches ---

  // Asks for permission before anything is awaited: browsers want the request
  // made by the click itself.
  async function toggle(kind) {
    if (asking || instance === null) return;
    const on = !enabled()[kind];
    refused = false;
    if (on && !watching() && !(await allowed())) refused = true;
    else {
      prefs = { ...prefs, [kind]: on };
      writePrefs(storage, instance, prefs);
    }
    schedule();
    repaint();
  }

  // Gets permission, and shows that notifications work.
  async function allowed() {
    if (permission() === "unsupported" || permission() === "denied") return false;
    asking = true;
    try {
      const answer = Notification.requestPermission();
      repaint();
      await answer;
    } catch (error) {
      console.warn(error);
    }
    asking = false;
    return permission() === "granted" && show("Lunar", { body: "Lunar will now notify you on events" });
  }

  function notice() {
    if (asking) return "Answer your browser’s question to turn this on.";
    if (instance === null) return loadFailed ? "Couldn’t load your notification settings. Reopen Settings to try again." : "";
    return refused || prefs.input || prefs.finish ? PROBLEMS[permission()] ?? "" : "";
  }

  function panel() {
    const on = enabled();
    return el("section", { id: "notifications", "aria-labelledby": "notifications-anchor" },
      el("div", { class: "section-head" },
        el("h2", { id: "notifications-anchor", tabindex: "-1", "data-anchor": "", "data-focus": "notifications-anchor" }, "Notifications")),
      el("p", { class: "settings-notice", role: "status" }, notice()),
      ...SWITCHES.map(({ kind, title, text }) => {
        const id = `notify-${kind}`;
        const node = button("", {
          class: "switch", role: "switch", "aria-checked": String(on[kind]), "aria-labelledby": `${id}-title`, "aria-describedby": `${id}-text`, "data-focus": id,
        }, () => toggle(kind));
        if (asking || instance === null) node.setAttribute("aria-disabled", "true");
        return el("div", { class: "switch-row" },
          el("div", {}, el("h3", { id: `${id}-title` }, title), el("p", { id: `${id}-text`, class: "mono" }, text)),
          node);
      }));
  }

  document.addEventListener("visibilitychange", () => {
    turns++;
    schedule();
  });
  // Another tab changed the preferences; a null key is all of the storage.
  window.addEventListener("storage", ({ key }) => {
    if (instance === null || (key !== null && key !== prefsKey(instance))) return;
    // A hidden page that was not reading has an old baseline.
    if (document.hidden && !watching()) runs = null;
    prefs = readPrefs(storage, instance);
    schedule();
    repaint();
  });
  load();

  return {
    observe,
    panel,
    onChange: (callback) => { repaint = callback; },
    // For a newly opened Settings.
    reset() {
      refused = false;
      if (instance === null) load();
    },
  };
}
