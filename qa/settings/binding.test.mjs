// The Mac app binds a page to its board: adapter.js with the app's own
// platform.js sends the binding it was served with on every request, and a page
// the app calls stale sends nothing more.
import test from "node:test";
import assert from "node:assert/strict";
import { registerHooks } from "node:module";

registerHooks({
  resolve: (specifier, context, next) =>
    next(specifier === "./platform.js" ? new URL("../../cmd/lunar/desktop/platform.js", import.meta.url).href : specifier, context),
});

const bound = "g1.board-a.signature";
globalThis.window = { webkit: { messageHandlers: { external: { postMessage() {} } } } };
globalThis.document = { querySelector: (selector) => (selector === 'meta[name="lunar-binding"]' ? { content: bound } : null) };

const sent = [];
let refuse = () => null; // (path, options) -> [status, body] or null
globalThis.fetch = async (path, options = {}) => {
  sent.push({ path, method: options.method ?? "GET", headers: options.headers ?? {} });
  const [status, value] = refuse(path, options) ?? (path === "/api/session" ? [200, { token: "t" }] : [200, { lanes: [] }]);
  return { ok: status < 400, status, json: async () => value };
};
const adapter = await import("../../cmd/lunar/web/adapter.js");

test("every request of the page carries its binding, whatever it sends", async () => {
  await adapter.loadBoard();
  await adapter.createProject("P");
  await adapter.deleteProject("p");
  await adapter.createCard("p", "Do it");
  await adapter.archiveCard("c1");
  await adapter.unarchiveCard("c1");
  await adapter.loadRuns(); // a session call: the token request and the call
  assert.ok(sent.length >= 8, `${sent.length} requests`);
  for (const r of sent) assert.equal(r.headers["X-Lunar-Binding"], bound, `${r.method} ${r.path}`);
  assert.ok(sent.some((r) => r.method === "POST" && r.path === "/api/cards/c1/unarchive"));
  assert.ok(sent.some((r) => r.path === "/api/session"));
  assert.ok(sent.some((r) => r.headers["X-Lunar-Session"] === "t"));
});

test("a refused session is renewed once, with the binding, and a stale page is not replayed", async () => {
  sent.length = 0;
  let calls = 0;
  refuse = (path) => (path === "/api/runs" && calls++ === 0 ? [403, { error: "no_session" }] : null);
  await adapter.loadRuns();
  assert.equal(sent.filter((r) => r.path === "/api/runs").length, 2, "sent once more");
  assert.ok(sent.some((r) => r.path === "/api/session"), "renewed");
  assert.ok(sent.every((r) => r.headers["X-Lunar-Binding"] === bound));

  // A switch comes between the refusal and the renewal: the board is not the page's.
  sent.length = 0;
  refuse = (path) => {
    if (path === "/api/runs") return [403, { error: "no_session" }];
    if (path === "/api/session") return [409, { error: "stale_profile" }];
    return null;
  };
  await assert.rejects(adapter.loadRuns(), (e) => e.status === 409 && e.code === "stale_profile");
  assert.equal(sent.filter((r) => r.path === "/api/runs").length, 1, "the request was not sent again");
  assert.equal(sent.at(-1).path, "/api/session");

  // Nothing at all is sent by this page afterwards, whatever its timers do.
  sent.length = 0;
  refuse = () => null;
  await assert.rejects(adapter.loadBoard(), (e) => e.code === "stale_profile");
  await assert.rejects(adapter.createProject("Late"), (e) => e.code === "stale_profile");
  assert.equal(sent.length, 0);
});
