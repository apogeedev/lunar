// The Mac app's platform.js, as internal/desktop calls it.
import assert from "node:assert/strict";
import test from "node:test";

const posted = [];
globalThis.window = { webkit: { messageHandlers: { external: { postMessage: (m) => posted.push(m) } } } };
const platform = await import("../../cmd/lunar/desktop/platform.js");
const { lunarHost } = globalThis;

test("the browser rejects installation without posting", async () => {
  const browser = await import("../../cmd/lunar/web/platform.js");
  await assert.rejects(browser.installUpdate(null, "token", assert.fail), /^Error: unavailable$/);
});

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

test("restart consumes one click and waits for the POST before saving", async () => {
  const platform = await import("../../cmd/lunar/desktop/platform.js?restart");
  const { lunarHost } = globalThis;
  // Stand in for WebKit's event only during the synchronous listener.
  await assert.rejects(platform.installUpdate(new Event("click"), "offer", () => assert.fail()), /gesture_required/);
  const NativeEvent = globalThis.Event;
  let received;
  const response = new Promise((resolve) => { received = resolve; });
  let pending;
  try {
    globalThis.Event = class {
      type = "click";
      eventPhase = 2;
      isTrusted = true;
    };
    pending = platform.installUpdate(new Event(), "offer", (body) => {
      assert.deepEqual(body, { token: "offer" });
      return response;
    });
    await assert.rejects(platform.installUpdate(new Event(), "offer", () => assert.fail()), /busy/);
  } finally {
    globalThis.Event = NativeEvent;
  }
  lunarHost.consumeUpdateClick("offer");
  assert.throws(() => lunarHost.consumeUpdateClick("offer"), /gesture_required/);
  const ack = lunarHost.updateReceived("offer");
  await assert.rejects(lunarHost.saveUpdate("offer"), /stale_update/);
  received();
  await ack;
  const undo = platform.beforeQuit(() => { throw new Error("disk full"); });
  await assert.rejects(lunarHost.saveUpdate("offer"), /disk full/);
  lunarHost.cancelUpdate("offer");
  await assert.rejects(pending, /cancelled/);
  assert.equal(platform.quitStarted(), false);
  undo();
  await assert.rejects(lunarHost.saveUpdate("offer"), /stale_update/);
  await lunarHost.save();
});
