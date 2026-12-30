// Shared prerequisites for the injection-only journeys. All requests go through
// the fixture's existing bound app driver.
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { processesNaming, tmuxSocket, until } from "../smoke/harness.mjs";
import { alive, commandOf, inAgent } from "./harness.mjs";

export function buildSeed(desktop) {
  const seed = join(desktop.work, "seed");
  desktop.buildHelper("seed build", ["-o", seed, "./qa/smoke/seed"], { timeout: 240000 });
  return seed;
}

export function seedFolder(seed, data, folder) {
  const id = Number(execFileSync(seed, [data, "folder", folder], { encoding: "utf8", timeout: 30000 }).trim());
  if (!Number.isSafeInteger(id) || id < 1) throw new Error("seeding the folder returned no ID");
  return id;
}

export async function startFixtureAgent(desktop, app, root, folderId, prompt, executable = desktop.binary) {
  if (app.hidden) {
    if (!(await until(async () => {
      try { return (await app.probe("overview")).bound; } catch { return false; }
    }, 30000))) throw new Error("the hidden bound board did not become ready");
  } else await app.wait("the bound board", () => document.documentElement.dataset.profileReady === "true"
    && document.querySelector('meta[name="lunar-binding"]')?.content, null, 30000);
  const created = await app.request("POST", "/api/cards", { body: { prompt } });
  if (created.status !== 201 || !created.body?.id) throw new Error(`creating the fixture card returned ${created.status}`);
  const session = await app.request("GET", "/api/session");
  if (session.status !== 200 || !session.body?.token) throw new Error("the fixture page has no session");
  const headers = { "X-Lunar-Session": session.body.token };
  const started = await app.request("POST", `/api/cards/${created.body.id}/run`, {
    headers, body: { key: "failure-probe", folderId, runtime: "claude", model: "claude-fixture-1", prompt },
  });
  if (started.status !== 200 || !started.body?.id) throw new Error(`starting the fixture agent returned ${started.status}`);

  const { id } = started.body;
  const record = join(root, "fixture-runs", `${id}.jsonl`);
  const turns = () => {
    if (!existsSync(record)) return [];
    return readFileSync(record, "utf8").trim().split("\n").filter(Boolean).map((line) => JSON.parse(line));
  };
  const socket = tmuxSocket(root);
  const pane = () => {
    const { TMUX, TMUX_PANE, ...env } = process.env;
    try {
      return execFileSync("tmux", ["-S", socket, "list-panes", "-a", "-F", "#{pid} #{pane_id} #{pane_pid} #{pane_dead}"], {
        env, encoding: "utf8", timeout: 2000, stdio: ["ignore", "pipe", "ignore"],
      }).trim();
    } catch { return ""; }
  };
  let original;
  if (!(await until(() => {
    original = pane();
    const agentPid = Number(original.split(" ")[2]);
    return /^\d+ %\d+ \d+ 0$/.test(original) && alive(agentPid)
      && commandOf(agentPid) === executable && inAgent(agentPid);
  }, 10000))) throw new Error("the packaged fixture agent did not start in its board's tmux pane");

  const interaction = async () => {
    const reply = await app.request("GET", `/api/runs/${id}/interaction`, { headers, timeoutMs: 3000 });
    if (reply.status !== 200) throw new Error(`reading the fixture interaction returned ${reply.status}`);
    return reply.body;
  };
  const agentPid = Number(original.split(" ")[2]);
  const live = () => alive(agentPid) && pane() === original;
  const delivered = () => JSON.stringify(turns()) === JSON.stringify([prompt]);
  const kickoff = async () => {
    if (!(await until(async () => (await interaction())?.kickoff?.state === "delivered" && delivered() && live(), 15000))) {
      throw new Error("the fixture kickoff did not settle with one delivery to the live pane");
    }
  };
  return { id, headers, socket, server: Number(original.split(" ")[0]), interaction, live, turns, delivered, kickoff };
}

export function checkBoardSockets(desktop, sockets, check) {
  const left = sockets.filter((socket) => existsSync(socket) || processesNaming(socket).length > 0);
  check("no tmux server or socket of any board is left", left.length === 0, desktop.sanitized(left.join()));
}
