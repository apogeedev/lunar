// What the Mac app's profile button, menu and creation form show
// (web/profile-model.js): badges, the menu's items and the checks of a name.
import test from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  CREATE_LABEL, MAX_NAME, NAME_ERRORS, PALETTE, badge, badgeColor, buttonLabel, checkName, createFailure, initial, menuGroups, nameHash, reasonText,
} from "../../cmd/lunar/web/profile-model.js";

const luminance = (hex) => {
  const [r, g, b] = [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16) / 255)
    .map((v) => (v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4));
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
};
const contrast = (a, b) => {
  const [x, y] = [luminance(a), luminance(b)].sort((p, q) => q - p);
  return (x + 0.05) / (y + 0.05);
};

test("the hash is FNV-1a of the UTF-8 bytes, fixed by known values", () => {
  assert.equal(nameHash(""), 0x811c9dc5);
  assert.equal(nameHash("a"), 0xe40c292c);
  assert.equal(nameHash("foobar"), 0xbf9cf968);
  // The normalized name: outer space and Unicode form do not count.
  assert.equal(nameHash("  Café "), nameHash("Cafe\u0301"));
});

test("a colour is the same in every context and in another process", () => {
  const names = ["Default", "Work", "Personal", "Clients — 2027", "Été", "👩‍💻 Lab"];
  const here = names.map(badgeColor);
  // Another Node process stands in for a restart of the app.
  const script = `import { badgeColor } from ${JSON.stringify(new URL("../../cmd/lunar/web/profile-model.js", import.meta.url).href)};
    process.stdout.write(JSON.stringify(${JSON.stringify(names)}.map(badgeColor)));`;
  const there = JSON.parse(execFileSync(process.execPath, ["--input-type=module", "-e", script], { encoding: "utf8" }));
  assert.deepEqual(there, here);
  for (const color of here) assert.ok(PALETTE.includes(color));
  assert.deepEqual(badge("Default"), { text: "D", color: badgeColor("Default") });
  // Pinned, so that a change of the hash or the palette is seen: users know their
  // profiles by these colours.
  assert.equal(badgeColor("Default"), PALETTE[nameHash("Default") % PALETTE.length]);
  assert.equal(nameHash("Default"), 0x19dc307e);
  assert.equal(badgeColor("Default"), "#4D6366");
  assert.equal(badgeColor("Work"), "#3E6B4C");
});

