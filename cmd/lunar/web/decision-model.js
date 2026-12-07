// What each runtime can be asked and told. A request is offered only the
// controls its runtime takes, and each type of request has its own answer.

// How one question of a runtime is answered. custom is "other" for free text
// that is a choice of its own, "notes" for text sent along with a choice, and
// "none" where no text can be given, `limit` then saying why if that is unusual.
export function questionSpec(runtime, question) {
  const options = question.options ?? [];
  const spec = { options, multiple: Boolean(question.multiple ?? question.multiSelect), multiline: true, custom: "none", limit: "" };
  if (runtime === "codex") spec.custom = options.length ? "notes" : "none";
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
  return selected.length > 0 || text !== "";
}

// The choices a permission, selection or plan request offers, in order, each with
// the answer it sends. None is made up for a request that lists none.
export function decisions(runtime, request) {
  if (request.type === "plan") {
    return [
      { label: "Approve plan", answer: { outcome: "approved" } },
      { label: "Decline plan", answer: { outcome: "declined" } },
    ];
  }
  return (request.options ?? []).map((option) => ({
    label: String(option.label ?? option),
    description: option.description ?? "",
    // Codex picks a row of its dialog; the others name an outcome.
    answer: runtime === "codex" ? { answers: [{ selected: [option.label ?? String(option)] }] }
      : { outcome: option.id ?? option.label ?? String(option) },
  }));
}

export const HEADINGS = { question: "Question", permission: "Tool permission", selection: "Input required", plan: "Plan decision" };

const FAILURES = {
  stale: "That request has changed or is gone. Your click did not answer anything else.",
  not_sent: "Nothing was sent. You can try again.",
  invalid: "The runtime can’t take that answer. Nothing was sent, and your entries are kept.",
  unconfirmed: "Couldn’t confirm this answer. One may already have been sent, so check the conversation.",
  run_not_found: "That session no longer exists. Nothing was sent.",
};

export const failureText = (code) => FAILURES[code]
  ?? "Couldn’t confirm that your answer reached Lunar. Check the state below before answering again.";

// What the server knows of an answer to the pending request, and whether
// another may be given.
export function deliveryState(answer) {
  switch (answer) {
    case "sending": return { locked: true, text: "Answer sent. Waiting for the runtime to confirm it." };
    case "unknown": return { locked: true, text: "Delivery is unconfirmed. Lunar will not send it again; check the runtime." };
    case "failed": return { locked: false, text: "Nothing was sent. You can try again." };
    default: return { locked: false, text: "" };
  }
}

const OUTCOMES = { once: "allowed once", always: "always allowed", reject: "rejected" };

// The heading of a request that has been resolved.
export function resolvedHeading(request, resolved) {
  const heading = HEADINGS[request.type] ?? HEADINGS.selection;
  if (resolved.error) return `${heading} · not confirmed`;
  if (request.type === "question" && resolved.answers) return "Answered question";
  if (request.type === "plan" && resolved.outcome === "approved") return "Plan approved";
  if (request.type === "plan" && resolved.outcome === "declined") return "Plan declined";
  return `${heading} · ${OUTCOMES[resolved.outcome] ?? resolved.outcome ?? "closed"}`;
}
