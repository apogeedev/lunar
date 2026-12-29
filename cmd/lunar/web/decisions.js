// The controls for a live run’s blocking request and async questions.
// The transcript recaps each resolution reported by the runtime.
import { loadInteraction, respondRequest } from "./adapter.js";
import {
  answered, closedState, decisions, deliveryState, emptyEntry, failureText, otherActive, pendingHeading, questionSpec, reply,
} from "./decision-model.js";
import { button, el } from "./dom.js";
import { beforeQuit, scoped } from "./platform.js";

const POLL_MS = 1000;
// A runtime that has not confirmed by now is worth looking at.
const SLOW_MS = 30000;

// Kept outside any view, so that edits survive navigation and reload, and one
// request being sent never locks or unlocks another.
const drafts = new Map(); // "run/request" -> { questions, entries }
const sending = new Set(); // "run/request"

const storageKey = (key) => scoped(`lunar-draft:${key}`);

function findDraft(key) {
  if (drafts.has(key)) return drafts.get(key);
  try {
    return JSON.parse(sessionStorage.getItem(storageKey(key)));
  } catch (error) {
    console.warn(error);
    return null;
  }
}

// The entries typed for a request. `former` is the temporary id its own id
// replaced, whose draft moves over only if it was for the very same questions.
function readDraft(key, questions, former) {
  const asked = JSON.stringify(questions);
  const fits = (draft) => draft?.questions === asked;
  let draft = findDraft(key);
  const migrated = !fits(draft) && former && fits(findDraft(former));
  if (migrated) draft = findDraft(former);
  if (!fits(draft)) draft = { questions: asked, entries: questions.map(emptyEntry) };
  drafts.set(key, draft);
  if (migrated) {
    saveDraft(key);
    dropDraft(former);
  }
  return draft.entries;
}

const unsaved = new Set(); // keys whose last write failed

function saveDraft(key) {
  try {
    sessionStorage.setItem(storageKey(key), JSON.stringify(drafts.get(key)));
    unsaved.delete(key);
  } catch (error) {
    console.warn(error);
    unsaved.add(key);
  }
}

// A switch of board reloads the window, which would drop what storage would not
// take. So it first tries again, and refuses, keeping the page, if it still fails.
beforeQuit(() => {
  for (const key of [...unsaved]) {
    if (drafts.has(key)) saveDraft(key);
    else unsaved.delete(key);
  }
  if (unsaved.size) throw new Error("Answers to a request that aren’t sent yet couldn’t be saved.");
});

function dropDraft(key) {
  drafts.delete(key);
  unsaved.delete(key);
  try {
    sessionStorage.removeItem(storageKey(key));
  } catch (error) {
    console.warn(error);
  }
}

