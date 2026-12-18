// What the profile button, its menu and the creation form show, without the page:
// a profile's badge, the words for an unavailable one, and the checks a name gets
// before it is sent. profile-menu.js draws them; qa/settings/profile-model.test.mjs
// tests them.

// The longest name the app's catalog accepts, in code points
// (internal/profile NormalizeName).
export const MAX_NAME = 64;

// The badge colours, each with white text at a contrast of at least 4.5:1 to it,
// and each at least 4.5:1 to the page's light backgrounds, so the circle stands
// out from the header and the menu. The order is fixed: a profile's colour is the
// one at its hash, modulo the length, and must not change between versions.
export const PALETTE = Object.freeze([
  "#3E6B4C", // green
  "#7A5A2B", // brown
  "#9A3F32", // brick
  "#2F5F7A", // teal
  "#6A4C8C", // violet
  "#8A4566", // plum
  "#4D6366", // slate
  "#355E8C", // blue
]);

// A name as the catalog stores it: Unicode NFC, without white space around it.
export const normalizeName = (name) => String(name ?? "").normalize("NFC").trim();

// FNV-1a, 32 bits, of the UTF-8 bytes of the normalized name. The same name has
// the same colour in the header, the menu and Settings, after a restart and on
// another Mac; nothing random or stored is involved.
export function nameHash(name) {
  let hash = 0x811c9dc5;
  for (const byte of new TextEncoder().encode(normalizeName(name))) {
    hash ^= byte;
    hash = Math.imul(hash, 0x01000193) >>> 0;
  }
  return hash >>> 0;
}

export const badgeColor = (name) => PALETTE[nameHash(name) % PALETTE.length];

// The first user-perceived character of a name: a whole grapheme cluster, so an
// accent stays on its letter and a flag or a family emoji is not cut in half.
function firstGrapheme(text) {
  if (!text) return "";
  if (typeof Intl !== "undefined" && Intl.Segmenter) {
    const [first] = new Intl.Segmenter(undefined, { granularity: "grapheme" }).segment(text);
    return first?.segment ?? "";
  }
  // Without a segmenter: one code point and the marks and joiners that follow.
  const match = /^.(?:[\p{M}\u200d\ufe0f]|\u200d.)*/su.exec(text);
  return match ? match[0] : "";
}

// The letter of a profile's badge: its name's first grapheme, in upper case where
// that is still one grapheme (so "ß" stays, as "SS" would be two letters).
export function initial(name) {
  const first = firstGrapheme(normalizeName(name));
  const upper = first.toLocaleUpperCase().normalize("NFC");
  return firstGrapheme(upper) === upper ? upper : first;
}

// The badge of a profile, as data: what the circle says and its colour.
export const badge = (name) => ({ text: initial(name) || "?", color: badgeColor(name) });

// Why a profile cannot be chosen, by the reason GET /api/desktop/profiles gives.
export const REASONS = {
  opening: "Starting…",
  busy: "In use by another app",
  missing: "Its folder is missing",
  damaged: "Its data is damaged",
  unsafe: "Its folder isn’t safe to open",
  failed: "Couldn’t start",
  maintenance: "Busy with maintenance",
  quitting: "Lunar is quitting",
};
export const reasonText = (reason) => (reason ? REASONS[reason] ?? "Not available" : "");

// What the tooltip and the accessible name of the profile button say.
export const buttonLabel = (name) => `${name} profile`;

// The last action of the menu, exactly.
export const CREATE_LABEL = "Create new profile...";

// The catalog compares names without regard to case or Unicode form. This is
// close to its case folding; the app has the last word (409 name_exists).
const nameKey = (name) => normalizeName(name).toLocaleLowerCase("und").normalize("NFC");

export const NAME_ERRORS = {
  blank: "Enter a name for the profile.",
  long: `Use at most ${MAX_NAME} characters.`,
  control: "Remove line breaks and other control characters.",
  duplicate: "A profile with that name already exists.",
};

// The problem with `name` before it is sent, as a key of NAME_ERRORS, or "".
// `names` are the names of the profiles known.
export function checkName(name, names = []) {
  const text = normalizeName(name);
  if (!text) return "blank";
  if ([...text].length > MAX_NAME) return "long";
  if (/[\p{Cc}\u2028\u2029]/u.test(text)) return "control";
  const key = nameKey(text);
  if (names.some((other) => nameKey(other) === key)) return "duplicate";
  return "";
}

// What the form says for a failed creation, from the error of
// profiles.js createAndSwitch: an inline error of the name, or a notice.
export function createFailure(error) {
  const cause = error?.cause?.code;
  if (error?.stage === "create" && cause === "name_exists") return { field: NAME_ERRORS.duplicate };
  if (error?.stage === "create" && (cause === "invalid_name" || cause === "invalid")) {
    return { field: "That name can’t be used. Use 1 to 64 characters, without line breaks." };
  }
  if (error?.stage === "create") return { notice: error.code === "quitting" ? error.message : "Couldn’t create the profile. Try again." };
  return { notice: error?.message || "Couldn’t open the profile. Try again." };
}

// The menu's items for a list of profiles: every profile in the catalog's order,
// the current one checked, the unavailable ones disabled with the reason, then
// the creation action. `value` is "profile:<id>" or "create".
export function menuGroups(list, current) {
  const profiles = list?.profiles ?? [];
  const active = current ?? list?.active;
  return [
    {
      label: "Profiles",
      items: profiles.map((p) => ({
        value: `profile:${p.id}`,
        label: p.name,
        badge: badge(p.name),
        selected: p.id === active,
        disabled: p.id !== active && !p.available,
        note: p.id !== active && !p.available ? reasonText(p.reason) : "",
      })),
    },
    { separator: true, items: [{ value: "create", label: CREATE_LABEL, add: true }] },
  ];
}
