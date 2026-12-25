// Checks the smoke scripts' tmux teardown without a browser or Lunar: stopTmux
// ends only the data root's own server, even a suspended one, within its
// bound, and settle runs it however the steps before it end, even one that
// never does. Every server is private to this script; the data root's socket
// is under a temporary root.
import { execFileSync } from "node:child_process";
import { createServer } from "node:http";
import { existsSync, linkSync, mkdirSync, mkdtempSync, readdirSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, dirname, join } from "node:path";
import { reporter, settle, stopTmux, tmuxSocket } from "./harness.mjs";

const { check, finish } = reporter();
const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => k !== "TMUX" && k !== "TMUX_PANE"));
const tmuxWith = (socket, opts, ...args) => execFileSync("tmux", ["-f", "/dev/null", "-S", socket, ...opts, ...args], {
  env, encoding: "utf8", timeout: 5000, killSignal: "SIGKILL", stdio: ["ignore", "pipe", "pipe"],
}).trim();
const tmux = (socket, ...args) => tmuxWith(socket, [], ...args);
// Starts a server at socket, with the tmux options opts, and one pane running
// argv; gives its PID.
const startWith = (socket, opts, ...argv) => Number(tmuxWith(socket, opts, "new-session", "-d", "-P", "-F", "#{pid}", "--", ...argv));
const start = (socket, ...argv) => startWith(socket, [], ...argv);
const alive = (pid) => { try { process.kill(pid, 0); return true; } catch (error) { return error.code === "EPERM"; } };
// Gives the PIDs of the pane workers of the server at socket.
const panePids = (socket) => tmux(socket, "list-panes", "-a", "-F", "#{pane_pid}").split(/\s+/).filter(Boolean).map(Number);
// Waits a little for every pid to end, as pane workers do some moments after
// their server.
const gone = async (pids) => {
  for (const until = Date.now() + 5000; Date.now() < until; await new Promise((ok) => setTimeout(ok, 20))) {
    if (!pids.some(alive)) return true;
  }
  return false;
};
const usable = (socket) => {
  try {
    if (tmux(socket, "list-panes", "-a", "-F", "#{pane_dead}") !== "0") return false;
    tmux(socket, "new-window", "-d", "--", "/bin/sleep", "60");
    return true;
  } catch { return false; }
};

