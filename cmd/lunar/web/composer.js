// The live end of a conversation: the follow-up composer, its one queued
// message, interrupting a turn and ending the session. Every call names the run,
// so nothing here can reach a later run of the same card.
import { cancelInput, endRun, interruptRun, loadInteraction, sendFollowUp } from "./adapter.js";
import { button, el } from "./dom.js";
import {
  accepted, attemptFor, cancelFor, cancelled, cancelling, canQueue, emptyDraft, escapeAction, isEmpty, maySend,
  reconcile, refused, rejected, turnActive,
} from "./followup.js";

const LIVE_MS = 1000;
const ENDED_MS = 5000;

// Drafts outlive the view and a reload. They belong to this tab, so tabs never
// overwrite each other, and are keyed by run, apart from any launch prompt, so
// another run of the card starts blank.
const memory = new Map(); // for when storage is unavailable
const key = (run) => `lunar.followup.${run}`;

function loadDraft(run) {
  try {
    const stored = sessionStorage.getItem(key(run));
    if (stored) return { ...emptyDraft, ...JSON.parse(stored) };
    if (!memory.has(run)) return emptyDraft;
  } catch (error) {
    console.warn(error);
  }
  return memory.get(run) ?? emptyDraft;
}

function saveDraft(run, draft) {
  memory.delete(run);
  try {
    if (isEmpty(draft)) sessionStorage.removeItem(key(run));
    else sessionStorage.setItem(key(run), JSON.stringify(draft));
  } catch (error) {
    console.warn(error);
    memory.set(run, draft);
  }
}

const change = (run, edit) => saveDraft(run, edit(loadDraft(run)));

// A tab opened from this one, or duplicated, starts with a copy of its storage.
// The pending withdrawals stay with the original, so their text comes back once.
// The original is recognised by two things: its window.name matches the id in
// storage, which a tab it opens does not get at any moment; and a document marks
// the storage only as it goes away, so a copy taken while it is open has no mark.
const HANDOVER = "lunar.handover";
const TAB = "lunar.tab";

function claimDrafts() {
  try {
    const marked = sessionStorage.getItem(HANDOVER);
    sessionStorage.removeItem(HANDOVER);
    // A discarded tab leaves no mark, but is still itself.
    if (document.wasDiscarded || (marked && window.name && window.name === sessionStorage.getItem(TAB))) return;
    for (const name of Object.keys(sessionStorage).filter((name) => name.startsWith(key("")))) {
      change(name.slice(key("").length), (draft) => ({ ...draft, cancels: [] }));
    }
    window.name = crypto.randomUUID();
    sessionStorage.setItem(TAB, window.name);
  } catch (error) {
    console.warn(error);
  }
}

claimDrafts();
addEventListener("pagehide", () => {
  try {
    sessionStorage.setItem(HANDOVER, "1");
  } catch (error) {
    console.warn(error);
  }
});
// Back from the page cache, the mark has no successor to reach: take it back.
addEventListener("pageshow", (event) => { if (event.persisted) claimDrafts(); });

const CANCEL_UNCONFIRMED = "Couldn’t confirm the cancel. Lunar will keep trying, and the text returns here once it succeeds.";

const SEND_REFUSED = {
  stale: "The agent’s request changed before this arrived. Check it, then send again.",
  conflict: "The queued message changed elsewhere. Check it, then send again.",
  invalid: "This can’t be sent: it holds control characters or is too long.",
};

