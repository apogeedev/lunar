// Signing in from the Mac app: adapter.js with the app's own platform.js, whose
// window cannot open the provider's page itself.
import test from "node:test";
import assert from "node:assert/strict";
import { registerHooks } from "node:module";

registerHooks({
  resolve: (specifier, context, next) =>
    next(specifier === "./platform.js" ? new URL("../../cmd/lunar/desktop/platform.js", import.meta.url).href : specifier, context),
});

const url = "https://auth.openai.com/oauth/authorize?x=1";
const flow = { events: [], opens: [], cancels: 0, openStatus: 204 };
const popups = [];
globalThis.window = {
  webkit: { messageHandlers: { external: { postMessage() {} } } },
  open: (...args) => { popups.push(args); },
};
globalThis.fetch = async (path, options = {}) => {
  const body = (value, status = 200) => ({ ok: status < 400, status, json: async () => value });
  if (path === "/api/session") return body({ token: "t" });
  assert.equal(options.headers["X-Lunar-Session"], "t");
  if (path.endsWith("/start")) return body({ flow: "f", nonce: "n", ...flow.events.shift() }, 201);
  if (path === "/api/onboarding/flows/f/open") {
    flow.opens.push(JSON.parse(options.body));
    return body(flow.openStatus === 204 ? null : { error: "open_failed" }, flow.openStatus);
  }
  if (path.endsWith("/cancel")) { flow.cancels++; return body(null, 204); }
  return body(flow.events.length > 1 ? flow.events.shift() : flow.events[0]);
};
const { runtimeActions } = await import("../../cmd/lunar/web/adapter.js");
const browser = { done: false, event: { kind: "browser", url } };
const success = { done: true, event: { kind: "success" } };
const begin = (events, openStatus) => Object.assign(flow, { events, openStatus, opens: [], cancels: 0 });

test("the host opens the page of the flow, once, and the panel gets its link", async () => {
  begin([browser, { done: false, event: { ...browser.event, code: "ABCD-EFGH" } }, success], 204);
  const shown = [];
  await runtimeActions.login("codex", { onEvent: (event) => shown.push(event) });
  assert.deepEqual(flow.opens, [{ nonce: "n" }]);
  assert.deepEqual(shown.map((event) => event.url), [url, url, undefined]);
  assert.equal(shown[1].code, "ABCD-EFGH");
});

test("a page that did not open ends nothing, and cancel and retry work", async (t) => {
  t.mock.method(console, "warn", () => {});
  begin([browser], 502);
  let shown;
  const link = new Promise((resolve) => { shown = resolve; });
  const attempt = assert.rejects(runtimeActions.login("codex", { onEvent: shown }), { code: "cancelled" });
  assert.equal((await link).url, url);
  await runtimeActions.cancelLogin("codex");
  await attempt;
  assert.equal(flow.cancels, 1);
  begin([browser, success], 204);
  await runtimeActions.login("codex");
  assert.equal(flow.opens.length, 1);
});

test("nothing opens through the window", () => assert.deepEqual(popups, []));
