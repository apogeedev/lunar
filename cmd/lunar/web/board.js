import { loadBoard } from "./adapter.js";

const STAGES = [
  { key: "draft", name: "Draft" },
  { key: "in_progress", name: "In progress" },
  { key: "in_review", name: "In review" },
  { key: "done", name: "Done" },
];

// All board text goes through textContent, so stored titles stay inert.
function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attrs)) node.setAttribute(name, value);
  node.append(...children);
  return node;
}

const plural = (n, word) => `${n} ${word}${n === 1 ? "" : "s"}`;
const inStage = (cards, stage) => cards.filter((c) => c.stage === stage.key);
const marker = (stage) => el("span", { class: `marker ${stage.key}`, "aria-hidden": "true" });

function columnHeaders(cards) {
  return el("div", { class: "row columns" },
    el("div", {}, "Project"),
    ...STAGES.map((stage) => el("div", {},
      marker(stage),
      el("span", {}, stage.name),
      el("span", { class: "count mono" }, String(inStage(cards, stage).length)),
    )),
  );
}

function cardItem(card, stage) {
  return el("li", { class: "card" },
    el("div", { class: "card-top" },
      el("span", { class: "card-id mono" }, card.id),
      marker(stage),
    ),
    el("h3", {}, card.title),
  );
}

function cell(project, stage) {
  const cards = inStage(project.cards, stage);
  const body = cards.length
    ? el("ul", {}, ...cards.map((card) => cardItem(card, stage)))
    : el("p", { class: "empty-cell" },
        el("span", { "aria-hidden": "true" }, "—"),
        el("span", { class: "visually-hidden" }, "No cards"),
      );
  return el("div", { class: "cell", role: "group", "aria-label": `${project.label}, ${stage.name}` }, body);
}

function lane(project) {
  return el("section", { class: "lane", "aria-label": project.label },
    el("div", { class: "band" },
      el("h2", {}, project.label),
      el("span", { class: "mono" }, plural(project.cards.length, "card")),
    ),
    el("div", { class: "row cells" },
      el("div", { class: "gutter" }),
      ...STAGES.map((stage) => cell(project, stage)),
    ),
  );
}

// The project controls are wired up together with storage; until then the
// button marks where projects are created.
function addProject() {
  return el("div", { class: "add-project" },
    el("button", { type: "button", disabled: "" }, "+ add project"),
  );
}

function render({ projects }) {
  const cards = projects.flatMap((project) => project.cards);

  document.getElementById("totals").textContent =
    `${plural(projects.length, "project")} · ${plural(cards.length, "card")}`;
  document.getElementById("stage-counts").replaceChildren(
    ...STAGES.map((stage) => el("li", {}, `${stage.name} ${inStage(cards, stage).length}`)),
  );

  const lanes = projects.length ? [...projects.map(lane), addProject()] : [
    el("div", { class: "empty-state" },
      el("div", { class: "empty-board" },
        el("h2", {}, "No projects yet"),
        el("p", {}, "Your first project will appear here as a lane with four columns."),
      ),
      addProject(),
    ),
  ];
  document.getElementById("board").replaceChildren(
    el("div", { class: "matrix" },
      columnHeaders(cards),
      ...lanes,
    ),
  );
}

try {
  render(await loadBoard());
} catch (error) {
  console.error(error);
  document.getElementById("board").replaceChildren(
    el("p", { class: "load-error", role: "alert" }, "Couldn’t load the board. Reload to try again."),
  );
}
