// What Settings > Profiles says, without the page: what a row offers and why
// not, and the words for what the app refuses. profile-settings.js draws them;
// qa/settings/profile-settings-model.test.mjs tests them.
import { reasonText } from "./profile-model.js";

const LIVE_AGENTS = "It has agents that haven’t ended, idle ones included.";

// What a row of the list offers. Each action is "" when it may be taken, else
// why not; `hint` is what the row says about that, or "".
export function rowState(profile, profiles, current) {
  const isCurrent = profile.id === current;
  const why = profile.available ? "" : reasonText(profile.reason);
  const last = !profiles.some((other) => other.id !== profile.id && other.available);
  const live = profile.liveAgents ? LIVE_AGENTS : "";
  const state = {
    current: isCurrent,
    switch: isCurrent ? "This is the current profile." : why,
    export: why || live,
    delete: isCurrent ? "Switch to another profile to delete this one." : why || live || (last ? "Lunar keeps at least one profile." : ""),
    hint: "",
  };
  if (isCurrent) {
    // The current board is shown running, since what the list says of it can
    // lag, except that maintenance is a state the app declares.
    const held = profile.reason === "maintenance" ? why : "";
    state.export = held || live;
    const cannot = held ? `${held}. It can’t be exported now. ` : live ? `${live} End them to export it. ` : "";
    state.hint = `${cannot}To delete it, switch to another profile first.`;
  }
  else if (why) state.hint = `${why}. It can’t be opened, exported or deleted now.`;
  else if (live) state.hint = `${live} Switch to it and end them to export or delete it.`;
  else if (last) state.hint = "Lunar keeps at least one profile, so this one can’t be deleted.";
  return state;
}

export const COPY_WARNING = "The copy can include private prompts, conversations, drafts, settings and absolute folder paths.";
export const COPY_LIMITS = "Repositories, provider sign-ins and running sessions don’t transfer. The source stays where it is.";
export const COPY_SSH = "Saved SSH aliases, hostnames, usernames and remote paths may be included. SSH credentials, trust grants and pending remote cleanup stay with the source. The copy needs fresh approval to use SSH.";
export const ORPHAN_WARNING = "Lunar is still trying to stop orphaned remote sessions. Deleting this profile ends those retries. The sessions may still be running on their machines.";
export const NO_LIVE_AGENTS = "The profile being copied must have no live agents, idle ones included.";
export const DELETE_WARNING = "Its cards, conversations, settings and unsent text are permanently deleted from this Mac. This can’t be undone.";
export const DELETE_KEPT = "Folders outside Lunar that its agents worked in, a folder it was imported from and exported copies are kept.";

const DELETE_ERRORS = {
  profile_busy: (name) => `“${name}” has agents that haven’t ended, idle ones included. Switch to it, end them, then delete it.`,
  orphan_cleanup_pending: () => "This profile has pending remote cleanup. Choose Delete again to review what would be abandoned.",
  profile_active: (name) => `“${name}” is the current profile. Switch to another one first.`,
  last_board: () => "Lunar keeps at least one profile.",
  profile_unavailable: (name) => `“${name}” isn’t available, so it can’t be deleted now.`,
  profile_changed: (name) => `“${name}” changed since you were asked. Nothing was deleted.`,
  profile_not_found: (name) => `“${name}” no longer exists.`,
  confirmation_invalid: () => "That confirmation expired. Nothing was deleted. Choose Delete again.",
  workspace_inside: (name) => `A folder used by agents is inside the files of “${name}”. Remove it in Folders first.`,
  maintenance: (name) => `“${name}” is busy with another operation. Try again in a moment.`,
  shutting_down: () => "Lunar is quitting.",
  delete_failed: (name) => `Lunar couldn’t finish deleting “${name}”. It may be partly done: check the list, and restart Lunar if the profile is unavailable.`,
  stale_profile: () => "The profile shown changed. Nothing was deleted.",
};

// What to say when deleting `name` was refused with `code`, or failed without
// an answer (`answered` false), when the outcome is not known.
export function deleteError(code, name, answered = true) {
  if (!answered) return `Lunar couldn’t tell whether “${name}” was deleted. Check the list before trying again.`;
  return (DELETE_ERRORS[code] ?? DELETE_ERRORS.delete_failed)(name);
}

// What an import or export that was refused says: the app's own message, or
// words for the refusals that come without one.
export function transferError(error, what) {
  if (error?.detail) return error.detail;
  switch (error?.code) {
    case "name_exists": return "A profile with that name already exists.";
    case "invalid_name": return "That name can’t be used.";
    case "picker_busy": return "A folder chooser is already open.";
    case "picker_unsupported": return "Choosing a folder needs macOS.";
    case "shutting_down": return "Lunar is quitting.";
    case "maintenance": return "The profile is busy with another operation. Try again in a moment.";
    default: return `The ${what} didn’t finish. Try again.`;
  }
}

const count = (n, one, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

// What the folder chosen for an import holds, as [term, value] pairs.
export function importFacts(settings) {
  return [
    ["Permission mode", settings.yolo ? "YOLO" : "Auto"],
    ["Contents", [
      count(settings.projects, "project"), count(settings.cards, "card"), count(settings.runs, "conversation"),
      count(settings.folders, "saved folder path"),
      ...(settings.remoteTargets ? [count(settings.remoteTargets, "saved SSH folder")] : []),
    ].join(", ")],
    ["Unsent text and choices", settings.desktopData ? "Included" : "None"],
  ];
}

export const YOLO_WARNING = "This folder is set to YOLO: agents started in the new profile run without asking for permission.";
