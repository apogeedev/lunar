// The controls for the one request a live run is waiting on. Success is never
// claimed here: it is the runtime's resolved event, which the transcript recaps.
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

// `run` is the run shown. `rich` and `code` render recorded text, `place` runs a
// change while keeping the reader's place, `leave` moves focus back to the
// transcript, and `showing` is told the id of the request the controls show.
export function decisionPanel(run, { rich, code, place, leave, showing }) {
  const heading = el("h3", { tabindex: "-1" });
  const body = el("div", { class: "decision-body" });
  const status = el("p", { class: "decision-status", role: "status" });
  const notice = el("p", { class: "notice", role: "alert" });
  const dismiss = button("Dismiss message", { class: "dismiss" }, () => place(() => {
    failed = null;
    leave();
    paint();
  }));
  const form = el("div", { class: "request pending", hidden: "" }, heading, body, status);
  const message = el("div", { class: "decision-failure", hidden: "" }, notice, dismiss);
  const root = el("section", { class: "decision", "aria-label": "Waiting for you" }, message, form);

  let shown = null; // { id, key, signature, controls, ready, since }
  let remoteBlocked = Boolean(run.remote && (run.disconnected || run.remote.stop));
  let revalidate = Boolean(run.remote);
  let state = null; // the server's { id, answer, error, payload }
  let failed = null; // { id, text } of the last answer that did not go through
  let closed = false;
  let timer;
  let reading = false;
  let generation = 0; // of what was last applied, so an older read cannot undo it

  // What floats over the transcript has to stay clear of a pinned approval.
  const sized = new ResizeObserver(() => root.closest(".transcript")?.style.setProperty("--decision-height", `${root.offsetHeight}px`));
  sized.observe(root);

  // Escape here only steps out, answering nothing.
  root.addEventListener("keydown", (event) => {
    if (event.key !== "Escape" || event.isComposing) return;
    event.preventDefault();
    leave();
  });

  const apply = (view) => {
    generation++;
    revalidate = Boolean(view.run.remote && (view.run.disconnected || view.run.remote.stop));
    // One that can’t be answered now shows only why, or how its answer went.
    state = view.run.state === "ended" ? null
      : view.request ?? (view.awaiting && { ...view.awaiting, closed: true });
    place(paint);
  };

  async function send(answer) {
    if (!shown || remoteBlocked || revalidate || state?.closed) return;
    const { id, key, payload } = shown;
    if (sending.has(key)) return;
    sending.add(key);
    failed = null;
    // A disabled control would drop focus out of the conversation.
    heading.focus({ preventScroll: true });
    place(paint);
    const asked = generation;
    let view;
    try {
      view = await respondRequest(run.id, payload.id, answer);
    } catch (error) {
      console.warn(error);
      failed = { id, text: failureText(error.code) };
      if (run.remote) {
        revalidate = true;
        generation++;
      }
    }
    sending.delete(key);
    if (closed) return;
    // A response can arrive after polling has moved on to something newer,
    // which it must not replace.
    if (view && (asked === generation || state?.id === id)) apply(view);
    else {
      place(paint);
      read();
    }
  }

  function questionForm(payload, key) {
    const questions = payload.questions;
    const entries = readDraft(key, questions, payload.replaces && `${run.id}/${payload.replaces}`);
    const specs = questions.map((q) => questionSpec(run.runtime, q));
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
        const custom = otherActive(spec, entry);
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
          class: "custom-text text-field", "aria-label": `${spec.custom === "notes" ? "Notes" : "Other answer"} for: ${q.question}`,
          ...(spec.multiline ? { rows: "2" } : { type: "text" }),
        });
        text.value = entry.text;
        controls.push(text);
        text.addEventListener("input", () => {
          entry.text = text.value;
          if (spec.custom === "other") entry.other = true;
          sync();
        });
      }
      if (spec.custom === "other") {
        other = el("input", { type, name });
        other.addEventListener("change", () => {
          entry.other = spec.multiple ? other.checked : true;
          if (entry.other && !entry.text.trim()) text.focus();
          sync();
        });
        rows.push(choice(other, "Other", [text]));
      } else if (text) {
        rows.push(el("label", { class: "notes" }, "Notes (optional)", text));
      }
      const field = el("fieldset", { class: "question" },
        el("legend", {}, q.header ? el("span", { class: "question-header" }, q.header) : "", q.question ?? ""),
        el("p", { class: "hint" }, spec.multiple ? "Choose one or more." : "Choose one."),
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
      lock(locked) {
        for (const control of controls) control.disabled = locked;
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

  function paint() {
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
      const delivery = (state.closed ? closedState : deliveryState)(state.answer);
      const busy = sending.has(shown.key);
      shown.since = state.answer === "sending" ? shown.since ?? Date.now() : null;
      const stale = remoteBlocked || revalidate;
      shown.lock(busy || delivery.locked || stale);
      const slow = shown.since && Date.now() - shown.since > SLOW_MS;
      const text = busy ? "Sending your answer…"
        : slow ? "Still unconfirmed. Lunar will not send it again; check the runtime."
          : stale && !delivery.locked ? "Waiting for Lunar to verify this request. Your entries are kept."
          // The message above already says why it did not go through.
          : failed?.id === state.id && !delivery.locked ? "" : delivery.text;
      if (status.textContent !== text) status.textContent = text;
    }
    form.hidden = !payload;
    message.hidden = !failed;
    if (failed && notice.textContent !== failed.text) notice.textContent = failed.text;
    root.hidden = !payload && !failed;
    if (focused && (root.hidden || !root.contains(document.activeElement))) {
      if (root.hidden || form.hidden) leave();
      else heading.focus({ preventScroll: true });
    }
    showing(shown?.id ?? null);
  }

  async function read() {
    clearTimeout(timer);
    if (closed || reading) return;
    reading = true;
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
    clearTimeout(timer);
    if (!closed) timer = setTimeout(read, POLL_MS);
  }

  root.hidden = true;
  queueMicrotask(read);
  return {
    root,
    update(next, observing) {
      if (!next.remote) return;
      const blocked = Boolean(!observing || next.disconnected || next.remote.stop);
      if (blocked === remoteBlocked) return;
      remoteBlocked = blocked;
      revalidate = true;
      generation++;
      place(paint);
    },
    // The transcript shows these requests as confirmed.
    confirmed(ids) {
      for (const id of ids) dropDraft(`${run.id}/${id}`);
      if (failed && ids.includes(failed.id)) {
        failed = null;
        place(paint);
      }
    },
    close() {
      closed = true;
      sized.disconnect();
      clearTimeout(timer);
    },
  };
}
