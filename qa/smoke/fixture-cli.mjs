// Deterministic stand-ins for claude, codex and opencode. Run as
//   node fixture-cli.mjs <state dir> <runtime> <args...>
// The state directory plays the part of the CLI's profile and the provider:
//   <runtime>.version   installed version
//   <runtime>.signed    present when a credential is stored
//   callback-<loginId>  the provider's browser return for one Codex login
//   log                 one line per invocation (never holds a secret)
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

const LATEST = { claude: "2.1.337", codex: "0.174.0", opencode: "1.19.6" };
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
  if (command === "auth list") {
    const entry = signed() ? "●  Acme api\n│\n" : "";
    console.log(`┌  Credentials fixture/auth.json\n│\n${entry}└  ${signed() ? 1 : 0} credentials`);
  } else if (args[0] === "serve") {
    serve(Number(args[args.indexOf("--port") + 1]));
  } else if (command === "auth login --provider acme --method Acme key") {
    terminalLogin();
  } else process.exit(2);
}

function serve(port) {
  const model = (id, cost) => ({ id, name: id.toUpperCase(), status: "active", release_date: "2026-01-01", cost: { input: cost, output: cost } });
  createServer((request, response) => {
    const expected = Buffer.from(`${process.env.OPENCODE_SERVER_USERNAME}:${process.env.OPENCODE_SERVER_PASSWORD}`).toString("base64");
    if (request.headers.authorization !== `Basic ${expected}`) { response.writeHead(401).end(); return; }
    const answer = (value) => { response.writeHead(200, { "Content-Type": "application/json" }); response.end(JSON.stringify(value)); };
    if (request.url === "/provider") {
      answer({
        all: [
          { id: "opencode", name: "OpenCode Zen", source: "custom", env: [], models: { free: model("free", 0) } },
          { id: "acme", name: "Acme", source: signed() ? "api" : "custom", env: ["ACME_KEY"], models: { a1: model("a1", 1), a2: model("a2", 1) } },
        ],
        connected: signed() ? ["opencode", "acme"] : ["opencode"],
      });
    } else if (request.url === "/provider/auth") {
      answer({ acme: [{ type: "api", label: "Acme key", prompts: [{ type: "text", key: "tenant", message: "Tenant" }] }] });
    } else response.writeHead(404).end();
  }).listen(port, "127.0.0.1", () => console.log(`opencode server listening on http://127.0.0.1:${port}`));
}

// Clack-style prompts on the private terminal Lunar opens.
function terminalLogin() {
  if (!process.stdin.isTTY) { log("login without a terminal"); process.exit(1); }
  process.stdin.setRawMode(true);
  let typed = "";
  let answered = 0;
  process.stdin.on("data", (data) => {
    typed += data;
    if (!typed.includes("\r")) return;
    const value = typed.slice(0, typed.indexOf("\r"));
    typed = "";
    if (answered++ === 0) {
      log(`tenant ${value}`);
      process.stdout.write("◇  Tenant\r\n│\r\n◆  Enter your API key\r\n│  _\r\n└\r\n");
      return;
    }
    if (value === "fixture-key") signIn();
    process.stdout.write("◇  Enter your API key\r\n└  Done\r\n", () => process.exit(value === "fixture-key" ? 0 : 1));
  });
  process.stdout.write("┌  Add credential\r\n│\r\n◆  Tenant\r\n│  _\r\n└\r\n");
}
