// Blocks fixture commands and allows only controlled aggregate stand-ins.
import childProcess from "node:child_process";
import { EventEmitter } from "node:events";
import fs from "node:fs";
import { syncBuiltinESMExports } from "node:module";
import { userInfo } from "node:os";
import { basename } from "node:path";
import { PassThrough } from "node:stream";

const realSpawn = childProcess.spawn;

function unexpected(file) {
  console.error("unexpected setup or launch:", file);
  throw new Error("external commands and setup are disabled in this test");
}

childProcess.execFile = unexpected;
childProcess.execFileSync = (file, args) => {
  if (process.env.QA_TEST_BOUNDARIES === "1" && file === "/usr/bin/which" && args[0] === "tmux") return "/fake/tmux\n";
  if (process.env.QA_TEST_AGGREGATE !== "1") return unexpected(file);
  switch (file) {
    case "/usr/sbin/sysctl": return "1";
    case "/usr/bin/stat": return String(userInfo().uid);
    case "/usr/bin/which": return "/fake/tool";
    case "/usr/bin/xcrun": return "/fake/clang";
    default: return unexpected(file);
  }
};
childProcess.spawn = (file, args) => {
  if (process.env.QA_TEST_AGGREGATE !== "1" || file !== process.execPath) return unexpected(file);
  const [script, ...options] = args;
  const name = basename(script);
  console.log("fake job " + JSON.stringify([name, ...options]));

  if (process.env.QA_TEST_INTERRUPT_ROOT) {
    return realSpawn(file, ["--input-type=module", "-e", `
      import { writeFileSync, unlinkSync } from "node:fs";
      import { join } from "node:path";
      const file = join(process.env.QA_TEST_INTERRUPT_ROOT, "child-resource");
      writeFileSync(file, "live");
      const cleanup = setTimeout(() => { unlinkSync(file); process.exitCode = 99; }, 5000);
      process.on("SIGINT", () => {
        clearTimeout(cleanup);
        setTimeout(() => {
          unlinkSync(file);
          console.log("stand-in cleaned up after SIGINT");
          process.exitCode = 1;
        }, 20);
      });
      process.kill(process.ppid, "SIGINT");
    `], { stdio: ["ignore", "pipe", "inherit"] });
  }

  const child = new EventEmitter();
  child.stdout = new PassThrough();
  setImmediate(() => {
    const fail = options.find((option) => option.startsWith("--fail="));
    const variant = fail === "--fail=page" ? process.env.QA_TEST_BAD_RESULT : "";
    if (variant === "refusal") {
      child.stdout.end();
      child.emit("close", 2, null);
      return;
    }
    const errors = {
      agent: "waited 15000 ms for the agent to get the prompt",
      page: "the script did not finish in time",
      hidden: "waited 15000 ms for delivery while hidden",
      interrupt: "interrupted by SIGINT",
      timeout: "waited 3000 ms for something that never comes (--fail=timeout)",
    };
    if (fail && !["missing marker", "setup failure"].includes(variant)) {
      const suffix = name === "profiles.mjs" ? ", with two live agents and the window hidden" : "";
      child.stdout.write(`injected ${fail}${suffix}\n`);
    }
    if (fail) {
      const error = ["setup failure", "wrong failure"].includes(variant) ? "the fixture did not connect" : errors[fail.slice(7)];
      child.stdout.write(`  FAIL the journey finishes — Error: ${error}\n`);
    }
    if (variant === "extra failure") child.stdout.write("  FAIL an earlier check\n");
    if (variant !== "missing cleanup") child.stdout.write("\nCleanup\n");
    if (variant !== "missing process proof") child.stdout.write("  ok   no process of the run is left\n");
    if (variant !== "leaked socket") child.stdout.write("  ok   no tmux server or socket of any board is left\n");
    if (variant !== "missing file proof") child.stdout.write("  ok   and no file\n");
    const cleanupErrors = {
      "leaked socket": "no tmux server or socket of any board is left",
      "leaked child": "no process of the run is left",
      "forced kill": "the tmux servers of its boards stop — had to be killed",
      "failed cleanup": "its files are removed",
    };
    if (cleanupErrors[variant]) child.stdout.write(`  FAIL ${cleanupErrors[variant]}\n`);
    const failureCount = variant === "wrong totals" ? 2 : Number(Boolean(fail));
    child.stdout.end(variant === "missing totals" ? "" : `\n7 checks passed, ${failureCount} failed\n`);
    child.emit("close", fail && variant !== "wrong exit code" ? 1 : 0, null);
  });
  return child;
};

if (process.env.QA_TEST_AGGREGATE === "1") {
  Object.defineProperty(process, "platform", { value: "darwin" });
} else if (process.env.QA_TEST_PREFLIGHT === "1") {
  Object.defineProperty(process, "platform", { value: "qa-test" });
}
if (process.env.QA_TEST_BOUNDARIES !== "1") fs.mkdtempSync = () => unexpected("mkdtempSync");
syncBuiltinESMExports();
