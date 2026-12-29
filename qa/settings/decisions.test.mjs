import test from "node:test";
import assert from "node:assert/strict";
import { answered, closedState, confirmedAnswers, decisions, deliveryState, emptyEntry, failureText, pendingHeading, questionSpec, recapAnswers, recapChoices, reply, resolvedHeading, unconfirmed } from "../../cmd/lunar/web/decision-model.js";

const options = [{ label: "A" }, { label: "B" }, { label: "C" }];
const entry = (more) => ({ ...emptyEntry(), ...more });

test("single choice: custom text replaces the choice, blank text does not", () => {
  const spec = questionSpec("opencode", { options, custom: true });
  assert.deepEqual(reply(spec, entry({ selected: ["B"], other: true, text: "mine, A" })), { selected: [], text: "mine, A" });
  assert.deepEqual(reply(spec, entry({ selected: ["B"], other: true, text: " \n " })), { selected: ["B"], text: "" });
  assert.equal(answered(spec, entry({ other: true, text: "  " })), false);
});

test("multiple choices keep the offered order and any custom text", () => {
  const spec = questionSpec("claude", { options, multiSelect: true });
  assert.deepEqual(reply(spec, entry({ selected: ["C", "A"], other: true, text: "x, B" })), { selected: ["A", "C"], text: "x, B" });
  assert.deepEqual(reply(spec, entry({ selected: ["A"], other: false, text: "kept, unused" })), { selected: ["A"], text: "" });
  assert.deepEqual(reply(spec, entry({ other: true, text: "only" })), { selected: [], text: "only" });
});

test("only what a runtime takes is offered", () => {
  assert.equal(questionSpec("opencode", { options, custom: false }).custom, "none");
  const preview = questionSpec("claude", { options: [{ label: "A", preview: "p" }] });
  assert.deepEqual([preview.custom, preview.multiline, Boolean(preview.limit)], ["none", false, true]);
  const codex = questionSpec("codex", { options });
  assert.deepEqual(reply(codex, entry({ selected: ["A"], text: "note" })), { selected: ["A"], text: "note" });
});

test("each kind of request has its own choices and answer", () => {
  const list = [{ id: "once", label: "Allow once" }, { id: "reject", label: "Reject" }];
  assert.deepEqual(decisions("opencode", { type: "permission", options: list }).map((d) => d.answer), [{ outcome: "once" }, { outcome: "reject" }]);
  assert.deepEqual(decisions("claude", { type: "permission", options: [{ label: "Yes" }] })[0].answer, { outcome: "Yes" });
  assert.deepEqual(decisions("codex", { type: "selection", options: [{ label: "Fast" }] })[0].answer, { answers: [{ selected: ["Fast"] }] });
  const offered = (actions) => decisions("claude", { type: "plan", actions }).map((d) => d.answer.outcome);
  assert.deepEqual(offered(["approved", "declined"]), ["approved", "declined"]);
  assert.deepEqual(offered(["declined"]), ["declined"]);
  assert.deepEqual(offered(undefined), []);
  assert.deepEqual(decisions("claude", { type: "permission" }), []);
});

test("a Codex approval offers Yes, No, then what grants more, each sending Codex's own label", () => {
  const [yes, always, no] = ["Yes, proceed", "Yes, and don't ask again for commands that start with `touch /x`", "No, and tell Codex what to do differently"];
  const offered = (labels, type = "permission", runtime = "codex") => decisions(runtime, { type, options: labels.map((label) => ({ label })) });
  const brief = (choices) => choices.map(({ label, original, weight }) => [label, original, weight]);
  const sent = (choices) => choices.map(({ answer }) => answer.answers[0].selected[0]);
  const all = offered([yes, always, no]);
  assert.deepEqual(brief(all), [["Yes", yes, "primary"], ["No", no, undefined], [always, undefined, "quiet"]]);
  assert.deepEqual(sent(all), [yes, no, always]);
  assert.deepEqual(sent(offered([yes, no])), [yes, no]);
  // Anything else keeps its labels and order.
  for (const labels of [[yes, always], [always, no], ["Yes", no], [yes, "None of these"], []]) {
    assert.deepEqual(brief(offered(labels)), labels.map((label) => [label, undefined, undefined]));
    assert.deepEqual(sent(offered(labels)), labels);
  }
  assert.deepEqual(brief(offered([yes, always, no], "selection")).map(([label]) => label), [yes, always, no]);
  assert.deepEqual(brief(offered([yes, no], "permission", "claude")).map(([label]) => label), [yes, no]);
});

