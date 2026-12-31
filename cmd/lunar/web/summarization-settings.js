import { el } from "./dom.js";
import { createMenu } from "./menu.js";
import { missingModel, summaryChoices, summaryModelGroups, summaryModelName, summaryModelView, summaryRuntimes } from "./summarization-model.js";

const MODEL_ERROR = "Choose an OpenCode model to use OpenCode for summaries.";

export function createSummarizationSettings(source) {
  let stored = null;
  let draft = null;
  let groups = [];
  let reading = false;
  let saving = false;
  let saveError = false;

  const heading = el("h2", { id: "summarization-anchor", tabindex: "-1", "data-anchor": "" }, "Summarization");
  const section = el("section", { id: "summarization", "aria-labelledby": heading.id },
    el("div", { class: "section-head" }, heading),
    el("p", { class: "settings-intro" },
      "Lunar periodically summarizes conversations with the runtime you choose. By default, conversations never go to a different runtime."));
  const rows = summaryRuntimes.map(([runtime, name]) => {
    const select = el("select", { id: `summary-${runtime}` },
      ...summaryChoices.map(([value, label]) => el("option", { value }, label)));
    const caption = el("span", { class: "settings-intro", id: `summary-${runtime}-model` });
    select.setAttribute("aria-describedby", caption.id);
    select.addEventListener("change", () => change(runtime, select.value));
    section.append(el("div", { class: "summary-choice" }, el("label", { for: select.id }, name), select, caption));
    return { runtime, select, caption };
  });

  const modelLabel = el("span", { id: "summary-model-label" }, "OpenCode model");
  const modelText = el("span", { id: "summary-model-selection" });
  const modelError = el("p", { id: "summary-model-error", class: "settings-notice", role: "alert" });
  const modelHint = el("p", { id: "summary-model-hint", class: "settings-intro" });
  const status = el("p", { class: "settings-notice", role: "status" });
  const menu = createMenu({ id: "summary-model", label: "OpenCode model", search: "models", onChoose: (key) => change("openCodeModel", key) },
    { "aria-labelledby": `${modelLabel.id} ${modelText.id}`, "aria-describedby": `${modelError.id} ${modelHint.id}` });
  menu.trigger.append(modelText);
  section.append(el("div", { class: "summary-choice summary-model-choice" }, modelLabel, menu.trigger, menu.list),
    modelHint, modelError, status);

  function render() {
    const choices = draft ?? stored;
    const invalid = missingModel(choices);
    const { name, unavailable, menuGroups } = summaryModelView(groups, choices?.openCodeModel ?? "");
    const modelName = unavailable ? `${name} (unavailable)` : name;
    for (const { runtime, select, caption } of rows) {
      if (select.disabled !== !choices) select.disabled = !choices;
      setState(select, "aria-disabled", saving || !choices);
      if (select.value !== (choices?.[runtime] ?? "")) select.value = choices?.[runtime] ?? "";
      const name = summaryModelName(choices?.[runtime], modelName);
      setText(caption, name ? `Model: ${name}` : "");
    }

    setState(menu.trigger, "aria-disabled", saving || !choices || !menuGroups.length);
    setState(menu.trigger, "aria-invalid", invalid);
    setText(modelText, modelName || "None chosen");
    menu.update(menuGroups);
    setText(modelHint, menuGroups.length ? "" : "Set up OpenCode in Runtimes to choose a model.");
    setText(modelError, invalid ? MODEL_ERROR : "");
    const saveMessage = saveError ? "Couldn’t save summarization settings. Try again." : "";
    const readMessage = !choices && !reading ? "Couldn’t read summarization settings. Reopen Settings to try again." : "";
    setText(status, [saveMessage, readMessage].filter(Boolean).join(" "));
    return section;
  }

  async function load() {
    if (reading) return;
    reading = true;
    render();
    try {
      stored = (await source.load()).summarization;
    } catch (error) {
      console.error(error);
      stored = null;
    } finally {
      reading = false;
      render();
    }
  }

  async function change(field, value) {
    if (saving || !stored) return render();
    const next = { ...(draft ?? stored), [field]: value };
    draft = next;
    saveError = false;
    if (missingModel(next)) return render();

    saving = true;
    render();
    try {
      await source.setSummarization(next);
      stored = next;
    } catch (error) {
      console.error(error);
      // A failed response can follow a committed write, so read before
      // displaying any choices again.
      stored = null;
      saveError = true;
    }
    draft = null;
    await load();
    saving = false;
    render();
  }

  return {
    render,
    setRuntimes(snapshot) { groups = summaryModelGroups(snapshot); },
    open() {
      if (!saving) {
        stored = null;
        load();
      }
    },
    closed() {
      // Close the popover while its trigger is still attached to the dialog.
      menu.close({ focus: false });
      draft = null;
      saveError = false;
    },
  };
}

function setText(node, text) {
  if (node.textContent !== text) node.textContent = text;
}

function setState(node, attribute, enabled) {
  const value = String(enabled);
  if (node.getAttribute(attribute) !== value) node.setAttribute(attribute, value);
}
