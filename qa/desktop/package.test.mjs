import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const root = fileURLToPath(new URL("../..", import.meta.url));

test("production and interactive fixture packages have no agent policy", {
  skip: process.platform !== "darwin" || process.arch !== "arm64",
}, (t) => {
  const dir = mkdtempSync(join(tmpdir(), "lunar-package-test-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  for (const variant of ["app", "fixture"]) {
    const bundle = join(dir, `${variant}.app`);
    const suffix = variant === "fixture" ? ["--id-suffix", "qa-package-check"] : [];
    const built = spawnSync("bash", ["tools/app.sh", "--variant", variant, ...suffix, "-o", bundle], {
      cwd: root, encoding: "utf8", timeout: 180000,
    });
    assert.equal(built.status, 0, built.error?.message ?? built.stderr);
    const plist = join(bundle, "Contents", "Info.plist");
    const read = (key) => spawnSync("/usr/bin/plutil", ["-extract", key, "raw", plist], { encoding: "utf8", timeout: 5000 });
    const id = read("CFBundleIdentifier");
    assert.equal(id.status, 0, id.stderr);
    assert.equal(id.stdout.trim(), variant === "app" ? "io.github.apogeedev.lunar" : "io.github.apogeedev.lunar.fixture.qa-package-check");
    const agent = read("LSUIElement");
    assert.equal(agent.status, 1, agent.stdout + agent.stderr);
    assert.match(agent.stdout + agent.stderr, /No value at that key path/);
  }
});
