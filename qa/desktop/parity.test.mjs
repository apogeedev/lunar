import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const root = fileURLToPath(new URL("../..", import.meta.url));
const modeModule = new URL("./mode.mjs", import.meta.url).href;
const preload = `
import { registerHooks } from "node:module";

registerHooks({
  resolve(specifier, context, nextResolve) {
    if (context.parentURL?.endsWith("/qa/desktop/parity.mjs")) {
      if (specifier === "./harness.mjs") return { url: "qa:desktop", shortCircuit: true };
      if (specifier === "node:child_process") return { url: "qa:exec", shortCircuit: true };
    }
    return nextResolve(specifier, context);
  },
  load(url, context, nextLoad) {
    if (url === "qa:exec") return {
      format: "module", shortCircuit: true,
      source: \`
        import assert from "node:assert/strict";
        export function execFileSync(file, args) {
          if (file === "/bin/sh") {
            assert.equal(args.at(-1), "/fake/Lunar.app");
            console.log("fake signature inspection");
            return "flags=0x10002(adhoc,runtime)";
          }
          assert.fail("unexpected subprocess: " + file);
        }
      \`,
    };
    if (url === "qa:desktop") return {
      format: "module", shortCircuit: true,
      source: \`
        import assert from "node:assert/strict";
        import { requireInteractive } from ${JSON.stringify(modeModule)};
        export const checkout = process.cwd();
        export const unsupported = () => "";
        export const alive = () => false;
        export class Desktop {
          work = "/fake";
          bundle = "/fake/Lunar.app";
          folder = "/fake/my repo";
          decoyOpened = "/fake/decoy";
          constructor({ mode }) { requireInteractive(mode); }
          async build(options) {
            assert.deepEqual(options, { doubles: true });
            console.log("fake bundle build: hardened=" + this.hardened);
          }
          buildHelper(name, args) {
            assert.equal(name, "seed build");
            assert.deepEqual(args, ["-o", "/fake/seed", "./qa/smoke/seed"]);
            console.log("fake seed build");
          }
          async launch() {
            console.log("fake launch");
            return {
              wait: async (name) => {
                if (name === "the seeded board") throw new Error("injected setup failure");
              },
              evaluate: async () => {},
              request: async (method, path, { body }) => {
                assert.equal(method, "POST");
                console.log("fake seed " + path + " " + JSON.stringify(body));
                return { status: 201, body: { slug: body.name?.toLowerCase(), id: "fixture-card" } };
              },
            };
          }
          sanitized(message) { return message; }
          diagnose() { return "fake diagnosis"; }
          close() { console.log("fake cleanup"); }
          processes() { return []; }
          leftovers() { return { files: [], kept: 0 }; }
        }
      \`,
    };
    return nextLoad(url, context);
  },
});
`;
const hook = "data:text/javascript," + encodeURIComponent(preload);
const run = (...args) => spawnSync(process.execPath, ["--import", hook, "qa/desktop/parity.mjs", ...args], {
  cwd: root, encoding: "utf8", timeout: 10000,
});

test("parity refuses both variants before fixture setup by default", () => {
  for (const args of [[], ["--hardened"]]) {
    const result = run(...args);
    assert.equal(result.status, 2, result.error ?? result.stderr);
    assert.match(result.stderr, /explicit operator opt-in/);
    assert.equal(result.stdout, "");
  }
});

test("parity routes normal and hardened setup and cleans up on error", () => {
  for (const hardened of [false, true]) {
    const result = run("--interactive", ...(hardened ? ["--hardened"] : []));
    assert.equal(result.status, 1, result.error ?? result.stderr);
    const lines = result.stdout.split("\n");
    assert.deepEqual(lines.filter((line) => line.startsWith("fake ")), [
      "fake bundle build: hardened=" + hardened,
      ...(hardened ? ["fake signature inspection"] : []),
      "fake seed build",
      "fake launch",
      'fake seed /api/projects {"name":"Alpha"}',
      'fake seed /api/projects {"name":"Beta"}',
      'fake seed /api/cards {"project":"alpha","prompt":"See [the notes](/fake/my%20repo/notes.md) and [the site](https://example.invalid/docs)."}',
      'fake seed /api/cards {"project":"alpha","prompt":"A card that asks"}',
      'fake seed /api/cards {"project":"alpha","prompt":"A card that works"}',
      "fake diagnosis",
      "fake cleanup",
    ]);
    assert.match(result.stdout, /FAIL the journey finishes.*injected setup failure/);
  }
});