test("the palette spreads names and keeps white text and the page readable", () => {
  for (const color of PALETTE) {
    assert.match(color, /^#[0-9A-F]{6}$/);
    assert.ok(contrast(color, "#FFFFFF") >= 4.5, `${color} on white`);
    for (const page of ["#FFFDF8", "#F0ECE2", "#F7F5EE"]) assert.ok(contrast(color, page) >= 4.5, `${color} against ${page}`);
  }
  assert.equal(new Set(PALETTE).size, PALETTE.length);
  const used = new Set(Array.from({ length: 64 }, (_, i) => badgeColor(`Profile ${i}`)));
  assert.equal(used.size, PALETTE.length);
});

test("the initial is the first grapheme, in upper case where it stays one", () => {
  assert.equal(initial("work"), "W");
  assert.equal(initial("  personal"), "P");
  assert.equal(initial("école"), "É");
  assert.equal(initial("e\u0301cole"), "É"); // decomposed accent stays on its letter
  assert.equal(initial("ǆungla"), "Ǆ");
  assert.equal(initial("ßeta"), "ß"); // "SS" would be two letters
  assert.equal(initial("ﬁle"), "ﬁ"); // "FI" too
  assert.equal(initial("日本"), "日");
  assert.equal(initial("👩‍💻 Lab"), "👩‍💻");
  assert.equal(initial("🇫🇷 Paris"), "🇫🇷");
  assert.equal(initial("👍🏽 ok"), "👍🏽");
  assert.equal(initial("1st"), "1");
  assert.equal(initial("ไทย"), "ไ");
  // A cluster of several code points, whatever the segmenter makes of it.
  const indic = initial("क्षत्रिय");
  assert.ok([...indic].length > 1 && "क्षत्रिय".startsWith(indic));
  assert.equal(badge("").text, "?");
});

test("the button says exactly '<name> profile' and the menu ends with the action", () => {
  assert.equal(buttonLabel("Work"), "Work profile");
  assert.equal(CREATE_LABEL, "Create new profile...");
  const list = {
    active: "b",
    profiles: [
      { id: "a", name: "Default", available: true, reason: "" },
      { id: "b", name: "Work", available: true, reason: "" },
      { id: "c", name: "Old", available: false, reason: "damaged" },
      { id: "d", name: "Next", available: false, reason: "opening" },
      { id: "e", name: "x".repeat(64), available: true, reason: "" },
    ],
  };
  const groups = menuGroups(list, "b");
  const items = groups.flatMap((g) => g.items);
  // Every profile, in the catalog's order, then the action, last.
  assert.deepEqual(items.map((i) => i.value), ["profile:a", "profile:b", "profile:c", "profile:d", "profile:e", "create"]);
  assert.equal(items.at(-1).label, "Create new profile...");
  assert.equal(items.at(-1).add, true);
  assert.equal(groups[1].separator, true);
  // Only the current one is checked.
  assert.deepEqual(items.filter((i) => i.selected).map((i) => i.value), ["profile:b"]);
  // Unavailable ones are there, disabled, with why.
  assert.deepEqual(items.filter((i) => i.disabled).map((i) => [i.value, i.note]),
    [["profile:c", "Its data is damaged"], ["profile:d", "Starting…"]]);
  assert.equal(items[4].label, "x".repeat(64)); // the whole name; the menu truncates it with a tooltip
  assert.deepEqual(items[0].badge, badge("Default"));
  // The page's own profile is never disabled, whatever the list says.
  const self = menuGroups({ active: "c", profiles: list.profiles }, "c").flatMap((g) => g.items).find((i) => i.value === "profile:c");
  assert.equal(self.disabled, false);
  assert.equal(self.selected, true);
  assert.equal(reasonText("something-new"), "Not available");
  // An empty or missing list still offers the action.
  assert.deepEqual(menuGroups(null, "a").flatMap((g) => g.items).map((i) => i.value), ["create"]);
});

test("a name is checked as the catalog checks it, before it is sent", () => {
  const names = ["Default", "Work", "Été"];
  assert.equal(checkName("", names), "blank");
  assert.equal(checkName("   \t ", names), "blank");
  assert.equal(checkName("work", names), "duplicate");
  assert.equal(checkName("  WORK  ", names), "duplicate");
  assert.equal(checkName("e\u0301te\u0301", names), "duplicate");
  assert.equal(checkName("ÉTÉ", names), "duplicate");
  assert.equal(checkName("Work 2", names), "");
  assert.equal(checkName("a\nb", names), "control");
  assert.equal(checkName("a\u0007b", names), "control");
  assert.equal(checkName("a\u2028b", names), "control");
  assert.equal(checkName("x".repeat(MAX_NAME), names), "");
  assert.equal(checkName("x".repeat(MAX_NAME + 1), names), "long");
  // Code points, not UTF-16 units: 64 emoji fit.
  assert.equal(checkName("😀".repeat(MAX_NAME), names), "");
  for (const key of ["blank", "long", "control", "duplicate"]) assert.ok(NAME_ERRORS[key]);
});

test("a failed creation is shown on the field or as a notice", () => {
  const create = (code, cause) => ({ code, stage: "create", cause: { code: cause }, message: "m" });
  assert.deepEqual(createFailure(create("failed", "name_exists")), { field: NAME_ERRORS.duplicate });
  assert.ok(createFailure(create("invalid_selection", "invalid_name")).field);
  assert.deepEqual(createFailure(create("failed", "boom")), { notice: "Couldn’t create the profile. Try again." });
  assert.deepEqual(createFailure(create("quitting", "shutting_down")), { notice: "m" });
  // Created, but not opened: profiles.js says so in the message.
  const late = { code: "unavailable", created: { id: "n", name: "New" }, message: "“New” was created, but Lunar couldn’t open it." };
  assert.deepEqual(createFailure(late), { notice: late.message });
});
