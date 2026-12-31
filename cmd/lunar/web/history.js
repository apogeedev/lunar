// The conversations of a card in its details: the live run first, then the ended
// ones, newest first, each with a link to exactly that run. All recorded text goes
// through textContent.
import { loadHistory, loadResume, resumeRun } from "./adapter.js";
import { RUNTIMES, chip, conversationHash, liveState } from "./conversation.js";
import { button, el } from "./dom.js";
import { RESUME_ERRORS, entryActions, LIVE_NOTE, resumeLoadFailure } from "./resume-model.js";
import { runTimes } from "./transcript.js";

const REFRESH = 3000;

const runtimeName = (runtime) => RUNTIMES[runtime] ?? runtime;

function summary(run) {
  const lines = (run.summary?.text ?? "").split("\n").map((line) => line.trim()).filter(Boolean);
  if (lines.length) {
    return el("div", { class: "summary" }, ...lines.map((line) =>
      el("p", {}, el("span", { "aria-hidden": "true" }, "↳"), line)));
  }
  if (run.summaryStatus === "generating") return el("p", { class: "no-summary" }, "Summarizing…");
  if (run.summaryDisabled) return el("p", { class: "no-summary" }, "Summary disabled for this runtime, enable it in Settings");
  // A live run is still being written.
  return run.state === "ended" ? el("p", { class: "no-summary" }, "No summary") : "";
}