test("a pending Codex approval says what it is for, and its recap reads as before", () => {
  const heading = (title, type = "permission", runtime = "codex") => Object.values(pendingHeading(runtime, { type, title }));
  assert.deepEqual(heading("Would you like to run the following command?\nIt marks\nthe spot"), ["Codex wants to run a command", "It marks\nthe spot"]);
  assert.deepEqual(heading("Would you like to run the following command?"), ["Codex wants to run a command", ""]);
  assert.deepEqual(heading("Would you like to make the following edits?\nTo fix it"), ["Codex wants to edit files", "To fix it"]);
  assert.deepEqual(heading("Would you like to grant these permissions?\nNetwork"), ["Codex needs your approval", "Would you like to grant these permissions?\nNetwork"]);
  assert.deepEqual(heading(undefined), ["Codex needs your approval", ""]);
  assert.deepEqual(heading("Pick a speed", "selection"), ["Input required", "Pick a speed"]);
  assert.deepEqual(heading("Bash", "permission", "claude"), ["Tool permission", "Bash"]);
  assert.equal(resolvedHeading("codex", { type: "permission" }, { outcome: "closed" }), "Tool permission · closed");
});

test("a resolved Codex approval says how it went and shows only the choice made", () => {
  const request = { type: "permission", options: [{ label: "Yes, proceed" }, { label: "Always" }, { label: "No" }] };
  const answers = [{ selected: ["Yes, proceed"] }];
  const recap = (resolved, runtime = "codex", asked = request) => [resolvedHeading(runtime, asked, resolved), recapChoices(runtime, asked, resolved)];
  const none = { offered: null, given: null };
  assert.deepEqual(recap({ outcome: "allowed", answers }), ["Tool permission · accepted", { offered: null, given: "Yes, proceed" }]);
  assert.deepEqual(recap({ outcome: "denied", answers: [{ selected: ["No"] }] }), ["Tool permission · rejected", { offered: null, given: "No" }]);
  assert.deepEqual(recap({ outcome: "allowed" }), ["Tool permission · accepted", none]);
  assert.deepEqual(recap({ outcome: "denied" }), ["Tool permission · rejected", none]);
  assert.deepEqual(recap({ outcome: "answered" }), ["Tool permission · answered", none]);
  assert.deepEqual(recap({ outcome: "closed" }), ["Tool permission · closed", none]);
  assert.deepEqual(recap({ error: "x", answers }), ["Tool permission · not confirmed", none]);
  // All else keeps its wording and its list.
  const all = { offered: request.options, given: null };
  assert.deepEqual(recapChoices("codex", request, undefined), all);
  assert.deepEqual(recap({ outcome: "allowed" }, "claude"), ["Tool permission · allowed", all]);
  assert.deepEqual(recap({ outcome: "once" }, "opencode"), ["Tool permission · allowed once", all]);
  assert.deepEqual(recap({ outcome: "closed" }, "codex", { ...request, type: "selection" }), ["Input required · closed", all]);
});

