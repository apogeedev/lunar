// The live end of a conversation: the follow-up composer, a message that waits or
// is in doubt, interrupting a turn and ending the session. Every call names the run,
// so nothing here can reach a later run of the same card.
import { cancelInput, endRun, interruptRun, loadInteraction, resolveOrphan, sendFollowUp } from "./adapter.js";
import { button, clickSequence, dismissOutside, el, icon } from "./dom.js";
import { beforeQuit, scoped, switchActive } from "./platform.js";
import {
  accepted, attemptFor, cancelFor, cancelled, cancelling, canQueue, emptyDraft, escapeAction, hold, isEmpty, maySend,
  nothingPlaced, place, reconcile, refused, rejected, remoteEndState, turnActive, UNSUPPORTED,
} from "./followup.js";
import { ROUND, SEND } from "./launcher.js";

const SQUARE = "M4.5 3h7A1.5 1.5 0 0 1 13 4.5v7a1.5 1.5 0 0 1-1.5 1.5h-7A1.5 1.5 0 0 1 3 11.5v-7A1.5 1.5 0 0 1 4.5 3z";
const LIVE_MS = 1000;
const ENDED_MS = 5000;

// Drafts outlive the view and a reload. They belong to this tab, so tabs never
// overwrite each other, and are keyed by run, apart from any launch prompt, so
// another run of the card starts blank.
const memory = new Map(); // drafts storage would not take; newer than what it holds
const key = (run) => scoped(`lunar.followup.${run}`);

function loadDraft(run) {
  if (memory.has(run)) return memory.get(run);
  try {
    const stored = sessionStorage.getItem(key(run));
    if (stored) return { ...emptyDraft, ...JSON.parse(stored) };
  } catch (error) {
    console.warn(error);
  }
  return emptyDraft;
}

function store(run, draft) {
  try {
    if (isEmpty(draft)) sessionStorage.removeItem(key(run));
    else sessionStorage.setItem(key(run), JSON.stringify(draft));
    return true;
  } catch (error) {
    console.warn(error);
    return false;
  }
}

// Reports whether a reload would still find what is pending.
function saveDraft(run, draft) {
  memory.delete(run);
  if (store(run, draft)) return true;
  memory.set(run, draft);
  // Without the text it may still fit, so that a reload keeps what is pending
  // and does not bring older text back.
  return store(run, { ...draft, text: "" });
}

// A switch of board reloads the window, which would drop what storage would not
// take. So it first tries again, and refuses, keeping the page, if it still fails.
beforeQuit(() => {
  let lost = 0;
  for (const [run, draft] of [...memory]) {
    if (store(run, draft)) memory.delete(run);
    else lost++;
  }
  if (lost) throw new Error("Follow-up text that isn’t sent yet couldn’t be saved.");
});

// The sends whose first request is under way. They outlive a view too.
const flying = new Set();

const change = (run, edit) => saveDraft(run, edit(loadDraft(run)));

// Like `change`, but all of it is stored or none of it is applied.
function changeStored(run, edit) {
  if (!store(run, edit(loadDraft(run)))) return false;
  memory.delete(run);
  return true;
}

// A tab holds a lock on each withdrawal it repeats, for as long as it is open,
// so that a tab holding a copy cannot take one from under it.
const owners = new Map(); // op -> { held: whether the lock was got, release }

function own(op) {
  if (!navigator.locks) return Promise.resolve(true);
  let owner = owners.get(op);
  if (owner) return owner.held;
  owner = {};
  owners.set(op, owner);
  owner.held = new Promise((answer) => {
    navigator.locks.request(scoped(`lunar.owner.${op}`), { ifAvailable: true }, (lock) => {
      answer(Boolean(lock));
      if (!lock) {
        owners.delete(op);
        return undefined;
      }
      return new Promise((release) => { owner.release = release; });
    }).catch((error) => {
      console.warn(error);
      owners.delete(op);
      answer(false);
    });
  });
  return owner.held;
}

function disown() {
  for (const owner of owners.values()) owner.release?.();
  owners.clear();
}

