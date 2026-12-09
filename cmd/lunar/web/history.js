// The conversations of a card in its details: the live run first, then the ended
// ones, newest first, each with a link to exactly that run. All recorded text goes
// through textContent.
import { loadHistory } from "./adapter.js";
import { RUNTIMES, chip, conversationHash, liveState } from "./conversation.js";
import { button, el } from "./dom.js";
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
  // A live run is still being written.
  return run.state === "ended" ? el("p", { class: "no-summary" }, "No summary") : "";
}

function entry(card, run, open) {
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
    open(run.id);
  });
  const state = ended ? el("span", { class: "ended" }, "ended") : chip(liveState(run));
  const from = run.parentRuntime ? [el("span", {}, `Continued from ${runtimeName(run.parentRuntime)}`)] : [];
  return el("li", { class: ended ? "" : "live", "data-run": run.id },
    el("div", { class: "entry-head" },
      el("strong", {}, runtimeName(run.runtime)),
      el("span", {}, [run.model, run.effort].filter(Boolean).join(" · ")),
      ...from,
      el("span", { class: "when" }, when),
      state),
    summary(run),
    el("div", { class: "entry-actions" }, link));
}

// The Conversations section of a card, from its first page of history, which is
// missing if it could not be read. `open(run)` shows a run. `focus(run)` brings
// the keyboard to its entry, reading further pages as needed.
export function cardConversations(card, first, open) {
  const count = el("span", { class: "mono" });
  const list = el("ul");
  const empty = el("p", { class: "no-history mono", hidden: "" }, "No conversations yet");
  const failed = el("p", { class: "history-failed", role: "alert" });
  const more = button("Show older conversations", { class: "more-history" }, () => older());
  const node = el("section", { class: "history", "aria-labelledby": "history-title" },
    el("div", { class: "history-head" },
      el("h3", { id: "history-title", class: "eyebrow" }, "Conversations"), count),
    empty, list, failed, more);
  const listed = new Map(); // run id -> its entry
  const shown = new Map(); // run id -> the run as that entry shows it
  let next = "";
  let reading = null;

  function add(page) {
    const added = [];
    for (const run of page.runs) {
      if (listed.has(run.id)) continue;
      const item = entry(card, run, open);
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
    const item = entry(card, run, open);
    const focused = before.contains(document.activeElement);
    before.replaceWith(item);
    listed.set(run.id, item);
    shown.set(run.id, now);
    if (focused) item.querySelector("a").focus({ preventScroll: true });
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
