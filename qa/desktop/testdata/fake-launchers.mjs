// Preloaded in test subprocesses. No child process can run from these scripts.
import childProcess from "node:child_process";
import { EventEmitter } from "node:events";
import fs from "node:fs";
import { syncBuiltinESMExports } from "node:module";
import { userInfo } from "node:os";
import { basename } from "node:path";
import { PassThrough } from "node:stream";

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

  const child = new EventEmitter();
  child.stdout = new PassThrough();
  setImmediate(() => {
    const fail = options.find((option) => option.startsWith("--fail="));
    const missingProof = process.env.QA_TEST_MISSING_PROOF === fail;
    if (fail && !missingProof) {
      const suffix = name === "profiles.mjs" ? ", with two live agents and the window hidden" : "";
      child.stdout.write(`injected ${fail}${suffix}\n`);
    }
    child.stdout.end(`\nCleanup\n  ok no process of the run is left\n  7 checks passed, ${fail ? 1 : 0} failed\n`);
    child.emit("close", fail ? 1 : 0, null);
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
