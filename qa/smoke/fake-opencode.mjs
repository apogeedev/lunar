// An OpenCode 2 run server with no model behind it. The browser journey arranges
// requests at /_control and reads what the adapter sent at /_log.
import { createServer } from "node:http";

const args = process.argv.slice(2);
if (args[0] === "--version") {
  console.log("2.5.1");
  process.exit(0);
}
if (args[0] !== "serve") process.exit(2);
const port = Number(args[args.indexOf("--port") + 1]);

const messages = [];
const log = [];
let session;
let pending = { permission: [], form: [] };
let drop = false;
const storedTools = new Map();
const server = createServer(async (req, res) => {
  let body = "";
  for await (const chunk of req) body += chunk;
  const input = body ? JSON.parse(body) : undefined;
  const send = (value, status = 200) => res.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(value));
  const data = (value) => send({ data: value });
  const path = new URL(req.url, "http://localhost").pathname;
  if (path === "/_control") {
    const { parts, lose, permission = [], question = [] } = input;
    drop = Boolean(lose);
    for (const part of parts ?? []) {
      const { id, state } = part;
      storedTools.set(id, { id, type: "assistant", content: [{ id, type: "tool", name: "question", state }] });
    }
    pending = {
      permission: permission.map(({ id, command, save }) => ({ id, sessionID: session, action: "bash", resources: [command], save })),
      form: question.map(({ id, questions, tool }) => ({
        id, sessionID: session,
        metadata: { kind: "question", ...(tool && { tool: { messageID: tool, id: tool } }) },
        fields: questions.map(({ question, header, options, multiple }, i) => ({
          key: String(i), type: multiple ? "multiselect" : "string", title: header, description: question, custom: true,
          options: options.map(({ label, description }) => ({ label, value: label, description })),
        })),
      })),
    };
    return send(true);
  }
  if (path === "/_log") return send(log);
  if (path === "/api/event") return res.writeHead(200, { "Content-Type": "text/event-stream" }).flushHeaders();
  if (path === "/api/experimental/migration/v1") return send({ status: "completed" });
  if (path === "/api/session" && req.method === "POST") {
    session = input.id;
    return data({ id: session });
  }
  if (path === "/api/session") return data([]);
  if (path === "/api/session/active") return data(session ? { [session]: {} } : {});
  if (path === `/api/session/${session}/message`) return data(messages);
  if (path.startsWith(`/api/session/${session}/message/`)) {
    const message = storedTools.get(path.split("/").at(-1));
    return message ? data(message) : send({}, 404);
  }
  if (path === `/api/experimental/session/${session}/instructions/entries/lunar.standing`) return data(true);
  if (path === `/api/session/${session}/prompt`) {
    messages.push({ id: input.id, type: "user", text: input.text, time: { created: Date.now() } });
    return data(true);
  }
  if (path === `/api/session/${session}/permission`) return data(pending.permission);
  if (path === `/api/session/${session}/form`) return data(pending.form);
  const reply = path.match(/^\/api\/session\/[^/]+\/(permission|form)\/([^/]+)\/reply$/);
  if (reply) {
    const [, kind, id] = reply;
    if (!pending[kind].some((p) => p.id === id)) return send({}, 404);
    pending[kind] = pending[kind].filter((p) => p.id !== id);
    log.push({ path: `/${kind}/${id}/reply`, body: input });
    if (drop) return void res.destroy();
    return data(true);
  }
  send({}, 404);
});
server.listen(port, "127.0.0.1", () => console.log(`server listening on http://127.0.0.1:${server.address().port}`));