// Share one poll across the blocking request and all async question boxes.
export function decisionPanel(run, { rich, code, place, leave, showing }) {
  const questions = el("div", { class: "async-questions" });
  const boxes = new Map();
  const resolved = new Map();
  const blocking = decisionBox(run, { rich, code, leave, place, respond });
  let remoteBlocked = Boolean(run.remote && (run.disconnected || run.remote.stop));
  let revalidate = Boolean(run.remote);
  let closed = false;
  let ended = false;
  let timer;
  let reading = false;
  let refresh = false;
  let generation = 0;

  const sized = new ResizeObserver(() => blocking.root.closest(".transcript")?.style.setProperty("--decision-height", `${blocking.root.offsetHeight}px`));
  sized.observe(blocking.root);

  function paint() {
    const blocked = remoteBlocked || revalidate;
    const ids = [blocking.paint(blocked)];
    for (const box of boxes.values()) ids.push(box.paint(blocked));
    showing(ids.filter(Boolean));
  }

  function apply(view) {
    generation++;
    revalidate = Boolean(view.run.remote && (view.run.disconnected || view.run.remote.stop));
    ended ||= view.run.state === "ended";
    const open = ended ? [] : view.questions ?? [];
    place(() => {
      if (ended) blocking.clearFailure();
      blocking.state = ended ? null : view.request ?? (view.awaiting && { ...view.awaiting, closed: true });
      const seen = new Set();
      let next = null;
      for (const state of open.toReversed()) {
        if (resolved.has(state.id)) continue;
        seen.add(state.id);
        let box = boxes.get(state.id);
        if (!box) {
          box = decisionBox(run, { rich, code, leave, place, respond, asyncQuestion: true });
          boxes.set(state.id, box);
          questions.insertBefore(box.root, next);
        }
        box.state = state;
        next = box.root;
      }
      for (const [id, box] of boxes) {
        if (!seen.has(id) && !box.state.withdrawn) box.state = { ...box.state, inactive: true };
      }
      paint();
      if (ended) {
        blocking.root.remove();
        sized.disconnect();
      }
    });
  }

  async function respond(box, payload, answer) {
    const asked = generation;
    const { id } = box.state;
    try {
      const view = await respondRequest(run.id, payload.id, answer);
      if (closed) return;
      // A POST response may precede a newer poll or another box's response.
      if (asked === generation) apply(view);
      else if (box.state?.id === id && !box.state.inactive && !box.state.withdrawn &&
          !deliveryState(box.state.answer).locked) {
        const answer = view.questions?.find((question) => question.id === id)?.answer;
        box.state = deliveryState(answer).locked ? { ...box.state, answer } : { ...box.state, inactive: true };
      }
    } catch (error) {
      if (closed) return;
      console.warn(error);
      box.fail(id, error.code);
      if (run.remote) {
        revalidate = true;
        generation++;
      }
    } finally {
      if (!closed) {
        refresh = true;
        read();
      }
    }
  }

  async function read() {
    clearTimeout(timer);
    if (closed || ended || reading) return;
    reading = true;
    refresh = false;
    const asked = generation;
    try {
      const view = await loadInteraction(run.id);
      if (!closed && asked === generation) apply(view);
    } catch (error) {
      console.warn(error);
      if (!closed && run.remote && asked === generation) {
        revalidate = true;
        place(paint);
      }
    }
    reading = false;
    if (!closed && !ended) timer = setTimeout(read, refresh ? 0 : POLL_MS);
  }

  queueMicrotask(read);
  return {
    root: blocking.root,
    questions,
    update(next, observing) {
      if (next.state === "ended" && !ended) {
        apply({ run: next });
        clearTimeout(timer);
        return;
      }
      if (!next.remote) return;
      const blocked = Boolean(!observing || next.disconnected || next.remote.stop);
      if (blocked === remoteBlocked) return;
      remoteBlocked = blocked;
      revalidate = true;
      generation++;
      place(paint);
    },
    // Called while drawing the transcript, already inside keepingPlace.
    confirmed(ids, outcomes) {
      for (const id of ids) dropDraft(`${run.id}/${id}`);
      blocking.confirmed(ids);
      for (const [id, outcome] of outcomes) {
        if (resolved.get(id) === outcome) continue;
        resolved.set(id, outcome);
        const box = boxes.get(id);
        if (!box) continue;
        if (outcome === "withdrawn") {
          box.state = { ...box.state, withdrawn: true };
        } else {
          if (box.root.contains(document.activeElement)) leave();
          box.root.remove();
          boxes.delete(id);
        }
      }
      paint();
    },
    close() {
      closed = true;
      sized.disconnect();
      clearTimeout(timer);
    },
  };
}