// The actions of an entry: its transcript, and for an ended one Resume and Change
// agent. `act` is what to do with them; `info` is { live, options } for the run.
function actions(card, run, info, act, readOnly) {
  const ended = run.state === "ended";
  const when = runTimes(run.createdAt, run.endedAt);
  const link = el("a", {
    class: "read",
    href: conversationHash(card, run.id),
    "aria-label": `${ended ? "Read transcript" : "Open conversation"}, ${runtimeName(run.runtime)}, ${when}`,
  }, ended ? "Read transcript →" : "Open conversation →");
  link.addEventListener("click", (event) => {
    // A modified click opens the address in another tab or window.
    if (event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    act.open(run.id);
  });
  const shown = readOnly ? { resume: false, change: false, always: false, note: "" } : entryActions(run, info.live ? { live: true } : info.options);
  const label = `${runtimeName(run.runtime)}, ${when}`;
  const resume = shown.resume
    ? [button("Resume", { class: "resume", "aria-label": `Resume ${label}` }, () => act.resume(run))]
    : [];
  // Revealed by hover and keyboard focus within the entry, and always on touch
  // screens and where Resume is missing: it is never reachable only by hover.
  const change = shown.change
    ? [button("Change agent", { class: `change${shown.always ? " always" : ""}`, "aria-label": `Change agent for ${label}` }, () => act.change(run))]
    : [];
  return el("div", { class: "entry-actions" }, link, ...resume, ...change);
}

function entry(card, run, info, act, readOnly) {
  const ended = run.state === "ended";
  const when = runTimes(run.createdAt, run.endedAt);
  const state = ended ? el("span", { class: "ended" }, "ended") : chip(liveState(run));
  const from = run.parentRuntime ? [el("span", {}, `Continued from ${runtimeName(run.parentRuntime)}`)] : [];
  const shown = readOnly ? { resume: false, change: false, always: false, note: "" } : entryActions(run, info.live ? { live: true } : info.options);
  return el("li", { class: ended ? "" : "live", "data-run": run.id },
    el("div", { class: "entry-head" },
      el("strong", {}, runtimeName(run.runtime)),
      el("span", {}, [run.model, run.effort].filter(Boolean).join(" · ")),
      ...from,
      ...(run.remote ? [el("span", { title: run.remote.cwd }, run.remote.label || run.remote.cwd)] : []),
      el("span", { class: "when" }, when),
      state),
    summary(run),
    actions(card, run, info, act, readOnly),
    ...(!info.live && shown.note ? [el("p", { class: "resume-note" }, shown.note)] : []),
    el("p", { class: "resume-error", role: "alert" }));
}

// The Conversations section of a card, from its first page of history, which is
// missing if it could not be read. `open(run)` shows a run. `focus(run)` brings
// the keyboard to its entry, reading further pages as needed. `resumed(run)` shows
// the run a resume made, `change(run)` opens the picker for an ended run, and
// `jump(run)` shows the run that holds the card.
export function cardConversations(card, first, open, { resumed = () => {}, change = () => {}, jump = () => {}, readOnly = false } = {}) {
  const count = el("span", { class: "mono" });
  const list = el("ul");
  const empty = el("p", { class: "no-history mono", hidden: "" }, "No conversations yet");
  const failed = el("p", { class: "history-failed", role: "alert" });
  const liveNote = el("p", { class: "resume-note live-note", hidden: "" }, LIVE_NOTE);
  const more = button("Show older conversations", { class: "more-history" }, () => older());
  const node = el("section", { class: "history", "aria-labelledby": "history-title" },
    el("div", { class: "history-head" },
      el("h3", { id: "history-title", class: "eyebrow" }, "Conversations"), count),
    liveNote, empty, list, failed, more);
  const listed = new Map(); // run id -> its entry
  const shown = new Map(); // run id -> the run as that entry shows it
  const runs = new Map(); // run id -> the run
  const options = new Map(); // run id -> what the server says it can be continued with
  const keys = new Map(); // run id -> the key of a resume not known to have failed
  const resuming = new Set();
  let asking = false;
  let wasLive = false;
  let next = "";
  let reading = null;

  const live = () => [...runs.values()].some((run) => run.state !== "ended");
  const draw = (run) => entry(card, run, { live: live(), options: options.get(run.id) }, act, readOnly);

  // Draws an entry again, keeping the keyboard on the control it was on.
  function redraw(id) {
    const before = listed.get(id);
    if (!before) return;
    const kept = before.contains(document.activeElement) ? document.activeElement.className : null;
    const note = before.querySelector(".resume-error");
    const item = draw(runs.get(id));
    // Move the note's own nodes, so a Jump to live conversation button survives.
    if (note) item.querySelector(".resume-error").replaceChildren(...note.childNodes);
    before.replaceWith(item);
    listed.set(id, item);
    if (kept !== null) (item.querySelector(`.${kept.split(" ")[0]}`) ?? item.querySelector("a"))?.focus({ preventScroll: true });
  }

  // A live run holds the card: no entry offers a resume, and one note says why.
  function refreshAll(fresh = []) {
    const now = live();
    liveNote.hidden = !now || ![...runs.values()].some((run) => run.state === "ended");
    if (now !== wasLive) {
      wasLive = now;
      for (const id of listed.keys()) if (!fresh.includes(id)) redraw(id);
    }
    if (!now) ask();
  }

  // Reads what each ended entry can be continued with, one at a time.
  async function ask() {
    if (asking || readOnly) return;
    asking = true;
    try {
      for (const [id, run] of runs) {
        if (live() || run.state !== "ended" || options.has(id)) continue;
        try {
          options.set(id, await loadResume(card, id, Boolean(run.remote)));
        } catch (error) {
          console.warn(error);
          options.set(id, resumeLoadFailure(run, error));
        }
        redraw(id);
      }
    } finally {
      asking = false;
    }
  }

  function say(id, message) {
    const note = listed.get(id)?.querySelector(".resume-error");
    if (note) note.textContent = message;
  }

  const act = {
    open,
    change: (run) => change(run),
    async resume(run) {
      if (resuming.has(run.id)) return;
      resuming.add(run.id);
      say(run.id, "");
      const key = keys.get(run.id) ?? crypto.randomUUID();
      keys.set(run.id, key);
      try {
        const target = run.remote ? { targetId: run.remote.target, permission: options.get(run.id)?.permission } : {};
        const made = await resumeRun(card, run.id, { key, mode: "native", ...target });
        keys.delete(run.id);
        resumed(made);
      } catch (failure) {
        console.error(failure);
        if (failure.run?.state === "ended" || (failure.code !== "timeout" && failure.status < 500)) keys.delete(run.id);
        if (failure.code === "card_busy" && failure.run) {
          say(run.id, RESUME_ERRORS.card_busy);
          const go = button("Jump to live conversation", { class: "jump" }, () => jump(failure.run));
          listed.get(run.id)?.querySelector(".resume-error")?.append(" ", go);
          options.set(run.id, { live: failure.run });
        } else {
          say(run.id, RESUME_ERRORS[failure.code] ?? RESUME_ERRORS.launch_failed);
          // The session could not be forked: only a change of agent can go on.
          if (["native_unavailable", "no_session", "no_fork", "pending_context"].includes(failure.code)) {
            options.set(run.id, { native: false, nativeReason: failure.code === "native_unavailable" ? "no_session" : failure.code });
          } else if (run.remote && failure.code === "mode_changed") {
            options.delete(run.id);
            ask();
          }
        }
        redraw(run.id);
      } finally {
        resuming.delete(run.id);
      }
    },
  };

  function add(page) {
    const added = [];
    for (const run of page.runs) {
      if (listed.has(run.id)) continue;
      runs.set(run.id, run);
      const item = draw(run);
      listed.set(run.id, item);
      shown.set(run.id, JSON.stringify(run));
      added.push(item);
    }
    list.append(...added);
    next = page.next ?? "";
    count.textContent = String(page.total);
    empty.hidden = listed.size > 0;
    list.hidden = listed.size === 0;
    more.hidden = !next;
    failed.replaceChildren();
    // The entries just drawn already know whether a run is live.
    refreshAll(added.map((item) => item.dataset.run));
    return added;
  }

  // Reads the page that follows, or the first again after a failure. Resolves to
  // the entries added, or to nothing if it could not be read.
  function older() {
    reading ??= (async () => {
      try {
        const page = await loadHistory(card, next);
        let added;
        // A control that has gone hands focus to the first entry it brought.
        keepFocus(() => { added = add(page); }, () => added[0]?.querySelector("a"));
        return added;
      } catch (error) {
        console.warn(error);
        keepFocus(fail, () => failed.querySelector("button"));
        return null;
      } finally {
        reading = null;
      }
    })();
    return reading;
  }

  // Applies a change to the list. Focus moves only if the change takes away the
  // control that has it now, which need not be the one that asked for the read.
  function keepFocus(change, instead) {
    const active = node.contains(document.activeElement) ? document.activeElement : null;
    change();
    if (active && (!active.isConnected || active.hidden)) instead()?.focus();
  }

  function fail() {
    const retry = button("Retry", {}, () => older());
    failed.replaceChildren("Couldn’t load conversations.", retry);
    more.hidden = true;
  }

  // Brings an entry up to date, as when its run ends or is summarized.
  function update(run) {
    const before = listed.get(run.id);
    const now = JSON.stringify(run);
    if (!before || shown.get(run.id) === now) return;
    runs.set(run.id, run);
    redraw(run.id);
    shown.set(run.id, now);
    refreshAll();
  }

  // Follows the listed runs for as long as the details are open. Pages move as
  // runs start and end, so each round reads from the first page and follows the
  // cursors it is given now until every listed run has been seen again.
  async function follow() {
    if (!node.isConnected) return;
    try {
      if (!document.hidden) {
        const unseen = new Set(listed.keys());
        const asked = new Set();
        let before = "";
        while (unseen.size && !asked.has(before)) {
          asked.add(before);
          const page = await loadHistory(card, before);
          for (const run of page.runs) {
            unseen.delete(run.id);
            update(run);
          }
          before = page.next ?? "";
          if (!before) break;
        }
      }
    } catch (error) {
      console.warn(error); // what is shown stays, and the next round tries again
    }
    setTimeout(follow, REFRESH);
  }
  setTimeout(follow, REFRESH);

  if (first) add(first);
  else {
    list.hidden = true;
    more.hidden = true;
    fail();
  }

  async function focus(run) {
    // Only while the user has not moved on from where the details opened.
    const from = document.activeElement;
    while (!listed.has(run) && next) {
      if (!await older()) return;
    }
    const link = listed.get(run)?.querySelector("a");
    if (!link || !node.isConnected || (document.activeElement !== from && document.activeElement !== document.body)) return;
    link.focus();
    link.scrollIntoView({ block: "nearest" });
  }

  return { node, focus };
}