// The composer of one run. `activity()` is the run's state as the header shows
// it, and `ended()` is called after the session was ended from here.
export function composer(first, { activity, ended }) {
  const id = first.id;
  let run = first;
  let view = null; // the interaction view last read
  let over = false;
  let closed = false;
  let busy = false;
  let writes = 0; // changes made from here; a read overlapping one is dropped
  let timer;
  let dialog = null;

  const input = el("textarea", { rows: "2", "aria-label": "Message", placeholder: "Send a follow-up…" });
  const send = button("Send", { class: "primary send" }, () => submit());
  const stop = button("Stop turn", { class: "stop-turn", hidden: "" }, () => interrupt());
  const end = button("End session", { class: "end-session" }, () => confirmEnd());
  const slots = el("div", { class: "inputs" });
  const notice = el("p", { class: "notice", role: "status" });
  const retry = button("Retry send", { class: "retry-send" }, () => resend());
  const attempted = el("span", { class: "typed" });
  const unconfirmed = el("div", { class: "input-slot unknown unconfirmed", hidden: "" },
    el("p", {}, "Lunar didn’t confirm this send. Retry it before sending anything else; it won’t be delivered twice."),
    el("p", {}, attempted), retry);
  const form = el("div", { class: "composer-row" }, input, el("div", { class: "composer-actions" }, send, stop));
  const hint = el("p", { class: "hint" }, "Enter sends · Shift+Enter adds a line · Esc takes back a queued message, then stops the turn");
  const root = el("div", { class: "composer" }, slots, unconfirmed, notice, form, hint);

  const say = (text) => { notice.textContent = text; };

  function resize() {
    input.style.height = "";
    if (input.value) input.style.height = `${Math.min(input.scrollHeight + 2, 200)}px`;
  }

  function showDraft() {
    const draft = loadDraft(id);
    if (input.value !== draft.text) {
      input.value = draft.text;
      resize();
    }
    unconfirmed.hidden = over || !draft.attempt;
    attempted.textContent = draft.attempt?.text ?? "";
  }

  function controls() {
    input.readOnly = busy;
    const queued = view?.queue?.state === "queued";
    const waits = queued || activity() !== "idle";
    send.textContent = queued ? "Replace queued" : waits ? "Queue" : "Send";
    send.disabled = busy || !canQueue(view) || !input.value.trim() || !maySend(loadDraft(id), input.value);
    retry.disabled = busy || !canQueue(view);
    stop.hidden = !turnActive(run, activity());
    stop.disabled = busy || !view;
    for (const node of slots.querySelectorAll("button")) node.disabled = busy;
  }

  function slot(kind, item) {
    if (!item || item.state === "delivered" || item.state === "cancelled") return null;
    const name = kind === "kickoff" ? "Your first message" : "Queued message";
    let status;
    const actions = [];
    if (over) {
      status = item.state === "queued" || item.state === "failed" ? "Not delivered" : "Delivery unconfirmed";
    } else if (item.state === "queued") {
      status = kind === "kickoff" ? "Sends when the agent is ready" : "Sends when the agent is idle";
      if (kind === "queue") actions.push(button("Cancel and edit", { class: "withdraw" }, () => withdraw(item.id, true)));
    } else if (item.state === "sending") {
      status = "Sending · waiting for the agent to confirm";
    } else {
      status = item.state === "failed" ? "Not delivered"
        : "Delivery unconfirmed · it may have reached the agent, and Lunar won’t send it again";
      actions.push(
        button("Move to composer", { class: "withdraw" }, () => withdraw(item.id, true)),
        button("Dismiss", { class: "dismiss" }, () => withdraw(item.id, false)),
      );
    }
    return el("div", { class: `input-slot ${item.state}`, "data-slot": kind },
      el("p", {}, el("strong", {}, name), ` · ${status}`), el("p", { class: "typed" }, item.text), ...actions);
  }

  let drawn = "";
  function draw() {
    if (closed) return;
    const draft = over ? loadDraft(id) : null;
    const signature = JSON.stringify([over, view?.kickoff, view?.queue, draft?.text, draft?.attempt]);
    if (signature !== drawn) {
      drawn = signature;
      const held = slots.contains(document.activeElement);
      const nodes = [slot("kickoff", view?.kickoff), slot("queue", view?.queue)].filter(Boolean);
      // What was never confirmed or never sent stays readable after the run has
      // gone. A send the queue slot already shows is not repeated.
      const left = (kind, name, status, text) => el("div", { class: "input-slot", "data-slot": kind },
        el("p", {}, el("strong", {}, name), ` · ${status}`), el("p", { class: "typed" }, text));
      const attempt = draft?.attempt;
      if (attempt && attempt.id !== view?.queue?.id) {
        nodes.push(left("attempt", "Unconfirmed send", "Delivery unconfirmed", attempt.text));
      }
      if (draft?.text && draft.text !== attempt?.text) {
        nodes.push(left("draft", "Unsent draft", "Not delivered", draft.text));
      }
      slots.replaceChildren(...nodes);
      if (held && !over) input.focus();
    }
    showDraft();
    if (!over) controls();
  }

  function apply(next) {
    view = next;
    change(id, (draft) => reconcile(draft, next));
    draw();
  }

  // Reads the interaction view, dropping an answer older than a change made here.
  async function read() {
    const before = writes;
    const next = await loadInteraction(id);
    if (closed || before !== writes) return null;
    apply(next);
    return next;
  }

  async function poll() {
    clearTimeout(timer);
    if (!busy) {
      try {
        for (const cancel of loadDraft(id).cancels) await settle(cancel);
        await read();
      } catch (error) {
        console.warn(error);
      }
    }
    clearTimeout(timer);
    if (!closed) timer = setTimeout(poll, over ? ENDED_MS : LIVE_MS);
  }

  // Runs one change at a time, then reads what became of it.
  async function act(task) {
    if (busy || over || closed) return;
    busy = true;
    writes++;
    say("");
    draw();
    try {
      await task();
    } catch (error) {
      console.warn(error);
      say("Couldn’t reach Lunar. Nothing was changed from here.");
    }
    busy = false;
    writes++;
    await poll();
    draw();
  }

  // Sends `attempt`, which stays in the draft until Lunar says what became of it.
  async function deliver(attempt) {
    try {
      const next = await sendFollowUp(id, attempt);
      change(id, (draft) => accepted(draft, attempt.id));
      view = next;
    } catch (error) {
      console.warn(error);
      if (!refused(error)) return; // the draft keeps the attempt, and says so
      change(id, (draft) => rejected(draft, attempt.id));
      say(SEND_REFUSED[error.code] ?? "Lunar refused that message. Your text is kept.");
    }
  }

  function submit() {
    const text = input.value;
    if (!text.trim() || !canQueue(view) || !maySend(loadDraft(id), text)) return;
    const replaces = view.queue?.state === "queued" ? view.queue.id : "";
    const request = view.request?.id ?? "";
    act(async () => {
      const attempt = attemptFor(loadDraft(id), { text, replaces, request }, () => crypto.randomUUID());
      change(id, (draft) => ({ ...draft, text, attempt }));
      await deliver(attempt);
    });
  }

  function resend() {
    const { attempt } = loadDraft(id);
    if (attempt && canQueue(view)) act(() => deliver(attempt));
  }

  // Asks for a withdrawal whose text is to come back. It is safe to repeat, and
  // stays in the draft until answered.
  async function settle(cancel) {
    try {
      const item = await cancelInput(id, cancel.input, cancel.op);
      writes++;
      change(id, (draft) => cancelled(draft, cancel.op, item.text));
      if (notice.textContent === CANCEL_UNCONFIRMED) say("");
    } catch (error) {
      console.warn(error);
      if (!refused(error)) {
        say(CANCEL_UNCONFIRMED);
        return;
      }
      change(id, (draft) => cancelled(draft, cancel.op));
      say("That message was already sent or taken back elsewhere, so it wasn’t returned here.");
    }
  }

  // Takes a queued or unresolved input out of its slot; `keep` returns its text
  // to the composer.
  async function cancel(inputID, keep) {
    if (!keep) {
      try {
        await cancelInput(id, inputID, crypto.randomUUID());
      } catch (error) {
        if (!refused(error)) throw error;
        say("That message changed elsewhere, so nothing was dismissed.");
      }
      return;
    }
    const wanted = cancelFor(loadDraft(id), inputID, () => crypto.randomUUID());
    change(id, (draft) => cancelling(draft, wanted));
    await settle(wanted);
  }

  function withdraw(inputID, keep) {
    act(() => cancel(inputID, keep)).then(() => { if (keep && !closed && !over) input.focus(); });
  }

  async function stopTurn(request) {
    try {
      view = await interruptRun(id, request);
    } catch (error) {
      console.warn(error);
      say(error.code === "stale" ? "Nothing was interrupted: the turn or its request changed."
        : error.code === "not_sent" ? "The interrupt wasn’t sent. Try again."
          : "Couldn’t confirm the interrupt.");
    }
  }

  function interrupt() {
    const request = view?.request?.id ?? "";
    act(() => stopTurn(request));
  }

  function escape() {
    const action = escapeAction(view, run, activity());
    if (action === "cancel") withdraw(view.queue.id, true);
    if (action !== "interrupt") return;
    const request = view.request?.id ?? "";
    act(async () => {
      // Another tab may have queued something: that comes back first.
      const now = await loadInteraction(id);
      apply(now);
      if (now.queue?.state === "queued") await cancel(now.queue.id, true);
      else await stopTurn(request);
    });
  }

  function confirmEnd() {
    if (dialog || over) return;
    const keep = button("Keep running", { autofocus: "" }, () => dialog.close());
    const failed = el("p", { class: "notice", role: "alert" });
    const confirm = button("End session", { class: "danger" }, async () => {
      confirm.disabled = keep.disabled = true;
      failed.textContent = "";
      try {
        await endRun(id);
        dialog?.close();
        ended();
      } catch (error) {
        console.warn(error);
        failed.textContent = "Couldn’t confirm the session ended. Try again.";
        confirm.disabled = keep.disabled = false;
      }
    });
    dialog = el("dialog", { class: "confirm end-confirm", "aria-labelledby": "end-title" },
      el("h2", { id: "end-title" }, "End this session?"),
      el("p", {}, "This stops the agent’s process for this run only. A queued message will not be sent. The transcript stays readable from the card."),
      failed,
      el("div", { class: "actions" }, keep, confirm));
    dialog.addEventListener("cancel", (event) => { if (confirm.disabled) event.preventDefault(); });
    dialog.addEventListener("close", () => {
      dialog.remove();
      dialog = null;
      if (!closed && !over) end.focus();
    });
    document.body.append(dialog);
    dialog.showModal();
  }

  input.addEventListener("input", () => {
    change(id, (draft) => ({ ...draft, text: input.value }));
    say("");
    resize();
    controls();
  });
  input.addEventListener("keydown", (event) => {
    if (event.key !== "Enter" || event.shiftKey || event.isComposing) return;
    event.preventDefault();
    if (!send.disabled) submit();
  });
  // Escape works from anywhere in the conversation, but never through a dialog.
  const onKey = (event) => {
    if (event.key !== "Escape" || event.repeat || event.isComposing || event.defaultPrevented) return;
    const section = root.closest(".conversation");
    if (over || document.querySelector("dialog") || !section?.checkVisibility()) return;
    if (event.target !== document.body && !section.contains(event.target)) return;
    event.preventDefault();
    if (!busy) escape();
  };
  document.addEventListener("keydown", onKey);

  draw();
  queueMicrotask(poll);

  return {
    root,
    end,
    get over() { return over; },
    // The run and its activity as last observed.
    update(next) {
      run = next;
      if (!over) controls();
    },
    // Leaves only what was not delivered, to be read.
    finish() {
      if (over) return;
      over = true;
      document.removeEventListener("keydown", onKey);
      dialog?.close();
      end.remove();
      form.remove();
      hint.remove();
      unconfirmed.remove();
      notice.remove();
      draw();
      poll();
    },
    close() {
      closed = true;
      clearTimeout(timer);
      document.removeEventListener("keydown", onKey);
      dialog?.close();
    },
  };
}
