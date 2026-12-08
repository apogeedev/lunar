// The question forms of the milestone's test appendix (Q1-Q8), filled in through
// the page and answered by an installed CLI. runtimes.mjs runs them. Each reply
// is checked where it counts: in what the runtime then tells the model.

const pick = (header, question, labels, about = (label) => `About ${label}`, multi = false) => ({
  id: header.toLowerCase(), header, question, multi, options: labels.map((label) => ({ label, description: about(label) })),
});
const many = (...args) => pick(args[0], args[1], args[2], undefined, true);
// Long enough to take more than one row of a pane.
const wordy = (label) => `${label} is described at some length, ${"so that its row wraps and moves the rows below it, ".repeat(3)}and ends here`;

const sentence = "A long answer — with spaces, “punctuation” & ünïcode 漢 ✓, naming Alpha, too";

// An entry is what the user does with one question: `choose` in order (a label
// given twice is toggled), then `text`. `selected` and `text` of `want` are what
// must arrive, by default the same.
const entry = (choose, text = "", want = {}) => ({ choose, text, want: { selected: choose, text: text.trim() ? text : "", ...want } });

export const forms = {
  "Q1 one immediate choice": {
    questions: [pick("Letter", "Which letter?", ["Alpha", "Beta", "Gamma"])],
    entries: [entry(["Beta"])],
  },
  "Q2 custom text in place of a choice": {
    questions: [pick("Letter", "Which letter now?", ["Alpha", "Beta", "Gamma"])],
    entries: [entry(["Beta"], sentence, { selected: [] })],
    // Codex sends notes along with a choice, or alone.
    codex: [entry([], sentence)],
  },
  "Q2 blank text beside a choice": {
    questions: [pick("Letter", "Which letter then?", ["Alpha", "Beta", "Gamma"])],
    entries: [entry(["Gamma"], "   ")],
  },
  "Q3 several choices, one toggled off and on": {
    questions: [many("Tools", "Which tools?", ["Saw", "Drill", "File"])],
    entries: [entry(["File", "Saw", "File", "File"], "", { selected: ["Saw", "File"] })],
  },
  "Q4 choices and custom text": {
    questions: [many("Tools", "Which tools now?", ["Saw", "Drill", "File"])],
    entries: [entry(["Saw", "File"], "a vice, Drill, and glue")],
  },
  "Q4 custom text alone": {
    questions: [many("Tools", "Which tools then?", ["Saw", "Drill", "File"])],
    entries: [entry([], "Saw, or none")],
  },
  "Q5 sequence A: 2, 1, 1": {
    questions: [pick("One", "First of A?", ["A1", "A2"]), pick("Two", "Second of A?", ["B1", "B2"]), pick("Three", "Third of A?", ["C1", "C2"])],
    entries: [entry(["A2"]), entry(["B1"]), entry(["C1"])],
  },
  "Q5 sequence B: 2, 1, 2 with long descriptions": {
    questions: [pick("One", "First of B?", ["D1", "D2"], wordy), pick("Two", "Second of B?", ["E1", "E2"], wordy), pick("Three", "Third of B?", ["F1", "F2"], wordy)],
    entries: [entry(["D2"]), entry(["E1"]), entry(["F2"])],
  },
  "Q6 sequence C: custom text in the middle and at the end": {
    questions: [pick("One", "First of C?", ["G1", "G2"]), pick("Two", "Second of C?", ["H1", "H2"]), pick("Three", "Third of C?", ["I1", "I2"]), pick("Four", "Fourth of C?", ["J1", "J2"])],
    entries: [entry(["G2"]), entry([], "middle, in my own words"), entry(["I2"]), entry([], "last, in my own words")],
    codex: [entry(["G2"]), entry(["H1"], "middle, in my own words"), entry(["I2"]), entry(["J1"], "last, in my own words")],
  },
  "Q8 several choices with custom text, first and last": {
    questions: [many("Fruit", "Which fruit?", ["Apple", "Pear"]), pick("Size", "Which size of fruit?", ["Small", "Large"]), many("Nuts", "Which nuts?", ["Almond", "Pecan"])],
    entries: [entry(["Pear"], "plums"), entry(["Large"]), entry(["Almond", "Pecan"], "and figs")],
  },
};

// Codex asks for one choice only.
export const formsOf = (runtime) => Object.entries(forms)
  .filter(([, form]) => runtime !== "codex" || form.questions.every((q) => !q.multi))
  .map(([name, form]) => ({ name, questions: form.questions, entries: form[runtime] ?? form.entries }));

// Whether nothing is chosen or typed in the form.
export const isBlank = async (form) => (await form.locator("input:checked").count()) === 0
  && (await form.locator(".custom-text").evaluateAll((fields) => fields.every((f) => f.value === "")));

export async function fill(form, questions, entries) {
  for (const [i, { choose, text }] of entries.entries()) {
    const question = form.locator(".question").nth(i);
    for (const label of choose) await question.getByRole(questions[i].multi ? "checkbox" : "radio", { name: label }).click();
    if (text) await question.locator(".custom-text").fill(text);
  }
}

// The replies as Lunar records them.
export const recorded = (answers) => JSON.stringify(answers?.map(({ selected, text }) => ({ selected, text: text ?? "" })));
export const wanted = (entries) => recorded(entries.map((e) => e.want));

// What is wrong with the result the model was given: every answer has to be
// there, in the order asked, and no label that was neither chosen nor typed.
export function wrongIn(result, questions, entries) {
  let output = result;
  // Codex gives a map by question id, in no order.
  if (result.startsWith('{"answers":')) {
    const { answers } = JSON.parse(result);
    if (Object.keys(answers).sort().join() !== questions.map((q) => q.id).sort().join()) return "not the questions asked";
    output = questions.map((q) => answers[q.id].answers.join("\n")).join("\n");
  }
  let at = 0;
  for (const { want } of entries) {
    for (const part of [...want.selected, want.text].filter(Boolean)) {
      const found = output.indexOf(part, at);
      if (found < 0) return `no ${part} where it belongs`;
      at = found + part.length;
    }
  }
  const typed = entries.map((e) => e.want.text).join("\n");
  const extra = questions.flatMap((q, i) => q.options.map((o) => o.label).filter((label) => !entries[i].want.selected.includes(label)))
    .find((label) => output.includes(label) && !typed.includes(label));
  return extra ? `${extra} was not chosen` : "";
}