// A tab opened from this one, or duplicated, starts with a copy of its storage.
// Only the original repeats pending withdrawals by itself. It is recognised by
// two things: its window.name matches the id in storage, which a tab it opens
// does not get at any moment; and a document marks the storage only as it goes
// away, so a copy taken while it is open has no mark. The original can lose its
// name too, by visiting another site, so a tab that is not recognised keeps the
// withdrawals and offers them to be asked for.
const HANDOVER = "lunar.handover";
const TAB = "lunar.tab";

const storedRuns = () => Object.keys(sessionStorage)
  .filter((name) => name.startsWith(key(""))).map((name) => name.slice(key("").length));

function claimDrafts() {
  try {
    const marked = sessionStorage.getItem(HANDOVER);
    sessionStorage.removeItem(HANDOVER);
    // A discarded tab leaves no mark, but is still itself.
    if (document.wasDiscarded || (marked && window.name && window.name === sessionStorage.getItem(TAB))) {
      // Of every run, not only the one on screen.
      for (const run of storedRuns()) {
        for (const cancel of loadDraft(run).cancels) if (!cancel.held) own(cancel.op);
      }
      return;
    }
    for (const run of storedRuns()) change(run, hold);
    window.name = crypto.randomUUID();
    sessionStorage.setItem(TAB, window.name);
  } catch (error) {
    console.warn(error);
  }
}

claimDrafts();
addEventListener("pagehide", () => {
  disown();
  try {
    sessionStorage.setItem(HANDOVER, "1");
  } catch (error) {
    console.warn(error);
  }
});
// Back from the page cache, the mark has no successor to reach: take it back.
addEventListener("pageshow", (event) => { if (event.persisted) claimDrafts(); });

// The text of a withdrawal goes to one tab only, whichever has it first. The
// operations already answered are shared by the tabs. None is ever forgotten:
// Lunar goes on answering for it, and a copy may ask at any later time.
const TAKEN = scoped("lunar.taken");

function taken() {
  try {
    return JSON.parse(localStorage.getItem(TAKEN)) ?? [];
  } catch (error) {
    console.warn(error);
    return [];
  }
}

function record(ops) {
  try {
    localStorage.setItem(TAKEN, JSON.stringify(ops));
    return true;
  } catch (error) {
    console.warn(error);
    return false;
  }
}

// Runs `restore` unless another tab already had the text of `op`. The claim is
// recorded first: without it, or if `restore` cannot keep the text, nothing
// changes and the withdrawal stays to be asked for again.
function takeOnce(op, restore) {
  const claim = () => {
    const ops = taken();
    if (ops.includes(op)) return "elsewhere";
    if (!record([...ops, op])) return "unrecorded";
    if (restore()) return "restored";
    record(ops);
    return "unrecorded";
  };
  return navigator.locks ? navigator.locks.request(TAKEN, claim) : claim();
}

const CANCEL_UNCONFIRMED = "Couldn’t confirm the cancel. Lunar will keep trying, and the text returns here once it succeeds.";
const TEXT_UNSTORED = "The message is cancelled, but browser storage is full, so its text can’t be returned safely yet. Lunar will keep trying.";
const CANCEL_UNSTORED = "Browser storage is full, so the message wasn’t cancelled: its text could be lost. Free some space, then try again.";
const SEND_UNSTORED = "Browser storage is full, so this wasn’t sent: an unconfirmed send could be lost. Free some space, then try again.";
const OWNED = "Another open tab is still handling that cancel, so its text will return there.";

const LOST = "lost"; // a send whose request was not answered

const RELAY_PAUSED = {
  relay_updating: "Lunar is checking relay ownership.",
  recovery_required: "Lunar couldn’t confirm relay recovery.",
};

const SEND_REFUSED = {
  relay_updating: `${RELAY_PAUSED.relay_updating} Nothing was sent, and your text is kept.`,
  recovery_required: `${RELAY_PAUSED.recovery_required} Nothing was sent, and your text is kept.`,
  stale: "The agent’s request changed before this arrived. Check it, then send again.",
  conflict: "The queued message changed elsewhere or was already sent. Check before sending again.",
  invalid: "This can’t be sent: it holds control characters or is too long.",
};

