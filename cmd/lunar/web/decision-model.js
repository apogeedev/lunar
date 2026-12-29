// What each runtime can be asked and told. A request is offered only the
// controls its runtime takes, and each type of request has its own answer.

// How one question of a runtime is answered. custom is "other" for free text
// that is a choice of its own, "notes" for text sent along with a choice, and
// "none" where no text can be given, `limit` then saying why if that is unusual.
export function questionSpec(runtime, question, asyncQuestion = false) {
  const options = question.options ?? [];
  const spec = { options, multiple: Boolean(question.multiple ?? question.multiSelect), multiline: true, custom: "none", limit: "" };
  if (runtime === "codex" && asyncQuestion) return { ...spec, multiple: false, custom: "other" };
  if (runtime === "codex") {
    spec.custom = options.length ? "notes" : "none";
    // Notes stand alone only where the form was seen to take them so.
    spec.alone = Boolean(question.other);
    if (options.length && !spec.alone) spec.limit = "Notes are sent along with a choice. Lunar can’t send them alone here.";
  }
  else if (runtime === "claude") {
    spec.multiline = false;
    if (!spec.multiple && options.some((option) => option.preview)) {
      spec.limit = "Claude Code takes no custom answer to a single choice with previews.";
    } else spec.custom = "other";
  } else if (question.custom) spec.custom = "other";
  return spec;
}

export const emptyEntry = () => ({ selected: [], other: false, text: "" });

const filled = (text) => text.trim() !== "";

// Whether the custom text of an entry is part of its answer. Blank text never
// is, so it leaves a listed choice as it was.
export const otherActive = (spec, entry) => spec.custom === "other" && entry.other && filled(entry.text);

// The reply an entry sends: listed choices in the order offered, and the text
// exactly as typed.
export function reply(spec, entry) {
  const listed = spec.options.map((option) => option.label).filter((label) => entry.selected.includes(label));
  if (spec.custom === "notes") return { selected: listed, text: filled(entry.text) ? entry.text : "" };
  if (!otherActive(spec, entry)) return { selected: listed, text: "" };
  return { selected: spec.multiple ? listed : [], text: entry.text };
}

export function answered(spec, entry) {
  const { selected, text } = reply(spec, entry);
  return selected.length > 0 || (text !== "" && spec.alone !== false);
}

// The choices a permission, selection or plan request offers, in order, each with
// the answer it sends. None is made up for a request that lists none. One shown
// under a shorter label than the runtime's own has that one as `original`.
export function decisions(runtime, request) {
  if (request.type === "plan") {
    // Claude Code says which of these its dialog takes, once it has been seen.
    const actions = request.actions ?? (runtime === "claude" ? [] : ["approved", "declined"]);
    return [
      { label: "Approve plan", answer: { outcome: "approved" } },
      { label: "Decline plan", answer: { outcome: "declined" } },
    ].filter((decision) => actions.includes(decision.answer.outcome));
  }
  const offered = (request.options ?? []).map((option) => ({
    label: String(option.label ?? option),
    description: option.description ?? "",
    // Codex picks a row of its dialog; the others name an outcome.
    answer: runtime === "codex" ? { answers: [{ selected: [option.label ?? String(option)] }] }
      : { outcome: option.id ?? option.label ?? String(option) },
  }));
  return runtime === "codex" && request.type === "permission" ? yesNo(offered) : offered;
}

// Codex's approval rows as Yes and No, then those that grant more than was asked
// for, in its own words. Without both of the first two, all stay as offered.
function yesNo(offered) {
  const yes = offered.find(({ label }) => label === "Yes, proceed");
  const no = offered.find(({ label }) => /^No\b/.test(label));
  if (!yes || !no) return offered;
  return [
    { ...yes, label: "Yes", original: yes.label, weight: "primary" },
    { ...no, label: "No", original: no.label },
    ...offered.filter((choice) => choice !== yes && choice !== no).map((choice) => ({ ...choice, weight: "quiet" })),
  ];
}

export const HEADINGS = { question: "Question", permission: "Tool permission", selection: "Input required", plan: "Plan decision" };

const CODEX_APPROVALS = {
  "Would you like to run the following command?": "Codex wants to run a command",
  "Would you like to make the following edits?": "Codex wants to edit files",
};

// The heading of a pending request and the text below it. Codex titles an
// approval with its question, then the reason on a line of its own.
export function pendingHeading(runtime, request) {
  const title = request.title ?? "";
  if (runtime !== "codex" || request.type !== "permission") return { heading: HEADINGS[request.type] ?? HEADINGS.selection, text: title };
  const [question, ...reason] = title.split("\n");
  const heading = CODEX_APPROVALS[question.trim()];
  return heading ? { heading, text: reason.join("\n").trim() } : { heading: "Codex needs your approval", text: title };
}

const FAILURES = {
  stale: "That request has changed or is gone. Your click did not answer anything else.",
  not_sent: "Nothing was sent. You can try again.",
  invalid: "The runtime can’t take that answer. Nothing was sent, and your entries are kept.",
  unconfirmed: "Couldn’t confirm this answer. One may already have been sent, so check the conversation.",
  run_not_found: "That session no longer exists. Nothing was sent.",
  relay_updating: "Lunar is checking relay ownership. Nothing was sent, and your entries are kept.",
  recovery_required: "Lunar couldn’t confirm relay recovery. Nothing was sent, and your entries are kept.",
  remote_unreachable: "The machine can’t be reached. Nothing was sent, and your entries are kept.",
  remote_machine_changed: "The SSH destination leads to another machine now. Nothing was sent, and your entries are kept.",
  remote_relay_unsupported: "The relay on the machine is too old to take an answer. Nothing was sent, and your entries are kept.",
};

