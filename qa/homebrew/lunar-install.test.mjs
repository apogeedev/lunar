import assert from "node:assert/strict";
import { execFileSync, spawn, spawnSync } from "node:child_process";
import { once } from "node:events";
import {
  copyFileSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readFileSync,
  readdirSync, realpathSync, rmSync, symlinkSync, writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const helper = fileURLToPath(new URL("../../packaging/homebrew/lunar-install", import.meta.url));
const lunarID = "io.github.apogeedev.lunar";
const foreignID = "fyi.lunar.Lunar";
const mac = { skip: process.platform !== "darwin" || process.arch !== "arm64" };

function command(file, args) {
  return execFileSync(file, args, { encoding: "utf8", timeout: 30000 });
}

function fixture(t) {
  const root = realpathSync(mkdtempSync(join(tmpdir(), "lunar install ")));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const keg = join(root, "Cellar with spaces", "lunar", "2.2.1");
  const kegBin = join(keg, "bin");
  const linkedBin = join(root, "Homebrew prefix", "bin");
  const opt = join(root, "Homebrew prefix", "opt");
  const destination = join(root, "Test Applications");
  const source = join(keg, "libexec", "Lunar.app");
  const target = join(destination, "Lunar.app");
  for (const dir of [kegBin, linkedBin, opt, destination]) mkdirSync(dir, { recursive: true });
  const installedHelper = join(kegBin, "lunar-install");
  copyFileSync(helper, installedHelper);
  symlinkSync(keg, join(opt, "lunar"));
  const link = join(linkedBin, "lunar-install");
  symlinkSync("../opt/lunar/bin/lunar-install", link);
  const c = join(root, "main.c");
  const binary = join(root, "binary");
  // This stand-in never opens a window or touches a profile.
  writeFileSync(c, '#include <stdio.h>\n#include <unistd.h>\nint main(void) { puts("ready"); fflush(stdout); pause(); }\n');
  command("/usr/bin/clang", ["-arch", "arm64", c, "-o", binary]);

  function build(app, { id = lunarID, version = "1.0.0", resource = "obsolete" } = {}) {
    rmSync(app, { recursive: true, force: true });
    const contents = join(app, "Contents");
    const macOS = join(contents, "MacOS");
    const resources = join(contents, "Resources");
    mkdirSync(macOS, { recursive: true });
    mkdirSync(resources);
    copyFileSync(binary, join(macOS, "Lunar"));
    writeFileSync(join(resources, resource), version);
    writeFileSync(join(contents, "Info.plist"), `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>${id}</string>
<key>CFBundleName</key><string>Lunar</string>
<key>CFBundleExecutable</key><string>Lunar</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleSupportedPlatforms</key><array><string>MacOSX</string></array>
<key>CFBundleShortVersionString</key><string>${version}</string>
<key>CFBundleVersion</key><string>${version}</string>
</dict></plist>
`);
    command("/usr/bin/codesign", ["--force", "--sign", "-", "--identifier", id, app]);
  }

  function install() {
    const result = spawnSync("lunar-install", ["--destination-dir", destination], {
      encoding: "utf8", timeout: 30000, cwd: root, env: { ...process.env, PATH: linkedBin + ":" + process.env.PATH },
    });
    assert.ifError(result.error);
    assert.equal(result.signal, null, result.stderr);
    assert.match(result.stderr, /fyi\.lunar\.Lunar/);
    assert.match(result.stderr, /Homebrew zap targets ~\/Library\/Application Support\/Lunar/);
    assert.deepEqual(readdirSync(destination).filter(name => name.startsWith(".lunar-install.")), []);
    return result;
  }

  function succeeds(message) {
    const result = install();
    assert.equal(result.status, 0, result.stderr);
    assert.ok(result.stdout.includes(message + target), result.stdout);
    command("/usr/bin/codesign", ["--verify", "--deep", "--strict", target]);
  }

  function refuses(message) {
    const result = install();
    assert.equal(result.status, 1, result.stderr);
    assert.match(result.stderr, message);
  }

  return { keg, source, target, build, succeeds, refuses };
}

test("linked helper installs, skips an identical copy, and replaces the whole app", mac, (t) => {
  const { keg, source, target, build, succeeds } = fixture(t);
  build(source);
  succeeds("Installed Lunar at ");
  const original = lstatSync(target).ino;
  succeeds("Lunar is already installed at ");
  assert.equal(lstatSync(target).ino, original);

  build(source, { version: "2.0.0", resource: "current" });
  succeeds("Installed Lunar at ");
  assert.notEqual(lstatSync(target).ino, original);
  const resources = join(target, "Contents", "Resources");
  assert.equal(existsSync(join(resources, "obsolete")), false);
  rmSync(keg, { recursive: true });
  assert.equal(readFileSync(join(resources, "current"), "utf8"), "2.0.0");
  command("/usr/bin/codesign", ["--verify", "--deep", "--strict", target]);
});

test("refuses foreign, symlinked, and malformed bundles", mac, (t) => {
  const { source, target, build, refuses } = fixture(t);
  build(source);
  build(target, { id: foreignID });
  const foreign = lstatSync(target).ino;
  refuses(/is the Lunar display utility/);
  assert.equal(lstatSync(target).ino, foreign);

  rmSync(target, { recursive: true });
  symlinkSync(source, target);
  refuses(/Expected a real app directory/);
  assert.ok(lstatSync(target).isSymbolicLink());

  build(target);
  const previous = lstatSync(target).ino;
  writeFileSync(join(source, "Contents", "Resources", "obsolete"), "damaged signature");
  refuses(/Cannot use the bundled source.*Invalid Lunar signature/s);
  assert.equal(lstatSync(target).ino, previous);
  command("/usr/bin/codesign", ["--verify", "--deep", "--strict", target]);

  writeFileSync(join(source, "Contents", "Info.plist"), "malformed");
  refuses(/Cannot use the bundled source/);
  assert.equal(lstatSync(target).ino, previous);
});

test("refuses to replace a running app and preserves it when the swap fails", mac, async (t) => {
  const { source, target, build, refuses, succeeds } = fixture(t);
  build(source, { version: "2.0.0" });
  build(target);
  const previous = lstatSync(target).ino;
  const running = spawn(join(target, "Contents", "MacOS", "Lunar"));
  const exited = once(running, "exit");
  try {
    const [ready] = await once(running.stdout, "data");
    assert.equal(String(ready).trim(), "ready");
    refuses(/Quit Lunar and rerun lunar-install/);
    assert.equal(lstatSync(target).ino, previous);
  } finally {
    running.kill();
    await exited;
  }

  command("/usr/bin/chflags", ["uchg", target]);
  try {
    refuses(/Cannot place Lunar at/);
    assert.equal(lstatSync(target).ino, previous);
    assert.equal(readFileSync(join(target, "Contents", "Resources", "obsolete"), "utf8"), "1.0.0");
    command("/usr/bin/codesign", ["--verify", "--deep", "--strict", target]);
  } finally {
    command("/usr/bin/chflags", ["nouchg", target]);
  }
  succeeds("Installed Lunar at ");
});