test("delivery and resolution never claim more than was confirmed", () => {
  assert.deepEqual(["", "failed", "sending", "unknown"].map((a) => deliveryState(a).locked), [false, false, true, true]);
  // Out of reach nothing can be answered, and an answer on its way is not called lost.
  assert.deepEqual(["", "failed", "sending", "unknown"].map((a) => closedState(a).locked), [true, true, true, true]);
  assert.match(closedState("").text, /can’t be reached now/);
  assert.equal(closedState("unknown").text, deliveryState("unknown").text);
  assert.match(failureText("remote_unreachable"), /Nothing was sent/);
  for (const code of ["relay_updating", "recovery_required"]) {
    assert.match(failureText(code), /Nothing was sent, and your entries are kept/);
  }
  assert.notEqual(failureText("relay_updating"), failureText("recovery_required"));
  const heading = (type, resolved) => resolvedHeading("claude", { type, questions: type === "question" ? [{ options }] : undefined }, resolved);
  assert.equal(heading("question", { error: "x" }), "Question · not confirmed");
  assert.equal(heading("question", { outcome: "rejected" }), "Question · rejected");
  assert.equal(heading("question", { answers: [{ selected: ["B"] }] }), "Answered question");
  assert.equal(heading("plan", { outcome: "declined" }), "Plan declined");
  assert.equal(heading("plan", { outcome: "declined", differs: true, error: "x" }), "Plan declined");
});

test("only one valid answer to every question confirms a question", () => {
  const request = { type: "question", questions: [{ options }, { options, multiple: true, custom: true }] };
  const good = [{ selected: ["A"] }, { selected: ["B"], text: "mine" }];
  assert.equal(confirmedAnswers("opencode", request, { outcome: "answered", answers: good }), good);
  const bad = [
    {}, { outcome: "answered" }, { answers: [] }, { answers: {} }, { answers: "A" }, { answers: [good[0]] },
    { answers: [good[0], { selected: [] }] }, { answers: [good[0], { selected: [], text: " " }] },
    { answers: [good[0], null] }, { answers: [{ selected: ["Z"] }, good[1]] },
    { answers: [{ selected: ["A", "B"] }, good[1]] }, { answers: [{ selected: [], text: "free" }, good[1]] },
    { answers: good, outcome: "rejected" }, { answers: good, error: "differs" },
  ];
  for (const resolved of bad) assert.equal(resolvedHeading("opencode", request, resolved), "Question · not confirmed", JSON.stringify(resolved));
});

test("codex notes stand alone only where the form was seen to take them", () => {
  const note = entry({ text: "keep" });
  assert.equal(answered(questionSpec("codex", { options, other: true }), note), true);
  const without = questionSpec("codex", { options });
  assert.deepEqual([answered(without, note), Boolean(without.limit)], [false, true]);
  assert.equal(answered(without, entry({ selected: ["A"], text: "keep" })), true);
});

test("a Codex async form starts blank and takes a single choice or free text for each question", () => {
  const spec = questionSpec("codex", { options }, true);
  const textOnly = questionSpec("codex", {}, true);
  assert.equal(spec.custom, "other");
  assert.equal(answered(spec, emptyEntry()), false);
  assert.equal(answered(textOnly, emptyEntry()), false);
  assert.deepEqual(reply(spec, entry({ selected: ["A"], text: "unused" })), { selected: ["A"], text: "" });
  assert.deepEqual(reply(spec, entry({ selected: ["A"], other: true, text: "custom" })), { selected: [], text: "custom" });
  assert.deepEqual(reply(textOnly, entry({ other: true, text: "line 1\nline 2" })), { selected: [], text: "line 1\nline 2" });
  assert.equal(deliveryState("sending", true).text, "Sent. Codex will read it at its next step.");
  assert.deepEqual(deliveryState("unknown", true), deliveryState("unknown"));
  assert.equal(deliveryState("failed", true).locked, false);
});

test("a withdrawn Codex async form recaps only the replies received", () => {
  const request = { type: "question", async: true, questions: [{ options }, {}] };
  const first = { selected: ["A"] };
  const resolved = { outcome: "withdrawn", answers: [first, null] };
  assert.equal(resolvedHeading("codex", request, resolved), "Codex moved on without this answer");
  assert.equal(unconfirmed("codex", request, resolved), false);
  assert.deepEqual(recapAnswers("codex", request, resolved), [first, null]);
  assert.equal(confirmedAnswers("codex", request, resolved), null);
  const answers = [first, { selected: [], text: "yes" }];
  assert.deepEqual(confirmedAnswers("codex", request, { outcome: "answered", answers }), answers);
  assert.equal(confirmedAnswers("codex", request, { outcome: "answered", answers: [{ ...first, text: "also" }, answers[1]] }), null);
});