function decisionBox(run, { rich, code, place, leave, respond, asyncQuestion = false }) {
  const heading = el("h3", { tabindex: "-1" });
  const body = el("div", { class: "decision-body" });
  const status = el("p", { class: "decision-status", role: "status" });
  const notice = el("p", { class: "notice", role: "alert" });
  const dismiss = button("Dismiss message", { class: "dismiss" }, () => place(() => {
    failed = null;
    leave();
    paint(blocked);
  }));
  const form = el("div", { class: "request pending", hidden: "" }, heading, body, status);
  const message = el("div", { class: "decision-failure", hidden: "" }, notice, ...(asyncQuestion ? [] : [dismiss]));
  const root = el("section", {
    class: "decision", "aria-label": asyncQuestion ? "Codex question" : "Waiting for you",
    ...(asyncQuestion && { "data-anchor": "" }),
  }, message, form);

  let shown = null; // { id, key, signature, controls, ready, since }
  let failed = null;
  let blocked = false;

  // Escape here only steps out, answering nothing.
  root.addEventListener("keydown", (event) => {
    if (event.key !== "Escape" || event.isComposing) return;
    event.preventDefault();
    leave();
  });

  async function send(answer) {
    const { state } = box;
    if (!shown || blocked || state.closed || state.inactive || state.withdrawn || failed?.stale ||
        deliveryState(state.answer).locked || sending.has(shown.key)) return;
    const { key, payload } = shown;
    sending.add(key);
    failed = null;
    heading.focus({ preventScroll: true });
    place(() => paint(blocked));
    await respond(box, payload, answer);
    sending.delete(key);
    if (root.isConnected) place(() => paint(blocked));
  }

  function questionForm(payload, key) {
    const questions = payload.questions;
    const entries = readDraft(key, questions, payload.replaces && `${run.id}/${payload.replaces}`);
    const specs = questions.map((q) => questionSpec(run.runtime, q, payload.async));
    const answerable = specs.every((spec) => spec.options.length || spec.custom !== "none");
    const progress = el("p", { class: "progress", "aria-live": "polite" });
    const controls = [];
    const fields = questions.map((q, i) => {
      const spec = specs[i];
      const entry = entries[i];
      const type = spec.multiple ? "checkbox" : "radio";
      const name = `q-${key}-${i}`;
      const inputs = [];
      let other, text;
      const sync = () => {
        const custom = payload.async ? entry.other : otherActive(spec, entry);
        for (const [input, label] of inputs) input.checked = entry.selected.includes(label) && (spec.multiple || !custom);
        if (other) other.checked = custom;
        saveDraft(key);
        count();
      };
      const choice = (input, label, extra) => {
        controls.push(input);
        const id = `${name}-${controls.length}`;
        input.id = id;
        const about = el("div", { class: "about", id: `${id}-about` }, ...extra);
        if (extra.length) input.setAttribute("aria-describedby", about.id);
        return el("div", { class: "choice" }, input, el("label", { for: id }, label), about);
      };
      const rows = spec.options.map((option) => {
        const input = el("input", { type, name });
        inputs.push([input, option.label]);
        input.addEventListener("change", () => {
          if (spec.multiple) {
            entry.selected = entry.selected.filter((label) => label !== option.label);
            if (input.checked) entry.selected.push(option.label);
          } else {
            entry.selected = [option.label];
            entry.other = false;
          }
          sync();
        });
        return choice(input, option.label, [
          ...(option.description ? [el("p", {}, option.description)] : []),
          ...(option.preview ? [code(option.preview)] : []),
        ]);
      });
      if (spec.custom !== "none") {
        text = el(spec.multiline ? "textarea" : "input", {
          class: "custom-text text-field", "aria-label": `${spec.custom === "notes" ? "Notes" : spec.options.length ? "Other answer" : "Answer"} for: ${q.question}`,
          ...(spec.multiline ? { rows: "2" } : { type: "text" }),
        });
        text.value = entry.text;
        controls.push(text);
        text.addEventListener("input", () => {
          entry.text = text.value;
          if (spec.custom === "other") entry.other = true;
          if (payload.async) entry.selected = [];
          sync();
        });
      }
      if (spec.custom === "other" && (!payload.async || spec.options.length)) {
        other = el("input", { type, name });
        other.addEventListener("change", () => {
          entry.other = spec.multiple ? other.checked : true;
          if (payload.async) entry.selected = [];
          if (entry.other && !entry.text.trim()) text.focus();
          sync();
        });
        rows.push(choice(other, "Other", [text]));
      } else if (text) {
        rows.push(el("label", { class: "notes" }, payload.async ? "Your answer" : "Notes (optional)", text));
      }
      const field = el("fieldset", { class: "question" },
        el("legend", {}, q.header ? el("span", { class: "question-header" }, q.header) : "", q.question ?? ""),
        ...(payload.async && !spec.options.length ? [] : [el("p", { class: "hint" }, spec.multiple ? "Choose one or more." : "Choose one.")]),
        ...rows,
        ...(spec.limit ? [el("p", { class: "hint" }, spec.limit)] : []));
      queueMicrotask(sync);
      return field;
    });
    const submit = button(questions.length > 1 ? "Submit answers" : "Submit answer", { class: "primary submit" },
      () => send({ answers: specs.map((spec, i) => reply(spec, entries[i])) }));
    controls.push(submit);
    const actions = el("div", { class: "actions" }, submit);
    // Only OpenCode takes a refusal to answer.
    if (run.runtime === "opencode") {
      const refuse = button("Dismiss question", {}, () => send({ outcome: "reject" }));
      controls.push(refuse);
      actions.append(refuse);
    }
    function count() {
      const done = specs.filter((spec, i) => answered(spec, entries[i])).length;
      progress.textContent = `${done} of ${specs.length} answered`;
      submit.disabled = submit.dataset.locked === "true" || done < specs.length;
    }
    body.replaceChildren(progress, ...fields,
      answerable ? actions : el("p", {}, "Lunar can’t answer this form. Answer it in the runtime’s terminal."));
    return {
      controls,
      lock(locked, withdrawn) {
        for (const control of controls) {
          if (control.matches("textarea, input[type=text]")) {
            control.readOnly = withdrawn;
            control.disabled = locked && !withdrawn;
          } else control.disabled = locked;
        }
        submit.dataset.locked = String(locked);
        count();
      },
    };
  }

  function choiceForm(payload, text) {
    const controls = [];
    const rows = decisions(run.runtime, payload).map(({ label, original, weight, description, answer }, i) => {
      const control = button(label, { ...(weight && { class: weight }), ...(original && { title: original }) }, () => send(answer));
      controls.push(control);
      if (!description) return el("li", {}, control);
      const about = el("span", { class: "about", id: `decision-${i}` }, description);
      control.setAttribute("aria-describedby", about.id);
      return el("li", {}, control, about);
    });
    body.replaceChildren(
      ...(text ? [el("p", { class: "decision-text" }, text)] : []),
      ...(payload.command ? [code(String(payload.command))] : []),
      ...(payload.type !== "plan" ? []
        : [payload.plan ? rich(payload.plan, run) : el("p", {}, "The plan text is unavailable.")]),
      ...(payload.type === "plan" && payload.actions && !payload.actions.includes("approved")
        ? [el("p", {}, "Lunar can’t approve from this dialog. To approve, use the runtime’s terminal.")] : []),
      rows.length ? el("ul", { class: "decision-choices" }, ...rows)
        : el("p", {}, "No choices were offered to Lunar. Answer it in the runtime’s terminal."));
    return { controls, lock: (locked) => { for (const control of controls) control.disabled = locked; } };
  }

  function paint(remoteBlocked) {
    blocked = remoteBlocked;
    const { state } = box;
    const payload = state?.payload;
    const focused = root.contains(document.activeElement);
    if (!payload) {
      shown = null;
      body.replaceChildren();
    } else {
      const key = `${run.id}/${state.id}`;
      const signature = JSON.stringify(payload);
      if (shown?.key !== key || shown.signature !== signature) {
        const another = shown && shown.key !== key;
        shown = { id: state.id, key, signature, payload };
        form.dataset.request = state.id;
        form.dataset.type = payload.type;
        const { heading: title, text } = pendingHeading(run.runtime, payload);
        heading.textContent = title;
        Object.assign(shown, payload.type === "question" && payload.questions?.length
          ? questionForm(payload, key) : choiceForm(payload, text));
        if (another && focused) heading.focus({ preventScroll: true });
      }
      const delivery = (state.closed ? closedState : deliveryState)(state.answer, asyncQuestion);
      const busy = sending.has(shown.key);
      shown.since = !asyncQuestion && state.answer === "sending" ? shown.since ?? Date.now() : null;
      shown.lock(Boolean(busy || delivery.locked || blocked || state.inactive || state.withdrawn || failed?.stale), Boolean(state.withdrawn));
      form.classList.toggle("withdrawn", Boolean(state.withdrawn));
      const slow = shown.since && Date.now() - shown.since > SLOW_MS;
      const text = state.withdrawn ? "Codex moved on without this answer"
        : busy ? "Sending your answer…"
          : state.inactive ? "Waiting for Lunar to verify this request. Your entries are kept."
            : slow ? "Still unconfirmed. Lunar will not send it again; check the runtime."
              : blocked && !delivery.locked ? "Waiting for Lunar to verify this request. Your entries are kept."
              // The message above already says why it did not go through.
                : failed?.id === state.id && !delivery.locked ? "" : delivery.text;
      if (status.textContent !== text) status.textContent = text;
    }
    form.hidden = !payload;
    message.hidden = !failed || Boolean(state?.withdrawn && !failed.stale);
    if (failed && notice.textContent !== failed.text) notice.textContent = failed.text;
    root.hidden = !payload && !failed;
    if (focused && (root.hidden || !root.contains(document.activeElement))) {
      if (root.hidden || form.hidden) leave();
      else heading.focus({ preventScroll: true });
    }
    return state?.withdrawn ? null : shown?.id ?? null;
  }

  root.hidden = true;
  const box = {
    root,
    state: null,
    paint,
    fail(id, code) {
      const stale = asyncQuestion && code === "stale";
      failed = { id, text: stale ? "That question is no longer available. Nothing was answered." : failureText(code), stale };
    },
    clearFailure() { failed = null; },
    confirmed(ids) {
      if (failed && ids.includes(failed.id)) failed = null;
    },
  };
  return box;
}
