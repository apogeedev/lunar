import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
  chmodSync, copyFileSync, existsSync, lstatSync, mkdirSync, mkdtempSync,
  readFileSync, readdirSync, realpathSync, rmSync, writeFileSync,
} from "node:fs";
import { basename, join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const exportDir = fileURLToPath(new URL("../../packaging/homebrew/", import.meta.url));
const files = ["Formula/lunar.rb", "LICENSE", "README.md", "lunar-install"];
const formula = "apogeedev/tap/lunar";
const tap = "apogeedev/tap";
const tapURL = "https://github.com/apogeedev/homebrew-tap";
const sourceURL = "https://github.com/apogeedev/lunar.git";
const publicPin = process.argv[2] === "--public-pin";
const ruby = readFileSync(join(exportDir, files[0]), "utf8");
const publicRevision = ruby.match(/^      revision: "([a-f0-9]{40})"$/m)[1];
const publicVersion = ruby.match(/^  version "(\d+\.\d+\.\d+)"$/m)[1];
const revision = publicPin ? publicRevision : "aa14ad7c8c60d200dbc77c9b843f83c31bae11eb";
const version = publicPin ? publicVersion : "2.2.2";
const upgradeVersion = version.replace(/\d+$/, patch => String(Number(patch) + 1));
const brewTag = "7.0.23";
const bundleID = "io.github.apogeedev.lunar";
const systemPath = "/usr/bin:/bin:/usr/sbin:/sbin";

assert.equal(process.argv.length, publicPin ? 3 : 2, "Usage: node qa/homebrew/check.mjs [--public-pin]");
assert.equal(process.platform, "darwin", "Apple silicon macOS is required");
assert.equal(process.arch, "arm64", "Run native arm64 Node");
assert.notEqual(process.getuid(), 0, "Run as a regular user");
assert.ok(!existsSync("/etc/homebrew/brew.env"), "Use a host without system-wide brew.env overrides");

// Homebrew's macOS build sandbox grants writes to system temporary directories.
// Keep its executable outside those directories so the sandbox protects it.
const root = realpathSync(mkdtempSync(fileURLToPath(new URL("../../.lunar-brew-", import.meta.url))));
const prefix = join(root, "brew");
const home = join(root, "home");
const temp = join(root, "tmp");
const env = {
  HOME: home,
  CFFIXED_USER_HOME: home,
  PATH: join(prefix, "bin") + ":" + systemPath,
  LC_ALL: "C",
  TMPDIR: temp,
  XDG_CONFIG_HOME: join(root, "config"),
  XDG_CACHE_HOME: join(root, "xdg-cache"),
  XDG_DATA_HOME: join(root, "xdg-data"),
  GIT_CEILING_DIRECTORIES: root,
  GIT_CONFIG_GLOBAL: join(home, ".gitconfig"),
  GIT_CONFIG_NOSYSTEM: "1",
  GIT_TERMINAL_PROMPT: "0",
  HOMEBREW_CACHE: join(root, "cache"),
  HOMEBREW_LOGS: join(root, "logs"),
  HOMEBREW_TEMP: temp,
  HOMEBREW_NO_ANALYTICS: "1",
  HOMEBREW_NO_AUTO_UPDATE: "1",
  HOMEBREW_NO_AUTOREMOVE: "1",
  HOMEBREW_NO_ASK: "1",
  NONINTERACTIVE: "1",
  CI: "1",
  GOENV: "off",
  GOWORK: "off",
  GOTOOLCHAIN: "local",
  GOPATH: join(root, "go"),
  GOCACHE: join(root, "go-cache"),
};

function command(file, args, { capture = false, code = 0 } = {}) {
  console.log("$", basename(file), ...args.map(arg => /\s/.test(arg) ? JSON.stringify(arg) : arg));
  const result = spawnSync(file, args, {
    cwd: root, env, encoding: "utf8",
    stdio: ["ignore", capture ? "pipe" : "inherit", capture ? "pipe" : "inherit"],
    timeout: 20 * 60 * 1000,
  });
  assert.ifError(result.error);
  if (capture && (result.status !== code || result.stderr)) process.stderr.write(result.stderr);
  if (capture && result.status !== code) process.stdout.write(result.stdout);
  assert.equal(result.signal, null, basename(file));
  assert.equal(result.status, code, basename(file) + " " + args[0]);
  return result;
}

const output = (file, ...args) => command(file, args, { capture: true }).stdout.trim();
const git = (...args) => command("/usr/bin/git", args);
const gitOutput = (...args) => output("/usr/bin/git", ...args);
const brewPath = join(prefix, "bin", "brew");
const brew = (...args) => command(brewPath, args);
const brewOutput = (...args) => output(brewPath, ...args);
const hash = file => createHash("sha256").update(readFileSync(file)).digest("hex");
const appAt = parent => join(parent, "Lunar.app");
const plist = app => join(app, "Contents", "Info.plist");
const binary = app => join(app, "Contents", "MacOS", "Lunar");
const resources = app => join(app, "Contents", "Resources");
const plistValue = (app, key) => output("/usr/bin/plutil", "-extract", key, "raw", plist(app));
const inode = path => lstatSync(path).ino;
const helper = join(prefix, "bin", "lunar-install");

function verifyExport(repo, expected = exportDir) {
  assert.deepEqual(gitOutput("-C", repo, "ls-files").split("\n"), files);
  for (const file of files) {
    assert.equal(hash(join(repo, file)), hash(join(expected, file)), file);
    const mode = file === "lunar-install" ? "100755" : "100644";
    assert.ok(gitOutput("-C", repo, "ls-files", "--stage", "--", file).startsWith(mode + " "), file);
  }
  assert.equal(gitOutput("-C", repo, "status", "--porcelain"), "");
}

function signature(app) {
  command("/usr/bin/codesign", ["--verify", "--deep", "--strict", app]);
  const { stderr } = command("/usr/bin/codesign", ["-d", "--verbose=4", app], { capture: true });
  assert.match(stderr, /^Identifier=io\.github\.apogeedev\.lunar$/m);
  assert.match(stderr, /^Signature=adhoc$/m);
  const digest = stderr.match(/^CDHash=([a-f0-9]+)$/m)?.[1];
  assert.ok(digest, "expected a code directory hash");
  return digest;
}

function quarantine(app) {
  const attrs = output("/usr/bin/xattr", "-r", app);
  const count = attrs.split("\n").filter(line => /(^|: )com\.apple\.quarantine$/.test(line)).length;
  console.log(`Quarantine attribute on ${count} bundle entries under ${app}`);
}

function verifyKeg(version, revision, url) {
  const { formulae: [info] } = JSON.parse(brewOutput("info", "--json=v2", formula));
  assert.equal(info.full_name, formula);
  assert.equal(info.tap, tap);
  assert.equal(info.versions.stable, version);
  assert.equal(info.urls.stable.url, url);
  assert.ok(info.installed.some(entry => entry.version === version));
  const keg = realpathSync(brewOutput("--prefix", formula));
  assert.equal(keg, join(prefix, "Cellar", "lunar", version));
  assert.ok(lstatSync(helper).isSymbolicLink());
  assert.equal(realpathSync(helper), join(keg, "bin", "lunar-install"));
  assert.equal(hash(helper), hash(join(exportDir, "lunar-install")));
  brew("test", formula);

  const app = appAt(join(keg, "libexec"));
  assert.equal(plistValue(app, "CFBundleIdentifier"), bundleID);
  assert.equal(plistValue(app, "CFBundleShortVersionString"), version);
  assert.equal(plistValue(app, "LSMinimumSystemVersion"), "13.0");
  assert.equal(output("/usr/bin/lipo", "-archs", binary(app)), "arm64");
  const deployment = output("/usr/bin/vtool", "-show-build", binary(app));
  assert.match(deployment, /^\s*minos 13\.0$/m);
  console.log(deployment);
  const build = output("go", "version", "-m", binary(app));
  const settings = build.split("\n").map(line => line.trim());
  for (const setting of [
    "-tags=desktop,production", "GOOS=darwin", "GOARCH=arm64",
    "vcs=git", `vcs.revision=${revision}`, "vcs.modified=false",
  ]) {
    assert.ok(settings.includes("build\t" + setting), setting);
    console.log(setting);
  }
  assert.match(readFileSync(join(resources(app), "LICENSE"), "utf8"), /MIT License/);
  assert.match(readFileSync(join(resources(app), "ThirdPartyNotices.txt"), "utf8"), /Lunar includes/);
  return app;
}

function verifyRelays(app, source) {
  const relays = join(resources(app), "relay");
  command(join(source, "tools", "relay.sh"), ["--verify", relays]);
  const manifest = JSON.parse(readFileSync(join(relays, "manifest.json"), "utf8"));
  assert.deepEqual(manifest.artifacts.map(({ target }) => target).sort(), ["linux/amd64", "linux/arm64"]);
  assert.ok(lstatSync(join(relays, "ThirdPartyNotices.txt")).size > 0);
  console.log("Verified relay manifest:", JSON.stringify(manifest));
}

function installInto(destination, { code = 0, message = /Installed Lunar at / } = {}) {
  const result = command(helper, ["--destination-dir", destination], { code, capture: true });
  if (result.stdout) process.stdout.write(result.stdout);
  assert.match(result.stdout + result.stderr, message);
  assert.match(result.stderr, /fyi\.lunar\.Lunar/);
  assert.match(result.stderr, /Homebrew zap targets ~\/Library\/Application Support\/Lunar/);
  assert.deepEqual(readdirSync(destination), ["Lunar.app"], "no staging directory remains");
}

function verifyCopy(app, from, version) {
  assert.equal(plistValue(app, "CFBundleShortVersionString"), version);
  assert.equal(signature(app), signature(from), "copied code signature");
  assert.equal(hash(binary(app)), hash(binary(from)), "copied executable bytes");
  verifyReceipt(app, version);
}

function verifyReceipt(app, version) {
  const directory = join(home, ".lunar-homebrew");
  const key = createHash("sha256").update(app).digest("hex");
  const path = join(directory, key + ".json");
  assert.equal(lstatSync(directory).mode & 0o777, 0o700);
  assert.ok(lstatSync(path).isFile(), "install receipt");
  assert.equal(lstatSync(path).mode & 0o777, 0o600);
  assert.deepEqual(JSON.parse(readFileSync(path, "utf8")), {
    schema: 1,
    formula,
    prefix,
    target: app,
    build: { version, sha256: hash(binary(app)) },
    inode: inode(app),
  });
  console.log("Verified install receipt for", version);
}

function updateTap(remote, installedTap) {
  git("-C", installedTap, "fetch", remote, "main");
  git("-C", installedTap, "switch", "--detach", "FETCH_HEAD");
  assert.equal(gitOutput("-C", installedTap, "status", "--porcelain"), "");
}

function check() {
  const stagedTap = join(root, "tap");
  const source = join(root, "source");
  const fixtureSource = join(root, "upgrade.git");
  const destination = join(root, "Test Applications");
  const foreignDestination = join(root, "Foreign Applications");
  const target = appAt(destination);
  const foreign = appAt(foreignDestination);
  const profile = join(home, "Library", "Application Support", "Lunar");
  const sentinel = join(profile, "qa-sentinel");
  const sentinelContents = "Disposable Lunar data\n";
  for (const dir of [profile, temp, stagedTap, source, destination, foreignDestination]) {
    mkdirSync(dir, { recursive: true });
  }
  writeFileSync(sentinel, sentinelContents);
  const sentinelInode = inode(sentinel);

  command("/usr/bin/sw_vers", []);
  command("/usr/bin/uname", ["-m"]);
  command("/usr/bin/xcrun", ["--sdk", "macosx", "--show-sdk-version"]);
  command("/usr/sbin/pkgutil", ["--pkg-info=com.apple.pkg.CLTools_Executables"]);
  command("/usr/sbin/spctl", ["--status"]);
  for (const [key, value] of [
    ["credential.helper", ""], ["user.name", "Lunar QA"], ["user.email", "qa@example.invalid"],
  ]) git("config", "--global", key, value);
  const stagedURL = pathToFileURL(stagedTap).href;
  if (!publicPin) git("config", "--global", `url.${stagedURL}.insteadOf`, tapURL);

  mkdirSync(join(stagedTap, "Formula"));
  git("-C", stagedTap, "init", "-b", "main");
  for (const file of files) {
    const original = join(exportDir, file);
    const exported = join(stagedTap, file);
    const mode = file === "lunar-install" ? 0o755 : 0o644;
    const info = lstatSync(original);
    assert.ok(info.isFile(), file);
    assert.equal(Boolean(info.mode & 0o100), file === "lunar-install", file);
    copyFileSync(original, exported);
    chmodSync(exported, mode);
    console.log(`${hash(exported)}  ${file}`);
  }
  git("-C", stagedTap, "add", "--", ...files);
  git("-C", stagedTap, "commit", "-m", "Stage exact Lunar tap export");
  verifyExport(stagedTap);

  git("-C", source, "init", "-b", "main");
  const checkout = fileURLToPath(new URL("../../", import.meta.url));
  git("-C", source, "fetch", "--depth=1", publicPin ? sourceURL : checkout, revision);
  git("-C", source, "checkout", "-B", "main", "FETCH_HEAD");
  assert.equal(gitOutput("-C", source, "rev-parse", "HEAD"), revision);
  const versionFile = join("cmd", "lunar", "version.go");
  const originalVersion = `var Version = "${version}"`;
  assert.ok(readFileSync(join(source, versionFile), "utf8").split("\n").includes(originalVersion));

  const stagedFormula = join(stagedTap, files[0]);
  const initialURL = publicPin ? sourceURL : pathToFileURL(source).href;
  function stage(url, sha, release) {
    console.log("Staging", release, sha);
    writeFileSync(stagedFormula, ruby
      .replace(`url "${sourceURL}",`, `url "${url}",\n      using: :git,`)
      .replace(publicRevision, sha)
      .replace(`version "${publicVersion}"`, `version "${release}"`));
    git("-C", stagedTap, "add", files[0]);
    git("-C", stagedTap, "commit", "-m", "Stage disposable Lunar " + release);
  }
  if (!publicPin) stage(initialURL, revision, version);

  git("clone", "--depth=1", "--branch", brewTag, "https://github.com/Homebrew/brew.git", prefix);
  console.log("Homebrew revision:", gitOutput("-C", prefix, "rev-parse", "HEAD"));
  brew("--version");
  assert.equal(brewOutput("--prefix"), prefix);
  assert.equal(brewOutput("tap"), "");
  brew("trust", "--formula", formula);

  console.log(publicPin ? "=== Public pin install ===" : "=== Local candidate install ===", version, revision);
  brew("install", formula);
  const installedTap = brewOutput("--repository", tap);
  assert.equal(installedTap, join(prefix, "Library", "Taps", "apogeedev", "homebrew-tap"));
  verifyExport(installedTap, stagedTap);
  const initialTapRevision = gitOutput("-C", installedTap, "rev-parse", "HEAD");
  if (publicPin) {
    assert.equal(gitOutput("-C", installedTap, "branch", "--show-current"), "main");
    assert.equal(gitOutput("-C", installedTap, "remote", "get-url", "origin").replace(/\.git$/, ""), tapURL);
    console.log("Verified anonymous public tap main:", initialTapRevision);
    brew("style", formula);
    brew("audit", "--strict", "--online", formula);
  }
  const initial = verifyKeg(version, revision, initialURL);
  command("go", ["version"]);
  installInto(destination);
  verifyCopy(target, initial, version);
  verifyRelays(target, source);
  quarantine(initial);
  quarantine(target);
  const oldSignature = signature(target);
  const oldInode = inode(target);
  const oldBinary = hash(binary(target));
  installInto(destination, { message: /Lunar is already installed at / });
  assert.equal(inode(target), oldInode);
  assert.equal(signature(target), oldSignature);
  assert.equal(hash(binary(target)), oldBinary);
  verifyReceipt(target, version);

  command("/usr/bin/ditto", [initial, foreign]);
  const foreignID = "fyi.lunar.Lunar";
  command("/usr/bin/plutil", ["-replace", "CFBundleIdentifier", "-string", foreignID, plist(foreign)]);
  command("/usr/bin/codesign", ["--force", "--sign", "-", "--identifier", foreignID, foreign]);
  const foreignInode = inode(foreign);
  const foreignPlist = hash(plist(foreign));
  installInto(foreignDestination, { code: 1, message: /is the Lunar display utility/ });
  assert.equal(inode(foreign), foreignInode);
  assert.equal(hash(plist(foreign)), foreignPlist);
  command("/usr/bin/codesign", ["--verify", "--deep", "--strict", foreign]);

  console.log("=== Local version advance ===");
  // A second source tree keeps the public checkout available for reinstall verification.
  git("clone", "--branch", "main", pathToFileURL(source).href, fixtureSource);
  const fixtureVersionFile = join(fixtureSource, versionFile);
  const fixtureVersion = readFileSync(fixtureVersionFile, "utf8");
  writeFileSync(fixtureVersionFile, fixtureVersion.replace(originalVersion, `var Version = "${upgradeVersion}"`));
  git("-C", fixtureSource, "add", versionFile);
  git("-C", fixtureSource, "commit", "-m", "Advance Lunar version for disposable QA upgrade");
  const upgradeRevision = gitOutput("-C", fixtureSource, "rev-parse", "HEAD");

  const fixtureURL = pathToFileURL(fixtureSource).href;
  stage(fixtureURL, upgradeRevision, upgradeVersion);
  updateTap(stagedURL, installedTap);
  verifyExport(installedTap, stagedTap);
  brew("upgrade", formula);
  const upgraded = verifyKeg(upgradeVersion, upgradeRevision, fixtureURL);
  verifyRelays(upgraded, fixtureSource);
  assert.equal(inode(target), oldInode);
  assert.equal(signature(target), oldSignature);

  command("/usr/bin/chflags", ["uchg", target]);
  try {
    installInto(destination, { code: 1, message: /Cannot place Lunar at / });
    assert.equal(inode(target), oldInode);
    assert.equal(signature(target), oldSignature);
    assert.equal(hash(binary(target)), oldBinary);
    verifyReceipt(target, version);
  } finally {
    command("/usr/bin/chflags", ["nouchg", target]);
  }

  installInto(destination);
  assert.notEqual(inode(target), oldInode);
  assert.notEqual(hash(binary(target)), oldBinary);
  verifyCopy(target, upgraded, upgradeVersion);
  verifyRelays(target, fixtureSource);
  quarantine(upgraded);
  quarantine(target);
  const upgradedSignature = signature(target);
  const upgradedInode = inode(target);

  console.log("=== Uninstall and reinstall ===");
  brew("uninstall", formula);
  assert.ok(!existsSync(join(prefix, "Cellar", "lunar")), "Lunar kegs removed");
  assert.ok(!readdirSync(join(prefix, "bin")).includes("lunar-install"), "helper link removed");
  assert.equal(inode(target), upgradedInode);
  assert.equal(signature(target), upgradedSignature);
  verifyRelays(target, fixtureSource);
  assert.equal(inode(sentinel), sentinelInode);
  assert.equal(readFileSync(sentinel, "utf8"), sentinelContents);
  assert.deepEqual(readdirSync(profile), ["qa-sentinel"]);

  rmSync(target, { recursive: true });
  assert.deepEqual(readdirSync(destination), []);
  if (publicPin) {
    updateTap("origin", installedTap);
    assert.equal(gitOutput("-C", installedTap, "rev-parse", "HEAD"), initialTapRevision);
  } else {
    git("-C", stagedTap, "revert", "--no-edit", "HEAD");
    updateTap(stagedURL, installedTap);
  }
  verifyExport(installedTap, publicPin ? exportDir : stagedTap);
  brew("install", formula);
  installInto(destination);
  const reinstalled = verifyKeg(version, revision, initialURL);
  verifyCopy(target, reinstalled, version);
  verifyRelays(target, source);
  brew("uninstall", formula);
  brew("untap", tap);
  assert.ok(!existsSync(installedTap), "disposable tap removed");
  assert.equal(inode(sentinel), sentinelInode);
  assert.equal(readFileSync(sentinel, "utf8"), sentinelContents);
  assert.deepEqual(readdirSync(profile), ["qa-sentinel"]);
}

try {
  check();
} finally {
  try {
    // The relay verifier downloads Go modules with read-only directories.
    if (existsSync(join(env.GOPATH, "pkg", "mod"))) {
      command(join(prefix, "bin", "go"), ["clean", "-modcache"]);
    }
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
  assert.ok(!existsSync(root));
  console.log("Removed disposable prefix, taps, cache, destinations and synthetic data.");
}
console.log("PASS: unattended Homebrew install, upgrade, uninstall and reinstall.");
