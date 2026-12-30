// Deterministic stand-ins for claude, codex and opencode. Run as
//   node fixture-cli.mjs <state dir> <runtime> <args...>
// The state directory plays the part of the CLI's profile and the provider:
//   <runtime>.version   installed version
//   <runtime>.signed    present when a credential is stored
//   callback-<loginId>  the provider's browser return for one Codex login
//   log                 invocations and fixture events (never holds a secret)
import { appendFileSync, existsSync, readFileSync, readdirSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { join } from "node:path";
import { createInterface } from "node:readline";

const [state, runtime, ...args] = process.argv.slice(2);
const file = (name) => join(state, name);
const has = (name) => existsSync(file(name));
const read = (name, fallback = "") => has(name) ? readFileSync(file(name), "utf8").trim() : fallback;
const log = (line) => appendFileSync(file("log"), `${runtime} ${line}\n`);
const signed = () => has(`${runtime}.signed`);
const signIn = () => writeFileSync(file(`${runtime}.signed`), "");
const say = (value) => process.stdout.write(`${JSON.stringify(value)}\n`);
const command = args.join(" ");
log(`${process.pid} ${command}`);

const LATEST = { claude: "2.1.337", codex: "0.174.0", opencode: "2.5.1" };
const lines = () => createInterface({ input: process.stdin });

if (command === "--version") {
  console.log(read(`${runtime}.version`, LATEST[runtime]));
} else if (command === "update") {
  writeFileSync(file(`${runtime}.version`), LATEST[runtime]);
} else if (runtime === "claude") {
  claude();
} else if (runtime === "codex") {
  codex();
} else {
  opencode();
}

function claude() {
  if (command === "auth status --json") {
    say({ loggedIn: signed() });
    process.exitCode = signed() ? 0 : 1;
  } else if (command.startsWith("auth login")) {
    console.log("If the browser did not open, visit:\nhttps://claude.ai/oauth/authorize?fixture=1");
    lines().once("line", (code) => { if (code === "fixture-code") signIn(); process.exit(code === "fixture-code" ? 0 : 1); });
  } else if (args[0] === "-p") {
    lines().on("line", (line) => {
      const request = JSON.parse(line);
      if (request.type !== "control_request") { log("unexpected user turn"); process.exit(1); }
      const models = Array.from({ length: 12 }, (_, i) => ({
        value: `claude-fixture-${i + 1}`, displayName: `Claude Fixture ${i + 1}`,
        supportsEffort: true, supportedEffortLevels: ["high"],
      }));
      say({ type: "control_response", response: { subtype: "success", request_id: request.request_id, response: { models } } });
    });
  } else process.exit(2);
}

function codex() {
  if (command === "login status") {
    console.log(signed() ? "Logged in using ChatGPT" : "Not logged in");
    process.exitCode = signed() ? 0 : 1;
    return;
  }
  if (command !== "app-server --listen stdio://") process.exit(2);
  let mine = null;
  lines().on("line", (line) => {
    const { id, method, params } = JSON.parse(line);
    if (id === undefined) return;
    const reply = (result) => say({ id, result });
    if (method === "initialize") reply({ codexHome: state });
    else if (method === "model/list") {
      reply(params.cursor ? { data: [{ id: "gpt-b", displayName: "GPT B" }], nextCursor: null }
        : { data: [{ id: "gpt-a", displayName: "GPT A" }], nextCursor: "page-2" });
    } else if (method === "account/login/start") {
      mine = `L${Number(read("logins", "0")) + 1}`;
      writeFileSync(file("logins"), mine.slice(1));
      log(`login-start ${mine}`);
      reply({ type: "chatgpt", loginId: mine, authUrl: `https://auth.openai.com/oauth/authorize?login=${mine}` });
      // Every provider return is delivered to whichever server is listening,
      // so a late return for an abandoned attempt reaches the newer one.
      const delivered = new Set();
      setInterval(() => {
        for (const name of readdirSync(state).filter((n) => n.startsWith("callback-"))) {
          if (delivered.has(name)) continue;
          delivered.add(name);
          const loginId = name.slice("callback-".length);
          if (loginId === mine) signIn();
          log(`callback ${loginId} to ${mine}`);
          say({ method: "account/login/completed", params: { loginId, success: true } });
        }
      }, 50);
    } else if (method === "account/login/cancel") {
      log(`login-cancel ${params.loginId}`);
      reply({ status: "canceled" });
    }
  });
}

function opencode() {
  if (args[0] === "serve") serve(Number(args[args.indexOf("--port") + 1]));
  else process.exit(2);
}

function serve(port) {
  let inspecting = false;
  const model = (id, providerID, cost) => ({
    id, providerID, name: id.toUpperCase(), enabled: true, cost: [{ input: cost, output: cost }],
  });
  const server = createServer(async (request, response) => {
    const expected = Buffer.from(`opencode:${process.env.OPENCODE_PASSWORD}`).toString("base64");
    if (request.headers.authorization !== `Basic ${expected}`) { response.writeHead(401).end(); return; }
    const send = (value, status = 200) => response.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(value));
    const data = (value) => send({ data: value });
    switch (request.url) {
      case "/api/experimental/migration/v1":
        return send({ status: "completed" });
      case "/api/plugin":
        return data([{ id: "acme" }]);
      case "/api/provider":
        inspecting = true;
        return data([{ id: "opencode", name: "OpenCode Zen" }, ...(signed() ? [{ id: "acme", name: "Acme" }] : [])]);
      case "/api/model":
        return data([model("free", "opencode", 0), model("a1", "acme", 1), model("a2", "acme", 1)]);
      case "/api/integration":
        // Catalog checks read providers first. Sign-in loads integrations directly.
        if (!inspecting) log(`${process.pid} sign-in server`);
        return data([{ id: "acme", name: "Acme", connections: signed() ? [{ type: "credential" }] : [],
          methods: [{ id: "key", type: "key", label: "Acme key", form: [{ type: "string", key: "tenant", title: "Tenant", required: true }] }] }]);
      case "/api/integration/acme/connect/key": {
        if (request.method !== "POST") return send({}, 405);
        let body = "";
        for await (const chunk of request) body += chunk;
        const { key, answer } = JSON.parse(body);
        log(`tenant ${answer.tenant}`);
        if (key !== "fixture-key") return send({}, 400);
        signIn();
        return data({});
      }
      default:
        return send({}, 404);
    }
  });
  server.listen(port, "127.0.0.1", () => console.log(`server listening on http://127.0.0.1:${server.address().port}`));
}
