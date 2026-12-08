// A stand-in for `opencode serve` on a run, with no model behind it. Requests are
// put to it, and what it was told is read back, through /_control and /_log.
import { createServer } from "node:http";

const args = process.argv.slice(2);
if (args[0] !== "serve") process.exit(0); // `db` before a server starts
const port = Number(args[args.indexOf("--port") + 1]);

const messages = [];
const log = [];
let pending = { permission: [], question: [] };
let drop = false; // lose the response to the next reply taken

createServer(async (req, res) => {
  let body = "";
  for await (const chunk of req) body += chunk;
  const input = body ? JSON.parse(body) : undefined;
  const send = (value, status = 200) => res.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(value));
  const path = req.url;
  if (path === "/event") return res.writeHead(200, { "Content-Type": "text/event-stream" }).flushHeaders();
  if (path === "/_control") {
    // `parts` are tool calls the session's record shows from now on.
    const { parts, lose, ...asked } = input;
    drop = Boolean(lose);
    if (parts) messages.push({ info: { id: `msg_${messages.length + 1}`, role: "assistant", time: { created: Date.now(), completed: Date.now() } }, parts });
    pending = { permission: [], question: [], ...asked };
    return send(true);
  }
  if (path === "/_log") return send(log);
  if (path === "/session" && req.method === "POST") return send({ id: "ses_1" });
  if (path === "/session/ses_1") return send({ id: "ses_1" });
  if (path === "/session/status") return send({ ses_1: { type: "busy" } });
  if (path === "/session/ses_1/message") return send(messages);
  if (path === "/session/ses_1/prompt_async") {
    messages.push({ info: { id: "msg_1", role: "user", time: { created: Date.now() } }, parts: [{ id: "prt_1", type: "text", text: input.parts[0].text }] });
    return send(true);
  }
  if (path === "/permission" || path === "/question") return send(pending[path.slice(1)]);
  const reply = path.match(/^\/(permission|question)\/([^/]+)\/(reply|reject)$/);
  if (reply) {
    const [, kind, id] = reply;
    if (!pending[kind].some((p) => p.id === id)) return send({}, 404);
    pending[kind] = pending[kind].filter((p) => p.id !== id);
    log.push({ path, body: input });
    if (drop) return void res.destroy();
    return send(true);
  }
  send({}, 404);
}).listen(port, "127.0.0.1", () => console.log(`opencode server listening on http://127.0.0.1:${port}`));