export const failureText = (code) => FAILURES[code]
  ?? "Couldn’t confirm that your answer reached Lunar. Check the state below before answering again.";

// What the server knows of an answer to the pending request, and whether
// another may be given.
export function deliveryState(answer, asyncQuestion = false) {
  switch (answer) {
    case "sending": return { locked: true, text: asyncQuestion ? "Sent. Codex will read it at its next step." : "Answer sent. Waiting for the runtime to confirm it." };
    case "unknown": return { locked: true, text: "Delivery is unconfirmed. Lunar will not send it again; check the runtime." };
    case "failed": return { locked: false, text: "Nothing was sent. You can try again." };
    default: return { locked: false, text: "" };
  }
}

// The same for a request that can't be answered now: one answered before shows how
// that went, and any other is of a machine that is out of reach.
export function closedState(answer) {
  const { locked, text } = deliveryState(answer);
  return { locked: true, text: locked ? text : "The machine can’t be reached now. Your entries are kept, and you can answer once it is back." };
}

const OUTCOMES = { once: "allowed once", always: "always allowed", reject: "rejected" };

// Whether a reply is one the question could have been given.
function validReply(runtime, question, answer, asyncQuestion) {
  const spec = questionSpec(runtime, question, asyncQuestion);
  const { selected, text = "" } = answer ?? {};
  if (!Array.isArray(selected) || typeof text !== "string") return false;
  // A question with no listed options takes whatever the runtime recorded.
  const labels = spec.options.map((option) => option.label);
  if ((labels.length || asyncQuestion) && !selected.every((label) => labels.includes(label))) return false;
  if (!selected.every((label) => typeof label === "string" && filled(label))) return false;
  if (new Set(selected).size !== selected.length) return false;
  if (runtime === "opencode" && !question.custom && text !== "") return false;
  const custom = filled(text);
  if (!spec.multiple && (selected.length > 1 || (spec.custom !== "notes" && selected.length && custom))) return false;
  return selected.length > 0 || custom;
}

// The answers a resolution confirms: one valid reply to every question, or null.
export function confirmedAnswers(runtime, request, resolved) {
  const { questions } = request;
  const answers = resolved?.answers;
  if (!questions?.length || resolved.error || (resolved.outcome ?? "answered") !== "answered") return null;
  if (!Array.isArray(answers) || answers.length !== questions.length) return null;
  return questions.every((question, i) => validReply(runtime, question, answers[i], request.async)) ? answers : null;
}

export const withdrawnQuestion = (request, resolved) => request.type === "question" && request.async && resolved?.outcome === "withdrawn";

export function recapAnswers(runtime, request, resolved) {
  if (withdrawnQuestion(request, resolved)) {
    return request.questions.map((question, i) => {
      const answer = resolved.answers?.[i];
      return validReply(runtime, question, answer, true) ? answer : null;
    });
  }
  return confirmedAnswers(runtime, request, resolved);
}

// Whether a resolution leaves it unknown what the runtime was told. A question
// closed or rejected says so; any other must carry its answers.
export function unconfirmed(runtime, request, resolved) {
  if (withdrawnQuestion(request, resolved)) return false;
  if (resolved.error) return true;
  if (request.type !== "question" || confirmedAnswers(runtime, request, resolved)) return false;
  return Boolean(resolved.answers) || (resolved.outcome ?? "answered") === "answered";
}

const isApproval = (runtime, request) => runtime === "codex" && request.type === "permission";

const APPROVAL_OUTCOMES = { allowed: "accepted", denied: "rejected" };

// What to list as the choices of a permission, selection or plan request: those
// offered or, as `given`, the one that was taken. Once a Codex approval is
// resolved only Lunar's own choice is known, in Codex's words, if even that.
export function recapChoices(runtime, request, resolved) {
  if (!resolved || !isApproval(runtime, request)) return { offered: request.options ?? null, given: null };
  const label = !resolved.error && Object.hasOwn(APPROVAL_OUTCOMES, resolved.outcome) ? resolved.answers?.[0]?.selected?.[0] : null;
  return { offered: null, given: label || null };
}

// The heading of a request that has been resolved.
export function resolvedHeading(runtime, request, resolved) {
  if (withdrawnQuestion(request, resolved)) return "Codex moved on without this answer";
  const heading = HEADINGS[request.type] ?? HEADINGS.selection;
  // A plan decided otherwise than was sent still shows what the runtime did.
  if (unconfirmed(runtime, request, resolved) && !resolved.differs) return `${heading} · not confirmed`;
  if (confirmedAnswers(runtime, request, resolved)) return "Answered question";
  if (request.type === "plan" && resolved.outcome === "approved") return "Plan approved";
  if (request.type === "plan" && resolved.outcome === "declined") return "Plan declined";
  if (isApproval(runtime, request) && Object.hasOwn(APPROVAL_OUTCOMES, resolved.outcome)) return `${heading} · ${APPROVAL_OUTCOMES[resolved.outcome]}`;
  return `${heading} · ${OUTCOMES[resolved.outcome] ?? resolved.outcome ?? "closed"}`;
}
