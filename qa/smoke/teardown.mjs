// Checks the smoke scripts' tmux teardown without a browser or Lunar: stopTmux
// ends only the data root's own server, even a suspended one, within its
// bound, and settle runs it however the steps before it end. Every server is
// private to this script; the data root's socket is under a temporary root.
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { reporter, settle, stopTmux, tmuxSocket, tmuxSocketOf } from "./harness.mjs";

const { check, finish } = reporter();
const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => k !== "TMUX" && k !== "TMUX_PANE"));
const tmux = (socket, ...args) => execFileSync("tmux", ["-f", "/dev/null", "-S", socket, ...args], {
  env, encoding: "utf8", timeout: 5000, killSignal: "SIGKILL", stdio: ["ignore", "pipe", "pipe"],
}).trim();
// Starts a server at socket with one pane running argv; gives its PID.
const start = (socket, ...argv) => Number(tmux(socket, "new-session", "-d", "-P", "-F", "#{pid}", "--", ...argv));
const alive = (pid) => { try { process.kill(pid, 0); return true; } catch (error) { return error.code === "EPERM"; } };

const work = mkdtempSync(join(tmpdir(), "lunar-teardown-"));
const data = join(work, "data");
const socket = tmuxSocket(data);
mkdirSync(dirname(socket), { recursive: true, mode: 0o700 });
const other = mkdtempSync("/tmp/lu");
const otherSocket = join(other, "other");
const pids = [];
try {
  console.log("\nWhat names a tmux process's socket");
  for (const [args, want] of [
    ["tmux -u -f /dev/null -S /tmp/a/s new-session -d", "/tmp/a/s"],
    ["/opt/bin/tmux -uS/tmp/a/s kill-server", "/tmp/a/s"],
    ["tmux -S /tmp/b/s new-session -d -- sh -c true -S /tmp/a/s", "/tmp/b/s"],
    ["tmux new-session -d sh /tmp/a/s", null],
    ["tmux: server (/tmp/a/s)", "/tmp/a/s"],
    ["sleep 60 -S /tmp/a/s", null],
  ]) check(`${args} → ${want}`, tmuxSocketOf(args.split(" ")) === want, String(tmuxSocketOf(args.split(" "))));

  console.log("\nOnly the data root's server is stopped");
  // Its pane names the data root's socket, as an inert argument.
  const unrelated = start(otherSocket, "/bin/sh", "-c", "exec /bin/sleep 60", socket);
  pids.push(unrelated);
  let error = null;
  try { await stopTmux(data); } catch (e) { error = e; }
  check("no server at the socket is a clean stop", error === null, String(error));
  check("a server whose pane names the socket is left alone", alive(unrelated));
  const owned = start(socket, "/bin/sh", "-c", "trap '' HUP TERM; exec /bin/sleep 60");
  pids.push(owned);
  await stopTmux(data);
  check("the data root's server and pane end", !alive(owned));
  check("the other server keeps its pane", alive(unrelated) && tmux(otherSocket, "list-panes", "-a", "-F", "#{pane_dead}") === "0");
  let accepts = true;
  try { tmux(otherSocket, "new-window", "-d", "--", "/bin/sleep", "60"); } catch { accepts = false; }
  check("and accepts a new pane", accepts);

  console.log("\nA suspended server");
  const suspended = start(socket, "/bin/sleep", "60");
  pids.push(suspended);
  process.kill(suspended, "SIGSTOP");
  const began = Date.now();
  error = null;
  try { await stopTmux(data); } catch (e) { error = e; }
  const took = Date.now() - began;
  check("is stopped without error", error === null, String(error));
  check("and is gone", !alive(suspended));
  check("within the bound", took < 15000, `${took} ms`);
  check("the other server is still running", alive(unrelated));

  console.log("\nA failed step before it");
  const after = start(socket, "/bin/sleep", "60");
  pids.push(after);
  const failed = [];
  await settle((name, ok) => { if (!ok) failed.push(name); }, [
    ["the browser closes", async () => { throw new Error("browser gone"); }],
    ["Lunar stops", () => { throw new Error("lunar gone"); }],
    ["the data root's tmux server stops", () => stopTmux(data)],
  ]);
  check("is reported", failed.join(",") === "the browser closes,Lunar stops", failed.join(","));
  check("and the server is still stopped", !alive(after));
} catch (error) {
  check("harness", false, error.stack ?? String(error));
} finally {
  try { tmux(otherSocket, "kill-server"); } catch { /* gone */ }
  for (const pid of pids) { try { process.kill(pid, "SIGKILL"); } catch { /* gone */ } }
  rmSync(socket, { force: true });
  rmSync(other, { recursive: true, force: true });
  rmSync(work, { recursive: true, force: true });
}
finish();
