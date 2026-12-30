import { createHash } from "node:crypto";
import assert from "node:assert/strict";
import { execFileSync, spawn, spawnSync } from "node:child_process";
import { once } from "node:events";
import {
  chmodSync, copyFileSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readFileSync,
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
  const home = join(root, "home");
  const env = { ...process.env, HOME: home, CFFIXED_USER_HOME: home };
  const prefix = join(root, "Homebrew prefix");
  const keg = join(prefix, "Cellar", "lunar", "1.0.0");
  const kegBin = join(keg, "bin");
  const linkedBin = join(root, "Homebrew prefix", "bin");
  const opt = join(root, "Homebrew prefix", "opt");
  const destination = join(root, "Test Applications");
  const source = join(keg, "libexec", "Lunar.app");
  const target = join(destination, "Lunar.app");
  for (const dir of [home, kegBin, linkedBin, opt, destination]) mkdirSync(dir, { recursive: true });
  const installedHelper = join(kegBin, "lunar-install");
  const launches = join(home, "launches");
  copyFileSync(helper, installedHelper);
  // Only the upgrade helper gets shorter timeouts and a windowless launch recorder.
  const script = readFileSync(helper, "utf8")
    .replace('run("open", [target.path])', 'recordLaunch(target.path)')
    .replace("poll(&input, 1, 30000)", "poll(&input, 1, 3000)")
    .replace("0..<300 {", "0..<20 {");
  assert.ok(!script.includes('run("open"'));
  const restartScript = script + `
func recordLaunch(_ path: String) throws -> Int32 {
    let url = URL(fileURLWithPath: ProcessInfo.processInfo.environment["HOME"]! + "/launches")
    var data = (try? Data(contentsOf: url)) ?? Data()
    data.append(Data((path + "\\n").utf8))
    try data.write(to: url)
    return ProcessInfo.processInfo.environment["FAIL_OPEN"] == nil ? 0 : 1
}
`;
  const tab = join(keg, "INSTALL_RECEIPT.json");
  writeFileSync(tab, JSON.stringify({ source: { tap: "apogeedev/tap" } }));
  symlinkSync(keg, join(opt, "lunar"));
  const link = join(linkedBin, "lunar-install");
  symlinkSync("../opt/lunar/bin/lunar-install", link);
  const c = join(root, "main.c");
  const binary = join(root, "binary");
  // This stand-in never opens a window or touches a profile.
  writeFileSync(c, `
#include <stdio.h>
#include <unistd.h>
int main(int argc, char **argv) {
  if (argc == 1) { puts("ready"); fflush(stdout); pause(); return 0; }
  char pid[32], byte;
  snprintf(pid, sizeof(pid), "%d", getpid());
  int channel[2];
  if (pipe(channel)) return 2;
  if (!fork()) {
    close(channel[1]);
    dup2(channel[0], 0);
    close(channel[0]);
    execl(argv[1], argv[1], "--restart", argv[2], pid, argv[3], argv[4], NULL);
    _exit(3);
  }
  close(channel[0]);
  while (read(0, &byte, 1) == 1 && byte != 'X') {
    if (write(channel[1], &byte, 1) != 1) break;
  }
  return 0;
}
`);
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
      encoding: "utf8", timeout: 30000, cwd: root, env: { ...env, PATH: linkedBin + ":" + process.env.PATH },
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

  const base = join(home, ".lunar-homebrew", sha(target));
  const receipt = base + ".json";
  function upgrade(version = "1.10.0") {
    const next = join(prefix, "Cellar", "lunar", version + "_1");
    mkdirSync(join(next, "bin"), { recursive: true });
    writeFileSync(join(next, "bin", "lunar-install"), restartScript, { mode: 0o755 });
    copyFileSync(tab, join(next, "INSTALL_RECEIPT.json"));
    const app = join(next, "libexec", "Lunar.app");
    build(app, { version });
    rmSync(join(opt, "lunar"));
    symlinkSync(next, join(opt, "lunar"));
    return app;
  }

  function start(app, { path = target, version = "1.10.0", failOpen = false } = {}) {
    const child = spawn(binaryAt(target), [link, path, version, sha(readFileSync(binaryAt(app)))],
      { env: failOpen ? { ...env, FAIL_OPEN: "1" } : env, timeout: 20000 });
    let out = "", err = "";
    child.stderr.on("data", data => err += data);
    child.stdout.on("data", data => {
      out += data;
      if (out.includes("ERROR ") && child.exitCode === null) child.stdin.end();
    });
    const closed = once(child, "close");
    t.after(() => { child.kill(); });
    return {
      crash: () => child.kill("SIGKILL"),
      send: bytes => child.stdin.write(bytes),
      async ready() {
        await Promise.race([once(child.stdout, "data"), closed]);
        assert.equal(out, "READY\n", err);
      },
      async done(expected) {
        await closed;
        assert.match(out, expected, err + out);
      },
    };
  }
  const opened = () => existsSync(launches) ? readFileSync(launches, "utf8").trim().split("\n") : [];
  return { keg, source, target, build, succeeds, refuses, receipt, prefix, upgrade, start, opened, base };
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

const sha = value => createHash("sha256").update(value).digest("hex");
const binaryAt = app => join(app, "Contents", "MacOS", "Lunar");
const readReceipt = f => JSON.parse(readFileSync(f.receipt));

function installed(t) {
  const f = fixture(t);
  f.build(f.source, { version: "1.9.0" });
  f.succeeds("Installed Lunar at ");
  return f;
}

test("private provenance survives a keg change and approval still waits for exit", mac, async t => {
  const f = installed(t);
  const original = lstatSync(f.target).ino;
  assert.equal(lstatSync(f.receipt).mode & 0o777, 0o600);
  assert.deepEqual(readReceipt(f), {
    schema: 1, formula: "apogeedev/tap/lunar", prefix: f.prefix, target: f.target, inode: original,
    build: { version: "1.9.0", sha256: sha(readFileSync(binaryAt(f.target))) },
  });
  const next = f.upgrade();
  rmSync(f.keg, { recursive: true });
  const parent = f.start(next);
  await parent.ready();
  parent.send("A");
  await new Promise(resolve => setTimeout(resolve, 200));
  assert.equal(lstatSync(f.target).ino, original);
  assert.deepEqual(f.opened(), []);
  parent.send("X");
  await parent.done(/^READY\nINSTALLED\n$/);
  assert.notEqual(lstatSync(f.target).ino, original);
  assert.equal(readReceipt(f).build.version, "1.10.0");
  assert.deepEqual(f.opened(), [f.target]);
});

test("rejects mismatched parent path, tampered receipt, unsafe modes and stale builds", mac, async t => {
  const f = installed(t);
  const original = readFileSync(f.receipt);
  const next = f.upgrade();
  await f.start(next, { path: f.source }).done(/^ERROR parent/);
  await f.start(next, { version: "9.0.0" }).done(/^ERROR candidate/);
  writeFileSync(f.receipt, JSON.stringify({ ...readReceipt(f), prefix: "/bin", command: "false" }));
  await f.start(next).done(/^ERROR receipt/);
  writeFileSync(f.receipt, original);
  chmodSync(f.receipt, 0o644);
  await f.start(next).done(/^ERROR receipt/);
  chmodSync(f.receipt, 0o600);
  chmodSync(binaryAt(next), 0o777);
  await f.start(next).done(/^ERROR permission/);
  f.build(next, { id: foreignID, version: "1.10.0" });
  await f.start(next).done(/^ERROR invalid/);
  const stale = f.upgrade("1.8.0");
  await f.start(stale, { version: "1.8.0" }).done(/^ERROR candidate/);
  f.refuses(/Refusing to downgrade/);
  assert.equal(lstatSync(f.target).ino, readReceipt(f).inode);
  assert.deepEqual(f.opened(), []);
});

test("cancel, pipe loss, hung parent and overlapping attempts cannot commit", mac, async t => {
  const f = installed(t);
  const next = f.upgrade();
  const first = f.start(next);
  await first.ready();
  await f.start(next).done(/^ERROR busy/);
  first.send("C");
  await first.done(/ERROR cancelled/);
  const crash = f.start(next);
  await crash.ready();
  crash.crash();
  await crash.done(/ERROR contact/);
  const hung = f.start(next);
  await hung.ready();
  hung.send("A");
  await hung.done(/ERROR timeout/);
  assert.equal(lstatSync(f.target).ino, readReceipt(f).inode);
  assert.deepEqual(f.opened(), []);
});

for (const failure of ["replace", "changed keg", "receipt", "launch"]) {
  test(`restart recovery after quit during ${failure}`, mac, async t => {
    const f = installed(t);
    const original = readReceipt(f).inode;
    const next = f.upgrade();
    const parent = f.start(next, { failOpen: failure === "launch" });
    await parent.ready();
    if (failure === "changed keg") f.upgrade("1.11.0");
    if (failure === "receipt") rmSync(f.receipt);
    if (failure === "replace") command("/usr/bin/chflags", ["uchg", f.target]);
    try {
      parent.send("AX");
      await parent.done(failure === "changed keg" ? /ERROR homebrew/ : new RegExp("ERROR " + failure));
      assert.deepEqual(f.opened(), [f.target]);
      assert.ok(existsSync(f.base + ".error"));
      if (failure === "launch") {
        assert.notEqual(lstatSync(f.target).ino, original);
        assert.equal(readReceipt(f).build.version, "1.10.0");
      } else {
        assert.equal(lstatSync(f.target).ino, original);
        assert.equal(readFileSync(join(f.target, "Contents", "Resources", "obsolete"), "utf8"), "1.9.0");
      }
    } finally {
      if (failure === "replace") command("/usr/bin/chflags", ["nouchg", f.target]);
    }
    if (failure === "replace" || failure === "launch") {
      const installed = lstatSync(f.target).ino;
      f.succeeds(failure === "launch" ? "Lunar is already installed at " : "Installed Lunar at ");
      assert.equal(lstatSync(f.target).ino === installed, failure === "launch");
      assert.equal(readReceipt(f).build.version, "1.10.0");
      assert.ok(!existsSync(f.base + ".error"));
      assert.deepEqual(f.opened(), [f.target], "manual recovery must not relaunch");
    }
  });
}

test("receipt write failure keeps the new app and repeat install repairs provenance", mac, async t => {
  const f = installed(t);
  const next = f.upgrade();
  const parent = f.start(next);
  await parent.ready();
  command("/usr/bin/chflags", ["uchg", f.receipt]);
  try {
    parent.send("AX");
    await parent.done(/ERROR receipt/);
    assert.equal(sha(readFileSync(binaryAt(f.target))), sha(readFileSync(binaryAt(next))));
    assert.deepEqual(f.opened(), [f.target]);
    assert.match(readFileSync(f.base + ".error", "utf8"), /^receipt /);
  } finally {
    command("/usr/bin/chflags", ["nouchg", f.receipt]);
  }
  f.succeeds("Lunar is already installed at ");
  assert.equal(readReceipt(f).build.version, "1.10.0");
  assert.equal(existsSync(f.base + ".error"), false);
});

test("a changed destination after readiness is neither replaced nor launched", mac, async t => {
  const f = installed(t);
  const parent = f.start(f.upgrade());
  await parent.ready();
  writeFileSync(join(f.target, "Contents", "Resources", "obsolete"), "changed");
  parent.send("AX");
  await parent.done(/ERROR invalid/);
  assert.deepEqual(f.opened(), []);
  assert.equal(lstatSync(f.target).ino, readReceipt(f).inode);
});
