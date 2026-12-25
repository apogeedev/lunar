import { execFile, spawn } from "node:child_process";
import { closeSync, existsSync, openSync, readFileSync } from "node:fs";
import { promisify } from "node:util";
import { until } from "../smoke/harness.mjs";

const run = promisify(execFile);

export async function buildMonitor(source, binary) {
  await run("/usr/bin/xcrun", ["clang", "-Wall", "-Wextra", "-framework", "Cocoa", source, "-o", binary], { timeout: 30000 });
}

export class HiddenMonitor {
  #child;
  #closed;
  #result;
  #output = "";
  #errors = "";

  constructor(binary, id) {
    const child = this.#child = spawn(binary, [id], { stdio: ["pipe", "pipe", "pipe"] });
    child.stdin.on("error", () => {}); // premature exit is checked by ready/finish
    child.stdout.setEncoding("utf8").on("data", (text) => { this.#output += text; });
    child.stderr.setEncoding("utf8").on("data", (text) => { this.#errors += text; });
    this.#closed = new Promise((resolve) => {
      child.on("error", (error) => { this.#errors += error.message; });
      child.once("close", (code, signal) => {
        this.#result = { code, signal };
        resolve(this.#result);
      });
    });
  }

  async ready() {
    await until(() => this.#output === "ready\n" || this.#result, 5000);
    if (this.#output !== "ready\n" || this.#result || this.#errors) {
      throw new Error(`workspace monitor failed to arm: ${this.#errors}`);
    }
  }

  async finish() {
    const timer = setTimeout(() => this.#child.kill("SIGKILL"), 5000);
    try {
      this.#child.stdin.end("q");
      const { code } = await this.#closed;
      if (code !== 0 || this.#output !== "ready\nfinished\n" || this.#errors) {
        throw new Error(`workspace monitor failed: ${this.#errors || `exit ${code}`}`);
      }
    } finally {
      clearTimeout(timer);
    }
  }
}

export function spawnHidden(binary, env, log, cwd) {
  const fd = openSync(log, "wx", 0o600);
  try {
    const child = spawn(binary, [], { cwd, env, stdio: ["ignore", fd, fd] });
    const exited = new Promise((resolve) => {
      let error;
      child.once("error", (problem) => { error = problem; });
      child.once("close", (code, signal) => resolve({ code, signal, error }));
    });
    return { child, exited };
  } finally {
    closeSync(fd);
  }
}

export function gradeHiddenExit({ code, signal, error }, log, startupFailure) {
  const output = existsSync(log) ? readFileSync(log, "utf8") : "";
  const lines = output.split("\n");
  const failures = lines.filter((line) => line.startsWith("hidden fixture: "));
  if (error || signal || !lines.includes("hidden fixture armed")) {
    throw new Error(`hidden fixture exited without proof: ${error ?? signal ?? code}\n${output}`);
  }
  if (startupFailure && code === 1 && failures.length === 1 &&
      failures[0] === "hidden fixture: Lunar could not start" && output.includes("lunar: LUNAR_DESKTOP_ROOT:") &&
      !lines.includes("hidden fixture terminated")) return;
  if (startupFailure || code !== 0 || failures.length ||
      !lines.includes("hidden fixture accessory policy confirmed") || !lines.includes("hidden fixture terminated")) {
    throw new Error(`hidden fixture failed (exit ${code}):\n${output}`);
  }
}
