import { modelGroups } from "./launch-model.js";

export const summaryRuntimes = [
  ["codex", "Codex"],
  ["claude", "Claude"],
  ["opencode", "OpenCode"],
];
export const summaryChoices = [["disabled", "Disabled"], ...summaryRuntimes];

export function missingModel(choices) {
  return Boolean(choices && !choices.openCodeModel &&
    summaryRuntimes.some(([runtime]) => choices[runtime] === "opencode"));
}

export function summaryModelName(choice, openCodeName) {
  if (choice === "codex") return "Luna";
  if (choice === "claude") return "Haiku";
  if (choice === "opencode") return openCodeName;
  return "";
}

export function summaryModelGroups(snapshot) {
  return modelGroups(snapshot?.runtimes.find((row) => row.id === "opencode"));
}

export function summaryModelView(groups, key) {
  const selected = groups.flatMap((group) => group.models).find((model) => model.key === key);
  return {
    name: selected?.name ?? key,
    unavailable: Boolean(key && !selected),
    menuGroups: groups.map(({ provider, models }) => ({
      label: provider || "OpenCode",
      items: models.map((model) => ({ value: model.key, label: model.name, selected: model.key === key })),
    })),
  };
}