const work = mkdtempSync(join(tmpdir(), "lunar-teardown-"));
const data = join(work, "data");
const socket = tmuxSocket(data);
mkdirSync(dirname(socket), { recursive: true, mode: 0o700 });
const other = mkdtempSync("/tmp/lu");
// Servers that are not the data root's, though ps, which joins arguments with
// spaces, shows each with the data root's socket: one names it in its pane's
// command, one in the value of another tmux option, and one, in the shared
// directory, has a socket whose name is the data root's and goes on after a
// space. The last is started at <shared>/<alias>/../<socket name>, which
// cleans to the data root's socket, but alias is a symbolic link to a
// directory nested in other, so the filesystem puts its socket there; its -T
// value makes ps offer it as a candidate.
mkdirSync(join(other, "nested"));
const alias = join(dirname(socket), `teardown-alias-${process.pid}`);
symlinkSync(join(other, "nested"), alias);
const unrelated = [
  [join(other, "pane"), []],
  [join(other, "option"), ["-T", `RGB -S ${socket}`]],
  [`${socket} other`, []],
  [`${alias}/../${basename(socket)}`, ["-T", `RGB -S ${socket}`]],
];
const pids = [];
let stall;
// Servers reached by the data root's socket path that are not the data
// root's: one whose socket has a hard link at that path, and, on a
// case-insensitive volume, one at another spelling of its name.
const linked = join(other, "linked");
const upper = join(dirname(socket), basename(socket).toUpperCase());
writeFileSync(join(other, "probe"), "");
const caseless = existsSync(join(other, "PROBE")) && upper !== socket;
try {
  console.log("\nA server reached by the socket's path is not stopped");
  const viaLink = startWith(linked, ["-T", `RGB -S ${socket}`], "/bin/sleep", "60");
  pids.push(viaLink);
  linkSync(linked, socket);
  let error = null;
  try { await stopTmux(data); } catch (e) { error = e; }
  check("a hard link at the socket to another server's socket: no error", error === null, String(error));
  check("that server keeps its pane and accepts a new one", alive(viaLink) && usable(linked));
  check("and keeps its own socket", existsSync(linked));
  tmux(linked, "kill-server");
  rmSync(socket, { force: true });
  if (caseless) {
    const viaCase = startWith(upper, ["-T", `RGB -S ${socket}`], "/bin/sleep", "60");
    pids.push(viaCase);
    error = null;
    try { await stopTmux(data); } catch (e) { error = e; }
    check("another spelling of the socket's name: no error", error === null, String(error));
    check("that server keeps its pane and accepts a new one", alive(viaCase) && usable(upper));
    check("and keeps its socket", readdirSync(dirname(socket)).includes(basename(upper)));
    tmux(upper, "kill-server");
    rmSync(upper, { force: true });
  } else {
    console.log("  (skipped the other-spelling case: the volume is case-sensitive)");
  }

  console.log("\nOnly the data root's server is stopped");
  const others = unrelated.map(([at, opts]) => startWith(at, opts, "/bin/sh", "-c", "exec /bin/sleep 60", socket));
  pids.push(...others);
  error = null;
  try { await stopTmux(data); } catch (e) { error = e; }
  check("no server at the socket is a clean stop", error === null, String(error));
  const owned = start(socket, "/bin/sleep", "60");
  const workers = panePids(socket);
  pids.push(owned, ...workers);
  await stopTmux(data);
  check("the data root's server ends", !alive(owned));
  check("and so does its pane's worker", workers.length > 0 && await gone(workers), workers.join(","));
  unrelated.forEach(([at, opts], i) => {
    const what = at.startsWith(alias) ? "a server whose socket path cleans to the socket through a symbolic link" : opts.length ? `a server started with ${opts.join(" ")}` : at.startsWith(socket) ? `a server at "${at}"` : "a server whose pane names the socket";
    check(`${what} keeps its pane and accepts a new one`, alive(others[i]) && usable(at));
  });

  console.log("\nA suspended server");
  const suspended = start(socket, "/bin/sleep", "60");
  pids.push(suspended);
  process.kill(suspended, "SIGSTOP");
  const began = Date.now();
  error = null;
  try { await stopTmux(data, { failOnForced: true }); } catch (e) { error = e; }
  const took = Date.now() - began;
  check("reports a forced stop", error?.message === `tmux server of ${socket} had to be killed`, String(error));
  check("its socket is gone", !existsSync(socket));
  check("and is gone", !alive(suspended));
  check("within the bound", took < 20000, `${took} ms`);
  check("the other servers are still running", others.every(alive));

  console.log("\nFailed and stalled steps before it");
  // A loopback server that sends part of a JSON body and holds the response
  // open, as a stalled Lunar might.
  stall = createServer((_, res) => { res.writeHead(200, { "Content-Type": "application/json" }); res.write('{"runs": ['); });
  await new Promise((ok) => stall.listen(0, "127.0.0.1", ok));
  const url = `http://127.0.0.1:${stall.address().port}/api/runs`;
  const after = start(socket, "/bin/sleep", "60");
  pids.push(after);
  const failed = [];
  const settled = Date.now();
  await settle((name, ok) => { if (!ok) failed.push(name); }, [
    ["the browser closes", async () => { throw new Error("browser gone"); }],
    ["Lunar stops", () => { throw new Error("lunar gone"); }],
    ["a response stalls", async () => (await fetch(url)).json(), 500],
    ["a step never ends", () => new Promise(() => {}), 500],
    ["the data root's tmux server stops", () => stopTmux(data), null],
  ]);
  check("are reported", failed.join(",") === "the browser closes,Lunar stops,a response stalls,a step never ends", failed.join(","));
  check("and the server is still stopped", !alive(after));
  check("within the steps' bounds", Date.now() - settled < 20000, `${Date.now() - settled} ms`);
} catch (error) {
  check("harness", false, error.stack ?? String(error));
} finally {
  stall?.closeAllConnections();
  stall?.close();
  for (const at of [...unrelated.map(([at]) => at), linked, ...(caseless ? [upper] : [])]) { try { tmux(at, "kill-server"); } catch { /* gone */ } }
  for (const pid of pids) { try { process.kill(pid, "SIGKILL"); } catch { /* gone */ } }
  for (const at of [socket, `${socket} other`, alias, ...(caseless ? [upper] : [])]) rmSync(at, { force: true });
  rmSync(other, { recursive: true, force: true });
  rmSync(work, { recursive: true, force: true });
}
finish();