// The composer of one run. `activity()` is the run's state as the header shows
// it, and `ended(run)` is called when the composer confirms the session ended.
// `record()` is what the transcript holds (see `place`), which draws the messages given to
// `show` and leaves out the events from the one given with them on; `sent()` is
// called just before it is given one sent from here.
export function composer(first, { activity, ended, record, show, sent, paused }) {
  const id = first.id;
  let run = first;
  let view = null; // the interaction view last read
  let asked = false; // whether a first read of it has been answered, or failed
  let placed = nothingPlaced; // where each message shows
  let holding; // the timer of a message held for an idle agent
  let typable = false; // whether the change under way leaves the input open
  let over = false;
  let closed = false;
  let busy = false;
  let writes = 0; // changes made from here; a read overlapping one is dropped
  let timer;
  let dialog = null;
  let orphan = null;
  let ending = false;
  let endRequested = false;
  let recovering = false;
  let recoveryBusy = false;
  let endState = "available";
  const orphanQuestion = "Target offline, orphan session ?";

  const input = el("textarea", { rows: "2", "aria-label": "Message", placeholder: "Send a follow-up…" });
  const send = button("", { class: "send" }, () => submit());
  send.append(icon(SEND, 13, 1.9, ROUND));
  const stop = button("", { class: "stop-turn", "aria-label": "Stop turn", title: "Stop turn (Esc)", hidden: "" }, () => interrupt());
  stop.append(icon(SQUARE, 10, 0, { fill: "currentColor" }));
  const end = button("End session", { class: "end-session" }, () => endSession());
  const recoveryEnd = button("End", {}, () => endSession());
  const slots = el("div", { class: "inputs" });
  const notice = el("p", { class: "notice", role: "status" });
  const retry = button("Retry send", { class: "retry-send" }, () => resend());
  const attempted = el("span", { class: "typed" });
  const unconfirmed = el("div", { class: "input-slot unknown unconfirmed", hidden: "" },
    el("p", {}, "Lunar didn’t confirm this send. Retry it before sending anything else; it won’t be delivered twice."),
    el("p", {}, attempted), retry);
  const mirror = el("div", { class: "composer-mirror", "aria-hidden": "true" });
  const form = el("div", { class: "composer-row" }, input, mirror, el("div", { class: "composer-actions" }, stop, send));
  const root = el("div", { class: "composer" }, slots, unconfirmed, notice, form);

  const say = (text) => { notice.textContent = text; };

  // Measures the text in the mirror: shrinking the input to measure it would let
  // the transcript above grow for a moment and lose its place.
  function resize() {
    let height = "";
    if (input.value) {
      // Ten lines already pass the cap, so a long draft costs no more than that.
      // The newline added at the end takes no line of its own.
      mirror.textContent = `${input.value.split("\n", 10).join("\n")}\n`;
      const needed = mirror.scrollHeight;
      mirror.textContent = "";
      if (!needed) return; // not on the page yet
      height = `${Math.min(Math.max(needed, 56), 200)}px`; // two rows at least
    }
    if (input.style.height !== height) input.style.height = height;
    // A scrollbar from before the input grew can stay, as the text wraps to make
    // room for it and then overflows. Laying out once without it lets it go.
    if (input.clientWidth < input.offsetWidth && parseFloat(height) < 200) {
      input.style.overflow = "hidden";
      input.getBoundingClientRect();
      input.style.overflow = "";
    }
  }

  function showDraft() {
    const draft = loadDraft(id);
    if (input.value !== draft.text) {
      input.value = draft.text;
      resize();
    }
    unconfirmed.hidden = over || !asked || !draft.attempt || flying.has(draft.attempt.id);
    attempted.textContent = draft.attempt?.text ?? "";
  }

  // A continued run that has not been spoken to yet asks what comes next.
  const fresh = () => Boolean(run.lineage) && !view?.kickoff && !view?.queue && !loadDraft(id).attempt;

  // A message shown as sent is not to be replaced, though Lunar may still hold it.
  const settling = () => view?.queue?.state === "queued" && !placed.boxes.has("queue");

  function controls() {
    input.readOnly = busy && !typable;
    const queued = placed.boxes.has("queue") && view.queue.state === "queued";
    const waits = queued || offline() || activity() !== "idle";
    input.placeholder = fresh() ? "What would you like to do next?"
      : queued ? "Replace the queued message…" : waits ? "Queue a follow-up…" : "Send a follow-up…";
    const label = queued ? "Replace queued" : waits ? "Queue" : "Send";
    send.setAttribute("aria-label", label);
    send.title = `${label} (↵) · ⇧↵ new line`;
    paintEnd();
    const held = paused();
    send.disabled = held || busy || settling() || !canQueue(view) || !input.value.trim() || !maySend(loadDraft(id), input.value);
    retry.disabled = held || busy || !canQueue(view);
    stop.hidden = !turnActive(run, activity());
    stop.disabled = held || busy || !view || offline();
    for (const node of slots.querySelectorAll("button")) node.disabled = held || busy;
  }

  const offline = () => Boolean(run.remote && (run.disconnected || view?.run?.disconnected || activity() === "disconnected"));

  const gone = () => over || view?.run?.state === "ended";

  function slot(kind, item) {
    if (!placed.boxes.has(kind)) return null;
    const name = kind === "kickoff" ? "Your first message" : "Queued message";
    const refused = UNSUPPORTED[item.error] ? `Not delivered · ${UNSUPPORTED[item.error]}` : "Not delivered";
    let status;
    const actions = [];
    if (gone()) {
      status = item.state === "failed" ? refused : item.state === "queued" ? "Not delivered" : "Delivery unconfirmed";
    } else if (item.state === "queued") {
      status = offline() ? "Sends when the target is back and the agent is idle" : "Sends when the agent is idle";
      actions.push(button("Cancel and edit", { class: "withdraw" }, () => withdraw(item.id, true)));
    } else {
      status = item.state === "failed" ? refused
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
  // Draws every message where it belongs, box and transcript in one go.
  function arrange() {
    const { attempt: open, sent: recent } = loadDraft(id);
    const attempt = !over && open?.emptied && flying.has(open.id) ? open : null;
    const placementView = view && offline() ? { ...view, activity: "disconnected" } : view;
    placed = place(placed, { view: placementView, seen: view?.lastSeq, ended: gone(), attempt, sent: recent, lost: attempt ? undefined : open?.id, record: record(), now: Date.now() });
    clearTimeout(holding);
    if (placed.wait !== null) holding = setTimeout(refresh, placed.wait);
    const { cancels, ...current } = loadDraft(id);
    const draft = over ? current : null;
    const held = cancels.filter((cancel) => cancel.held);
    const signature = JSON.stringify([over, gone(), offline(), [...placed.boxes], view?.kickoff, view?.queue, draft?.text, draft?.attempt, held]);
    if (signature !== drawn) {
      drawn = signature;
      const focused = slots.contains(document.activeElement);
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
      for (const cancel of held) {
        nodes.push(el("div", { class: "input-slot unknown", "data-slot": "held" },
          el("p", {}, "A cancel was never confirmed. Take its text back here if this is the tab you want it in."),
          button("Take text back", { class: "recover" }, () => recover(cancel))));
      }
      slots.replaceChildren(...nodes);
      if (focused && !over) input.focus();
    }
    show(placed.bubbles, placed.hidden);
  }

  // For a change of the transcript or the time, which leaves the draft alone.
  function refresh() {
    if (closed) return;
    arrange();
    if (!over) controls();
  }

  function draw() {
    if (closed) return;
    arrange();
    showDraft();
    if (!over) controls();
  }

  // The last event known of. The view names one even before the transcript has
  // loaded, so the round of a message sent by then can be told from older ones.
  const latest = () => Math.max(record().last, view.lastSeq);

  function apply(next) {
    asked = true;
    view = next;
    observeEnd(next.run);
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
        for (const cancel of loadDraft(id).cancels) {
          if (!cancel.held) {
            if (!paused() && await own(cancel.op)) await settle(cancel);
          }
          else if (taken().includes(cancel.op)) change(id, (draft) => cancelled(draft, cancel.op));
        }
        await read();
      } catch (error) {
        console.warn(error);
        asked = true;
        draw();
      }
    }
    clearTimeout(timer);
    if (!closed) timer = setTimeout(poll, over ? ENDED_MS : LIVE_MS);
  }

  // Runs one change at a time, then reads what became of it. A task that returns
  // LOST is shown as unconfirmed before that, as the read can take long too.
  async function act(task) {
    if (busy || over || closed || paused()) return;
    busy = true;
    writes++;
    say("");
    draw();
    let outcome;
    try {
      outcome = await task();
    } catch (error) {
      console.warn(error);
      say("Couldn’t reach Lunar. Nothing was changed from here.");
    }
    busy = typable = false;
    writes++;
    if (outcome === LOST) draw();
    await poll();
    draw();
  }

  // Sends `attempt`, which stays in the draft until Lunar says what became of it.
  async function deliver(attempt) {
    try {
      const { text, replaces, request } = attempt;
      const next = await sendFollowUp(id, { id: attempt.id, text, replaces, request });
      change(id, (draft) => reconcile(accepted(draft, attempt.id), next));
      view = next;
      draw();
    } catch (error) {
      console.warn(error);
      if (!refused(error)) return LOST; // the draft keeps the attempt
      change(id, (draft) => rejected(draft, attempt.id));
      placed.marks.delete(attempt.id);
      draw();
      say(UNSUPPORTED[error.code] ? `Not sent. ${UNSUPPORTED[error.code]}` : SEND_REFUSED[error.code] ?? "Lunar refused that message. Your text is kept.");
    } finally {
      flying.delete(attempt.id);
    }
  }

  function submit() {
    const text = input.value;
    if (!text.trim() || settling() || !canQueue(view) || !maySend(loadDraft(id), text)) return;
    const replaces = view.queue?.state === "queued" ? view.queue.id : "";
    const request = view.request?.id ?? "";
    const before = loadDraft(id);
    const again = Boolean(before.attempt); // then that very attempt is repeated, as Retry does
    // An idle agent takes it at once, so it shows as sent before Lunar answers.
    const emptied = !again && !replaces && !offline() && activity() === "idle";
    const attempt = attemptFor(before, { text, replaces, request, after: latest(), sentAt: Date.now(), emptied }, () => crypto.randomUUID());
    act(async () => {
      if (!change(id, (draft) => ({ ...draft, text: emptied ? "" : text, attempt }))) {
        saveDraft(id, { ...before, text });
        say(SEND_UNSTORED);
        return;
      }
      if (!again) flying.add(attempt.id);
      if (emptied) {
        typable = true;
        sent();
        draw();
      }
      return deliver(attempt);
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
      const outcome = await takeOnce(cancel.op,
        () => changeStored(id, (draft) => cancelled(draft, cancel.op, item.text)));
      if (outcome === "unrecorded") {
        say(TEXT_UNSTORED);
        return;
      }
      if (outcome === "elsewhere") change(id, (draft) => cancelled(draft, cancel.op));
      if ([CANCEL_UNCONFIRMED, TEXT_UNSTORED].includes(notice.textContent)) say("");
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
    // This may be a copy of another tab's withdrawal: however it was reached,
    // it is asked about first.
    if (wanted.held) await recover(wanted);
    else await claim(wanted);
  }

  // Makes `wanted` this tab's withdrawal and asks for it.
  async function claim(wanted) {
    const before = loadDraft(id);
    // Held by this tab before the copy of any other tab could want it.
    const owned = await own(wanted.op);
    if (!owned) {
      say(OWNED);
      return;
    }
    if (!change(id, (draft) => cancelling(draft, wanted))) {
      saveDraft(id, before);
      say(CANCEL_UNSTORED);
      return;
    }
    await settle(wanted);
  }

  // Whether the tab that made a withdrawal is open and running.
  async function ownedElsewhere(op) {
    if (!navigator.locks || owners.has(op)) return false;
    const { held } = await navigator.locks.query();
    return held.some(({ name }) => name === scoped(`lunar.owner.${op}`));
  }

  // Asks again for a held withdrawal. A tab that is reloading looks the same as
  // one that has gone, so no wait can tell them apart: only the user can.
  async function recover(cancel) {
    const opener = clickSequence();
    say("");
    if (await ownedElsewhere(cancel.op)) {
      say(OWNED);
      return;
    }
    if (closed || dialog || switchActive()) return;
    const keep = button("Keep waiting", { autofocus: "" }, () => dialog.close());
    const take = button("Take it here", { class: "danger" }, () => {
      dialog.close();
      takeOver(cancel);
    });
    ask("take-confirm", "Take the text back here?",
      [el("p", {}, "Do this only if the tab where you cancelled is closed, or is this one. If that tab is still open or reloading, keep waiting: the text returns there.")],
      [keep, take], opener);
  }

  // An ended run still answers for a withdrawal made while it was live, and
  // `act` does nothing there.
  async function takeOver(cancel) {
    const wanted = () => !closed && loadDraft(id).cancels.some(({ op }) => op === cancel.op);
    if (paused() || !wanted()) return;
    if (!(await own(cancel.op))) say(OWNED);
    else if (!over) act(() => claim(cancel)).then(() => { if (!closed && !over) input.focus(); });
    else {
      change(id, (draft) => cancelling(draft, cancel));
      draw();
      await poll();
      draw();
    }
  }

  function withdraw(inputID, keep) {
    act(() => cancel(inputID, keep)).then(() => { if (keep && !closed && !over) input.focus(); });
  }

  async function stopTurn(request, unlessQueued) {
    try {
      view = await interruptRun(id, request, unlessQueued);
    } catch (error) {
      console.warn(error);
      if (error.code === "queued") return error.code;
      say(error.code === "stale" ? "Nothing was interrupted: the turn or its request changed."
        : Object.hasOwn(RELAY_PAUSED, error.code) ? `${RELAY_PAUSED[error.code]} The interrupt wasn’t sent, and your text is kept.`
        : error.code === "not_sent" ? "The interrupt wasn’t sent. Try again."
        : error.code === "remote_unreachable" ? "The machine can’t be reached. Nothing was interrupted."
        : error.code === "remote_machine_changed" ? "The SSH destination leads to another machine now. Nothing was interrupted."
        : error.code === "remote_relay_unsupported" ? "The relay on the machine is too old to interrupt the turn. Nothing was interrupted."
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
    if (action !== "interrupt" || offline()) return;
    const request = view.request?.id ?? "";
    act(async () => {
      // Another tab may have queued something: that comes back first.
      if (await stopTurn(request, true) !== "queued") return;
      const now = await loadInteraction(id);
      apply(now);
      if (now.queue?.state === "queued") await cancel(now.queue.id, true);
      else say("Nothing was interrupted: the queued message changed.");
    });
  }

  // Asks before something that cannot be undone.
  function ask(name, title, body, actions, opener = clickSequence()) {
    if (switchActive()) return; // the board is changing
    dialog = el("dialog", { class: `confirm ${name}`, "aria-labelledby": `${name}-title` },
      el("h2", { id: `${name}-title` }, title), ...body,
      el("div", { class: "actions" }, ...actions));
    dialog.addEventListener("close", () => {
      dialog.remove();
      dialog = null;
      if (!closed && !over) input.focus();
    });
    dismissOutside(dialog, { opener });
    document.body.append(dialog);
    dialog.showModal();
    return dialog;
  }

  function paintEnd() {
    end.disabled = paused() || ending || recoveryBusy || ["acknowledged", "ended"].includes(endState);
    recoveryEnd.disabled = end.disabled;
    const label = endState === "offered" ? orphanQuestion
      : endState === "acknowledged" ? "Stop pending" : recovering ? "End Session" : "End session";
    if (end.textContent !== label) end.textContent = label;
    for (const action of orphan?.querySelectorAll("button") ?? []) action.disabled = paused() || ending;
  }

  function observeEnd(next) {
    if (!next?.remote || next.id !== id || closed || over || endState === "ended") return;
    const state = remoteEndState(next);
    // A read started before End can still carry an earlier stop state.
    if (state === "ended" || state === "acknowledged" || endState === "available") endState = state;
    if (endState !== "offered") orphan?.close();
    paintEnd();
    if (endState === "ended") ended(next);
  }

  function confirmOrphan(opener) {
    if (dialog || closed || over || endState !== "offered") return;
    const prompt = ask("orphan-session", orphanQuestion, [
      el("p", {}, "Yes releases the local card. Remote work might continue, and Lunar will retry cleanup."),
      el("p", {}, "No or dismissal keeps the stop pending."),
      el("p", { class: "notice", role: "status" }),
    ], [
      button("No", { autofocus: "" }, () => answerOrphan("no")),
      button("Yes", { class: "danger" }, () => answerOrphan("yes")),
    ], opener);
    if (!prompt) return;
    orphan = prompt;
    prompt.addEventListener("cancel", (event) => {
      event.preventDefault();
      answerOrphan("dismiss");
    });
    prompt.addEventListener("close", () => { orphan = null; });
  }

  async function answerOrphan(decision) {
    if (ending || closed || over || endState !== "offered") return;
    ending = true;
    paintEnd();
    try {
      if (decision === "yes") {
        // Recheck the original run in case a late acknowledgement beat the click.
        observeEnd((await loadInteraction(id)).run);
      }
      if (!closed && !over && endState === "offered") {
        observeEnd(await resolveOrphan(id, decision));
        orphan?.close();
      }
    } catch (error) {
      console.warn(error);
      const status = orphan?.querySelector(".notice");
      if (status) status.textContent = "Couldn’t confirm your choice. Try again.";
    } finally {
      ending = false;
      if (!closed && !over) paintEnd();
    }
  }

  async function endSession() {
    if (closed || (over && !recovering) || end.disabled) return;
    const opener = clickSequence();
    endRequested = true;
    if (endState === "offered") {
      confirmOrphan(opener);
      return;
    }
    ending = true;
    paintEnd();
    say("");
    try {
      const next = await endRun(id);
      if (closed) return;
      if (run.remote) observeEnd(next);
      else {
        endState = "ended";
        ended(next);
      }
    } catch (error) {
      if (closed) return;
      if (run.remote && error.code === "remote_orphan_offer" && error.offer?.runId === id) {
        observeEnd(error.run);
        confirmOrphan(opener);
      } else {
        endRequested = false;
        console.warn(error);
        say("Couldn’t confirm the session ended. Try again.");
      }
    } finally {
      ending = false;
      if (!closed) paintEnd();
    }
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

  if (first.state !== "ended") observeEnd(first);
  draw();
  queueMicrotask(poll);

  return {
    root,
    end,
    recoveryEnd,
    setRecovery(available, busy) {
      recovering = available;
      recoveryBusy = busy;
      paintEnd();
    },
    get endConfirmed() { return endState === "ended"; },
    get over() { return over; },
    get endRequested() { return endRequested; },
    // The transcript has read events.
    refresh,
    // Puts the keyboard in the empty message box.
    focus() {
      if (!over) input.focus({ preventScroll: true });
    },
    // The run and its activity as last observed.
    update(next) {
      run = next;
      observeEnd(next);
      if (over) return;
      // A draft restored before the composer was on the page has no height yet.
      if (!input.style.height) resize();
      refresh();
    },
    // Leaves only what was not delivered, to be read.
    finish() {
      if (over) return;
      over = true;
      document.removeEventListener("keydown", onKey);
      dialog?.close();
      form.remove();
      unconfirmed.remove();
      say("");
      draw();
      poll();
    },
    close() {
      closed = true;
      clearTimeout(timer);
      clearTimeout(holding);
      document.removeEventListener("keydown", onKey);
      dialog?.close();
    },
  };
}
