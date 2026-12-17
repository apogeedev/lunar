// The Mac app's platform.js, as internal/desktop calls it.
import assert from "node:assert/strict";
import test from "node:test";

const posted = [];
globalThis.window = { webkit: { messageHandlers: { external: { postMessage: (m) => posted.push(m) } } } };
const platform = await import("../../cmd/lunar/desktop/platform.js");
const { lunarHost } = globalThis;

test("the page reports that it takes scripts", () => {
  assert.deepEqual(posted, ["wails:runtime:ready"]);
});

test("a menu command without a page for it does nothing", () => {
  assert.equal(lunarHost.settings(), undefined);
  let opened = 0;
  platform.onCommand("settings", () => { opened++; });
  lunarHost.settings();
  assert.equal(opened, 1);
});

test("saving waits for all, names every failure and can be repeated", async () => {
  await lunarHost.save();
  let full = true;
  let saved = 0;
  const undo = [
    platform.beforeQuit(() => { if (full) throw new Error("drafts: disk full"); }),
    platform.beforeQuit(async () => { await new Promise((r) => setTimeout(r, 20)); saved++; }),
    platform.beforeQuit(async () => { if (full) throw new Error("choices: disk full"); }),
  ];
  await assert.rejects(lunarHost.save(), { message: "drafts: disk full\nchoices: disk full" });
  assert.equal(saved, 1);
  full = false;
  await lunarHost.save();
  assert.equal(saved, 2);
  for (const take of undo) take();
  await lunarHost.save();
  assert.equal(saved, 2);
});

test("a notification click before the page can take it waits for it, the latest only", () => {
  assert.equal(lunarHost.open("c1", "r1"), undefined);
  lunarHost.open("c2", "");
  const opened = [];
  platform.onCommand("open", (card, run) => { opened.push([card, run]); });
  assert.deepEqual(opened, [["c2", null]]);
  lunarHost.open("c3", "r3");
  assert.deepEqual(opened, [["c2", null], ["c3", "r3"]]);
  platform.onCommand("open", () => { opened.push("again"); });
  assert.equal(opened.length, 2, "a click is opened once");
});
