// Builds, opens, drives and removes a disposable copy of the Mac app. See
// README.md. Everything a run makes is in two private temporary directories and
// carries the run's unique name, by which the cleanup knows what is its own.
import { execFile, execFileSync, spawn } from "node:child_process";
import { chmodSync, closeSync, existsSync, mkdirSync, mkdtempSync, openSync, readdirSync, readFileSync, realpathSync, renameSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { homedir, tmpdir, userInfo } from "node:os";
import { performance } from "node:perf_hooks";
import { basename, dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { processesNaming, settle, stopTmux, until } from "../smoke/harness.mjs";
import { buildMonitor, gradeHiddenExit, HiddenMonitor, spawnHidden } from "./hidden-monitor.mjs";
import { updaterOverlay } from "./updater-fixture.mjs";
import { isHidden, requireInteractive } from "./mode.mjs";

const here = dirname(fileURLToPath(import.meta.url));
export const checkout = resolve(here, "../..");
const run = promisify(execFile);
const quoted = (text) => `'${text.replaceAll("'", `'\\''`)}'`;
const lsregister = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister";

export const alive = (pid) => { try { process.kill(pid, 0); return true; } catch (error) { return error.code === "EPERM"; } };

// What keeps the checks from running here, or "".
export function unsupported() {
  const output = (file, ...args) => {
    try { return execFileSync(file, args, { encoding: "utf8", timeout: 10000, stdio: ["ignore", "pipe", "ignore"] }).trim(); } catch { return ""; }
  };
  if (process.platform !== "darwin") return `needs macOS, not ${process.platform}; make smoke checks Lunar in a browser`;
  if (output("/usr/sbin/sysctl", "-n", "hw.optional.arm64") !== "1") return "needs a Mac with Apple silicon, as tools/app.sh does";
  // A shell in tmux is in a session of another kind, but can open apps as well.
  if (output("/usr/bin/stat", "-f", "%u", "/dev/console") !== String(userInfo().uid)) return "needs its user to be logged in at the Mac's screen";
  for (const tool of ["go", "tmux", "git"]) if (!output("/usr/bin/which", tool)) return `needs ${tool} on PATH`;
  if (!output("/usr/bin/xcrun", "--find", "clang")) return "needs the Xcode command line tools: xcode-select --install";
  return "";
}

// The TCP sockets on which the processes `pids` listen.
export function listeners(pids) {
  try {
    return execFileSync("/usr/sbin/lsof", ["-nP", "-a", "-p", pids.join(","), "-iTCP", "-sTCP:LISTEN", "-Fn"], { encoding: "utf8", timeout: 20000, stdio: ["ignore", "pipe", "ignore"] })
      .split("\n").filter((line) => line.startsWith("n")).map((line) => line.slice(1));
  } catch (error) {
    if (error.status === 1 && !error.stdout) return []; // lsof's answer for none
    throw error;
  }
}

// The files that process `pid` has open.
export const openFiles = (pid) => execFileSync("/usr/sbin/lsof", ["-nP", "-p", String(pid), "-Fn"], { encoding: "utf8", timeout: 20000, maxBuffer: 16 << 20, stdio: ["ignore", "pipe", "ignore"] })
  .split("\n").filter((line) => line.startsWith("n/")).map((line) => line.slice(1));

// What macOS keeps for the bundle identifier `id`, which is the run's alone, in
// the user's Library and, for WebKit's processes, in the user's cache and
// temporary directories.
export function traces(id) {
  const library = join(userInfo().homedir, "Library");
  const places = ["Application Support", "Caches", "Containers", "HTTPStorages", "Preferences", "Saved Application State", "WebKit"].map((name) => join(library, name));
  for (const name of ["DARWIN_USER_CACHE_DIR", "DARWIN_USER_TEMP_DIR"]) places.push(execFileSync("/usr/bin/getconf", [name], { encoding: "utf8" }).trim());
  return places.flatMap((place) => {
    try { return readdirSync(place).filter((entry) => entry === id || entry.startsWith(`${id}.`) || entry.endsWith(`+${id}`)).map((entry) => join(place, entry)); } catch { return []; }
  });
}

// Whether `path` is one of the directories that macOS makes for each WebKit
// process of an app and lets nobody remove: System Integrity Protection guards
// them until macOS clears its temporary files. They can only be emptied.
const protectedByMacOS = (path) => /^com\.apple\.WebKit\.\w+\+/.test(basename(path))
  && execFileSync("/usr/bin/stat", ["-f", "%Sf", path], { encoding: "utf8" }).includes("sunlnk");

const hidden = Symbol("focused hidden fixture probe");
const hiddenOps = new Set(["window", "quit", "probe", "panels", "environment"]);

export class Desktop {
  static forHiddenProbe() { return new Desktop({ mode: hidden }); }

  #activities = [];
  #observedExits = 0;
  #monitor;
  #updaterVersion;

  async buildUpdater() {
    if (this.#mode !== hidden || this.#hiddenBuild || this.#monitor) throw new Error("expected a fresh hidden fixture");
    this.bundle = join(this.work, "Lunar.app");
    this.binary = join(this.bundle, "Contents/MacOS/Lunar");
    for (const version of ["2.2.2", "2.2.3"]) {
      this.#updaterVersion = version;
      await this.build();
      for (const [key, value] of Object.entries({ CFBundleName: "Lunar", CFBundleVersion: version, CFBundleShortVersionString: version })) {
        execFileSync("/usr/bin/plutil", ["-replace", key, "-string", value, join(this.bundle, "Contents/Info.plist")], { timeout: 5000 });
      }
      execFileSync("/usr/bin/codesign", ["--force", "--sign", "-", this.bundle], { timeout: 30000 });
      renameSync(this.bundle, join(this.work, "brew/Cellar/lunar", version, "libexec/Lunar.app"));
    }
  }

  #hiddenAttempt;
  #hiddenBuild = false;
  #launchCount = 0;
  #mode;
  #closed = false;
  #build = null;
  #buildDone;
  #monitorBuild;
  #server = null;
  #waiting = null; // takes the next app to connect
  #app = null;
  #apps = new Set();
  #cli = null;
  #externalRoots = new Set();

  constructor({ mode, temporaryDirectory = tmpdir() } = {}) {
    this.#mode = isHidden(mode) ? hidden : mode;
    // The space is deliberate: users have them in paths.
    this.work = realpathSync(mkdtempSync(join(temporaryDirectory, "lunar desktop-")));
    this.name = basename(this.work);
    // Short, as the path of a socket is limited, and without spaces.
    this.link = realpathSync(mkdtempSync("/tmp/lunar-desktop-"));
    this.data = join(this.work, "data");
    // The app keeps its board catalog beside the root, never inside it; both are
    // under this.work, which the cleanup removes whole.
    this.catalog = `${this.data}.catalog`;
    this.home = join(this.work, "home");
    this.folder = join(this.work, "my repo");
    this.bundle = join(this.work, "Lunar QA.app");
    this.binary = join(this.bundle, "Contents", "MacOS", "Lunar");
    this.suffix = `qa-${basename(this.link).slice("lunar-desktop-".length).toLowerCase()}-${process.pid}`;
    this.id = `io.github.apogeedev.lunar.fixture.${this.suffix}`;
    for (const dir of [this.data, this.home, this.folder]) mkdirSync(dir, { mode: 0o700 });
    this.#fakeTools();
  }

  // Stand-ins for the agent CLIs, all signed in, and for osascript. The
  // app searches this directory first, so it finds none that are installed.
  #fakeTools() {
    const bin = this.tools = join(this.work, "bin");
    const state = join(this.work, "cli");
    for (const dir of [bin, state]) mkdirSync(dir);
    const script = (name, body) => {
      writeFileSync(join(bin, name), `#!/bin/sh\n${body}\n`);
      chmodSync(join(bin, name), 0o755);
    };
    for (const runtime of ["claude", "codex", "opencode"]) {
      writeFileSync(join(state, `${runtime}.signed`), "");
      script(runtime, `exec ${[process.execPath, join(here, "../smoke/fixture-cli.mjs"), state, runtime].map(quoted).join(" ")} "$@"`);
    }
    script("osascript", `echo ${quoted(`${this.folder}/`)}`);
    // Web and mail addresses, sign-in pages included, go to the system's open,
    // whose double (system-open) only writes down its arguments, one JSON array a
    // line. The `open` on the search path is a decoy with a record of its own,
    // which must stay empty.
    const recorder = (file) => `exec ${[process.execPath, "-e", 'require("fs").appendFileSync(process.argv[1], JSON.stringify(process.argv.slice(2)) + "\\n")', file].map(quoted).join(" ")} "$@"`;
    this.opened = join(this.work, "opened.jsonl");
    this.decoyOpened = join(this.work, "decoy-opened.jsonl");
    script("system-open", recorder(this.opened));
    script("open", recorder(this.decoyOpened));
    symlinkSync(execFileSync("/usr/bin/which", ["tmux"], { encoding: "utf8" }).trim(), join(bin, "tmux"));
  }

  #open() { if (this.#closed) throw new Error("the run is over"); }

  async #measure(name, task) {
    const start = performance.now();
    let ok = false;
    try {
      const result = await task();
      ok = true;
      return result;
    } finally {
      this.#record(name, start, ok);
    }
  }

  #record(name, start, ok) {
    this.#activities.push({ name, ms: Math.round(performance.now() - start), ok });
  }

  buildHelper(name, args, options) {
    const start = performance.now();
    let ok = false;
    try {
      const result = execFileSync("go", ["build", ...args], { cwd: checkout, ...options });
      ok = true;
      return result;
    } finally {
      this.#record(name, start, ok);
    }
  }

  // Run the actual folder-based entry point and remember its board for teardown.
  launchCLI(root) { return this.#measure("CLI build and launch", () => this.#launchCLI(root)); }

  async #launchCLI(root) {
    this.#open();
    if (this.#cli) throw new Error("stop the previous CLI first");
    if (dirname(root) !== this.work || realpathSync(root) !== root) throw new Error("expected a board directly under the private run directory");
    this.#externalRoots.add(root);
    const go = execFileSync("/usr/bin/which", ["go"], { encoding: "utf8" }).trim();
    const cache = JSON.parse(execFileSync(go, ["env", "-json", "GOCACHE", "GOMODCACHE"], { encoding: "utf8", timeout: 10000 }));
    const child = spawn(join(checkout, "tools/build.sh"), ["--launch", "-addr", "127.0.0.1:0"], {
      cwd: root, detached: true, stdio: ["ignore", "pipe", "pipe"],
      env: { ...cache, GOENV: "off", HOME: this.home, PATH: `${this.tools}:${dirname(go)}:/usr/bin:/bin`, TMPDIR: this.work },
    });
    const closed = new Promise((resolve) => child.once("close", resolve));
    const cli = { child, closed };
    this.#cli = cli;
    let output = "";
    let timer;
    try {
      const url = await new Promise((resolve, reject) => {
        timer = setTimeout(() => reject(new Error("tools/build.sh --launch timed out")), 180000);
        child.once("error", reject);
        child.once("close", (code) => reject(new Error(`tools/build.sh --launch exited ${code}: ${output}`)));
        const read = (data) => {
          output = (output + data).slice(-8000);
          const url = output.match(/Lunar Overview (http:\/\/127\.0\.0\.1:\d+)/)?.[1];
          if (url) resolve(url);
        };
        child.stdout.on("data", read);
        child.stderr.on("data", read);
      });
      return { url, pid: child.pid, stop: () => this.#stopCLI(cli) };
    } catch (error) {
      await this.#stopCLI(cli);
      throw error;
    } finally {
      clearTimeout(timer);
    }
  }

  async #stopCLI(cli = this.#cli) {
    if (!cli || this.#cli !== cli) return;
    const kill = (signal) => {
      if (!cli.child.pid) return;
      try { process.kill(-cli.child.pid, signal); } catch (error) { if (error.code !== "ESRCH") throw error; }
    };
    kill("SIGINT");
    let forced = false;
    const timer = setTimeout(() => { forced = true; kill("SIGKILL"); }, 8000);
    try { await cli.closed; } finally {
      clearTimeout(timer);
      if (this.#cli === cli) this.#cli = null;
    }
    if (forced) throw new Error("the folder-based CLI had to be killed");
  }

  // Builds the fixture app with the entry point of testdata/driver.go added. With
  // `doubles`, also with the stand-ins of doubles(), which LUNAR_QA_SYSTEM_OPEN
  // and LUNAR_QA_NOTIFY switch on.
  // With `version`, the executable reports that version instead of the
  // checkout's. `to` is where the app goes, by default this.bundle.
  build(options) { return this.#measure("bundle build and setup", () => this.#buildBundle(options)); }

  async #buildBundle({ doubles = false, version, to = this.bundle, ms = 300000 } = {}) {
    this.#open();
    const isHidden = this.#mode === hidden;
    if (isHidden) {
      if (doubles || version || to !== this.bundle || this.hardened || this.#build || this.#monitorBuild || this.#hiddenAttempt || this.#monitor) {
        throw new Error("unsupported hidden fixture build options");
      }
      this.#hiddenBuild = false;
    }
    const overlay = join(this.link, `overlay-${Date.now()}.json`);
    const replace = { [join(checkout, "cmd/lunar/qa_driver.go")]: join(here, "testdata/driver.go") };
    if (isHidden || doubles) Object.assign(replace, this.#doubles({ hidden: isHidden }));
    if (this.#updaterVersion) Object.assign(replace, updaterOverlay(this, checkout, this.#updaterVersion));
    if (version) {
      const file = join(checkout, "cmd/lunar/version.go");
      const copy = join(this.link, "version.go");
      writeFileSync(copy, readFileSync(file, "utf8").replace(/^var Version = ".*"$/m, `var Version = "${version}"`));
      replace[file] = copy;
    }
    writeFileSync(overlay, JSON.stringify({ Replace: replace }));
    const child = this.#build = spawn(join(checkout, "tools/app.sh"), ["--variant", isHidden ? "fixture-hidden" : "fixture", "--id-suffix", this.suffix, "-o", to], {
      // Its own process group, so that the compilers it starts end with it.
      detached: true, stdio: ["ignore", "pipe", "pipe"], env: { ...process.env, GOFLAGS: `${process.env.GOFLAGS ?? ""} -overlay=${overlay}`.trim() },
    });
    let output = "";
    for (const stream of [child.stdout, child.stderr]) stream.on("data", (data) => { output += data; });
    const timer = setTimeout(() => this.#stopBuild(), ms);
    let code;
    let spawnError;
    child.once("error", (error) => { spawnError = error; });
    this.#buildDone = new Promise((resolve) => child.once("close", resolve));
    try {
      code = await this.#buildDone;
    } finally {
      clearTimeout(timer);
      this.#build = null;
      this.#buildDone = null;
    }
    if (spawnError) throw spawnError;
    this.#open();
    if (code !== 0) throw new Error(`tools/app.sh failed (${code ?? `stopped, limit ${ms} ms`}):\n${output.slice(-3000)}`);
    // As docs/MACOS_RELEASE.md checks the hardened runtime: ad hoc, between
    // building and opening.
    if (this.hardened) await run("/usr/bin/codesign", ["--force", "--sign", "-", "--timestamp=none", "--options", "runtime", to], { timeout: 60000 });
    if (isHidden) {
      const plist = join(to, "Contents", "Info.plist");
      const readKey = (key) => execFileSync("/usr/bin/plutil", ["-extract", key, "raw", plist], { encoding: "utf8", timeout: 5000 }).trim();
      if (readKey("CFBundleIdentifier") !== this.id || readKey("LSUIElement") !== "true") {
        throw new Error("hidden fixture bundle identity or agent policy is missing");
      }
      this.#monitorBuild = buildMonitor(join(here, "testdata", "watch-hidden.m"), join(this.link, "watch-hidden"));
      try {
        await this.#monitorBuild;
      } finally {
        this.#monitorBuild = null;
      }
      this.#open();
      this.#hiddenBuild = true;
    }
    if (this.#server) return;
    this.#server = createServer((socket) => {
      const take = this.#waiting;
      this.#waiting = null;
      if (take) take(socket); else socket.destroy();
    });
    await new Promise((ok, fail) => { this.#server.once("error", fail); this.#server.listen(join(this.link, "driver"), ok); });
  }

  // Stand-ins for what the checks may not let the system do: the /usr/bin/open
  // of linked files, which would open them in the user's apps, and the system's
  // notification center, which would ask the user and show banners. Each is a
  // file of testdata, added beside the package's own, and one call in a copy of
  // a package file turned to it. Whether a window is in front stays the system's.
  #doubles({ hidden = false } = {}) {
    const files = {};
    const turn = (file, from, to) => {
      const source = readFileSync(join(checkout, file), "utf8");
      if (source.split(from).length !== 2) throw new Error(`${file} no longer has the line the doubles replace: ${from}`);
      const copy = join(this.link, basename(file));
      writeFileSync(copy, source.replace(from, to));
      files[join(checkout, file)] = copy;
    };
    if (hidden) {
      turn("internal/fileopen/fileopen.go", "Run: runner(systemOpen)}", 'Run: runner("/usr/bin/false")}');
      return files;
    }
    turn("internal/fileopen/fileopen.go", "Run: runner(systemOpen)}", "Run: runner(qaSystemOpen())}");
    files[join(checkout, "internal/fileopen/qa_open.go")] = join(here, "testdata/qa_open.go");
    turn("internal/desktop/notifications_darwin.go", "Notifier() notify.Notifier { return notifier{h} }", "Notifier() notify.Notifier { return qaNotifier(notifier{h}) }");
    files[join(checkout, "internal/desktop/qa_notify.go")] = join(here, "testdata/qa_notify.go");
    this.notices = join(this.work, "notices");
    mkdirSync(this.notices, { recursive: true });
    return files;
  }

  // Replaces the app, which must not be running, with a new build of it at the
  // same place, as an update does: same identifier, same data root.
  async replace(options = {}) {
    const next = join(this.work, "next");
    mkdirSync(next);
    const built = join(next, basename(this.bundle));
    await this.build({ ...options, to: built });
    await run(lsregister, ["-u", this.bundle], { timeout: 10000 }).catch(() => {});
    rmSync(this.bundle, { recursive: true });
    renameSync(built, this.bundle);
    rmSync(next, { recursive: true });
  }

  #stopBuild() {
    if (this.#build) try { process.kill(-this.#build.pid, "SIGKILL"); } catch { /* gone */ }
  }

  // The environment an app gets; `changes` adds to it, and takes away what it
  // sets to undefined.
  #environment(changes) {
    const env = {
      PATH: "/usr/bin:/bin:/usr/sbin:/sbin", HOME: this.home, TMPDIR: tmpdir(), LANG: "en_US.UTF-8", TERM: "dumb",
      LUNAR_TOOL_PATH: this.tools, LUNAR_DESKTOP_ROOT: this.data, LUNAR_QA_SOCKET: join(this.link, "driver"),
      // Only for a build with the doubles, which reads them.
      ...(this.notices ? { LUNAR_QA_SYSTEM_OPEN: join(this.tools, "system-open"), LUNAR_QA_NOTIFY: this.notices } : {}),
      ...changes,
    };
    return Object.fromEntries(Object.entries(env).filter(([, value]) => value !== undefined));
  }

  async #launchServices(args, env, ms) {
    await run("/usr/bin/open", [...args, ...Object.entries(env).flatMap(([name, value]) => ["--env", `${name}=${value}`]),
      "--stdout", this.log, "--stderr", this.log, this.bundle], { env, timeout: ms, killSignal: "SIGKILL" });
  }

  // Opens the app through LaunchServices, as Finder does but behind the other
  // windows, and waits until its driver connects. With a `sandbox` profile the
  // executable is instead run under sandbox-exec, without LaunchServices.
  launch(options) { return this.#measure("app launch", () => this.#launch(options)); }

  async #launch(options = {}) {
    if (this.#mode === hidden) {
      const { env = {}, ...other } = options;
      if (Object.keys(other).length) throw new Error("unsupported hidden launch options");
      for (const [name, value] of Object.entries(env)) {
        if ((name === "TERM" && (value === undefined || typeof value === "string")) ||
            (name === "SHELL" && value === "/bin/zsh")) continue;
        throw new Error("unsupported hidden launch environment");
      }
      return this.#launchHidden({ env });
    }
    const { env: changes = {}, sandbox, ms = 30000 } = options;
    requireInteractive(this.#mode);
    this.#open();
    this.log = join(this.work, `app-${Date.now()}.log`);
    let timer;
    const connected = new Promise((ok, fail) => {
      this.#waiting = ok;
      timer = setTimeout(() => fail(new Error(`the app did not connect within ${ms} ms`)), ms);
    });
    connected.catch(() => {}); // reported below, unless open fails first
    const env = this.#environment(changes);
    try {
      if (sandbox) {
        const out = openSync(this.log, "a");
        spawn("/usr/bin/sandbox-exec", ["-p", sandbox, this.binary], { env, stdio: ["ignore", out, out] }).on("error", () => {});
        closeSync(out);
      } else await this.#launchServices(["-n", "-g"], env, ms);
      this.#app = new App(await connected, this.#mode);
      this.#apps.add(this.#app);
      await this.#app.hello(5000);
    } finally {
      clearTimeout(timer);
      this.#waiting = null;
    }
    return this.#app;
  }

  // Deliberately fail desktopProfile without touching the user's profile.
  async probeStartupFailure() {
    if (this.#mode !== hidden) throw new Error("expected a hidden probe");
    await this.#measure("app startup failure launch", () => this.#launchHidden({ startupFailure: true }));
  }

  async #launchHidden({ startupFailure = false, env: changes = {} }) {
    this.#open();
    if (!this.#hiddenBuild || !this.#server || this.#hiddenAttempt) throw new Error("hidden fixture needs a completed build and no pending launch");
    if (!this.#monitor) {
      this.#monitor = new HiddenMonitor(join(this.link, "watch-hidden"), this.id);
    }
    await this.#monitor.ready();
    this.#open();
    if (this.#hiddenAttempt) throw new Error("hidden fixture has a pending launch");
    this.log = join(this.work, `hidden-${++this.#launchCount}.log`);
    let timer;
    const connected = new Promise((resolve, reject) => {
      this.#waiting = resolve;
      timer = setTimeout(() => reject(new Error("hidden fixture did not connect")), 10000);
    });
    connected.catch(() => {});
    const env = this.#environment(startupFailure ? { LUNAR_DESKTOP_ROOT: undefined } : changes);
    try {
      const attempt = this.#hiddenAttempt = spawnHidden(this.binary, env, this.log, this.work);
      attempt.log = this.log;
      attempt.startupFailure = startupFailure;
      if (startupFailure) {
        // The failing startup can connect the driver before validating its root.
        connected.then((socket) => socket.destroy(), () => {});
        await this.finishHidden();
        return;
      }
      const socket = await Promise.race([
        connected,
        attempt.exited.then(() => { throw new Error("hidden fixture exited during startup"); }),
      ]);
      this.#app = new App(socket, hidden);
      this.#apps.add(this.#app);
      await this.#app.hello(5000);
      if (this.#app.pid !== attempt.child.pid) throw new Error("unexpected hidden fixture driver PID");
      if (!await until(() => {
        const lines = readFileSync(attempt.log, "utf8").split("\n");
        const failure = lines.find((line) => line.startsWith("hidden fixture: "));
        if (failure) throw new Error(failure);
        return lines.includes("hidden fixture armed") && lines.includes("hidden fixture accessory policy confirmed");
      }, 5000)) {
        throw new Error("hidden fixture did not confirm its native guards and accessory policy");
      }
      return this.#app;
    } finally {
      clearTimeout(timer);
      this.#waiting = null;
    }
  }

  async finishHidden() {
    const attempt = this.#hiddenAttempt;
    if (!attempt) throw new Error("no hidden fixture launch to verify");
    attempt.grade ??= (async () => {
      const timer = setTimeout(() => attempt.child.kill("SIGKILL"), 22000);
      try {
        gradeHiddenExit(await attempt.exited, attempt.log, attempt.startupFailure);
        this.#observedExits++;
      } finally {
        clearTimeout(timer);
        this.#hiddenAttempt = null;
      }
    })();
    await attempt.grade;
  }

  // Opens the running app again, as a click on it in Finder or the Dock does:
  // LaunchServices asks it to reopen.
  async reopen() {
    requireInteractive(this.#mode);
    this.#open();
    await run("/usr/bin/open", [this.bundle], { timeout: 15000, killSignal: "SIGKILL" });
  }

  // Starts a second process of the app on the same data root, which should make
  // the first show its window and exit. Waits for it to end.
  async secondLaunch() {
    requireInteractive(this.#mode);
    this.#open();
    await this.#measure("second app launch", () => this.#launchServices(["-n", "-W"], this.#environment({ LUNAR_QA_SOCKET: undefined }), 20000));
  }

  // Text fit for a log: no home directory, user name or run directory.
  sanitized(text) {
    const user = userInfo();
    for (const [private_, shown] of [[this.work, "<run>"], [this.link, "<link>"], [encodeURI(checkout), "<checkout>"], [checkout, "<checkout>"], [homedir(), "~"], [user.homedir, "~"]]) text = text.replaceAll(private_, shown);
    return text.replace(new RegExp(`\\b${user.username.replace(/[^\w]/g, "\\$&")}\\b`, "g"), "<user>").replace(/\b[0-9a-f]{32,}\b/g, "<hex>");
  }

  // What the app and its page show, for a failed check.
  async diagnose() {
    const parts = [];
    if (this.#app && alive(this.#app.pid)) {
      try {
        const page = this.#mode === hidden ? {
          window: await this.#app.window(), readiness: await this.#app.probe("ready"),
        } : await this.#app.evaluate(() => ({
          url: location.href, visible: document.visibilityState, dialogs: [...document.querySelectorAll("dialog[open]")].map((node) => node.className),
          errors: window.qaErrors ?? [], text: document.body.innerText.slice(0, 1500),
        }), null, 3);
        parts.push(`page: ${JSON.stringify(page, null, 2)}`);
      } catch (error) { parts.push(`page: ${error.message}`); }
    } else parts.push("the app is not running");
    if (this.log && existsSync(this.log)) parts.push(`app output:\n${readFileSync(this.log, "utf8").slice(-2000) || "(none)"}`);
    return this.sanitized(parts.join("\n"));
  }

  // The data root of every board the run has: the first, at this.data, and those
  // of the catalog beside it, a removed or half made one included. Each has its
  // own tmux server.
  roots() {
    const dir = join(this.catalog, "profiles");
    let more = [];
    try { more = readdirSync(dir).map((entry) => join(dir, entry)); } catch { /* no catalog */ }
    return [...new Set([this.data, ...more, ...this.#externalRoots])];
  }

  // The run's processes: each has its directory in its arguments or environment.
  processes() { return processesNaming(this.name); }

  // The files of the run that still exist, and how many empty directories macOS
  // keeps in spite of it.
  leftovers() {
    const all = [this.work, this.link, ...traces(this.id)].filter((path) => existsSync(path));
    const files = all.filter((path) => !protectedByMacOS(path) || readdirSync(path).length > 0);
    return { files, kept: all.length - files.length };
  }

  // Ends and removes all that the run made, however far it got. Every step is
  // bounded. `check` gets one failure for each thing that had to be forced.
  async close(check, { beforeRemove, failOnForced = false } = {}) {
    this.#closed = true;
    const start = performance.now();
    let clean = true;
    let monitored = false;
    const checkFailure = (name, ok, detail) => {
      if (!ok) clean = false;
      check(name, ok, detail);
    };
    await settle(checkFailure, [
      ["the build stops", async () => {
        const building = this.#build?.pid;
        this.#stopBuild();
        await this.#buildDone;
        // The observer compiler already has a 30-second timeout.
        await this.#monitorBuild?.catch(() => {});
        if (building && failOnForced) throw new Error("the fixture build had to be killed");
      }, 32000],
      ["the folder-based CLI stops", () => this.#stopCLI(), 12000],
      ["the app quits", async () => {
        const running = [...this.#apps].filter((app) => app.pid && alive(app.pid));
        for (const app of running) app.disconnect(); // it quits by itself then
        if (!(await until(() => !running.some((app) => alive(app.pid)), 15000))) throw new Error("it had to be killed");
      }, 20000],
      ...(this.#mode === hidden ? [
        ["the hidden fixture exit is verified", async () => {
          if (!this.#hiddenAttempt) return;
          // A failed handshake can leave an app that never had a driver.
          this.#app?.disconnect();
          await this.finishHidden();
        }, 24000],
        ["workspace monitoring completes without activation", async () => {
          if (!this.#monitor) return;
          await this.#monitor.finish();
          monitored = true;
        }, 6000],
      ] : []),
      // An app that never connected is stopped here, before its tmux server.
      ["no app is left", async () => {
        const left = this.processes().filter((pid) => commandOf(pid) === this.binary && !inAgent(pid));
        for (const pid of left) {
          try { process.kill(pid, "SIGKILL"); } catch (error) { if (error.code !== "ESRCH") throw error; }
        }
        if (left.length && failOnForced) throw new Error("a remaining app had to be killed");
      }],
      ["the tmux servers of its boards stop", async () => {
        const failed = [];
        for (const root of this.roots()) await stopTmux(root, { failOnForced }).catch((error) => failed.push(error.message));
        if (failed.length) throw new Error(failed.join("; "));
      }, null],
      ["no process of the run is left", async () => {
        if (await until(() => this.processes().length === 0, 5000)) return;
        const left = this.processes();
        const named = left.map((pid) => `${pid} ${basename(commandOf(pid))}`).join(", ");
        for (const pid of left) try { process.kill(pid, "SIGKILL"); } catch { /* gone */ }
        throw new Error(`killed ${named}`);
      }],
      ["the socket closes", () => { this.#server?.close(); }],
      ["LaunchServices forgets the app", async () => {
        if (this.#mode !== hidden && existsSync(this.bundle)) await run(lsregister, ["-u", this.bundle], { timeout: 10000 }).catch(() => {});
      }],
      ...(beforeRemove ? [["external resources are removed", beforeRemove, null]] : []),
      ["its files are removed", async () => {
        for (const path of [this.work, this.link, ...traces(this.id)]) {
          const all = existsSync(path) && protectedByMacOS(path) ? readdirSync(path).map((entry) => join(path, entry)) : [path];
          for (const one of all) rmSync(one, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
        }
      }],
    ]);
    this.#record("cleanup", start, clean);
    if (this.#mode === hidden && monitored && this.#observedExits > 0 && this.#observedExits === this.#launchCount) {
      check("all hidden exits and workspace observation are verified", true);
    }
    console.log(`  fixture costs ${JSON.stringify({
      mode: this.#mode === hidden ? "hidden" : "interactive",
      bundleBuilds: this.#activities.filter(({ name }) => name === "bundle build and setup").length,
      cliBuilds: this.#activities.filter(({ name }) => name === "CLI build" || name === "CLI build and launch").length,
      helperBuilds: this.#activities.filter(({ name }) => name === "seed build").length,
      appLaunches: this.#activities.filter(({ name }) => name.endsWith(" launch")).length
        - this.#activities.filter(({ name }) => name === "CLI build and launch").length,
      activities: this.#activities,
      ...(this.#mode === hidden ? { launches: this.#launchCount, observedExits: this.#observedExits, monitored } : {}),
    })}`);
  }
}

// Characters and virtual key codes of the keys that are not text.
const keys = {
  Enter: ["\r", 36], Escape: ["\u001b", 53], Backspace: ["\u007f", 51], Tab: ["\t", 48],
  ArrowUp: ["\uf700", 126], ArrowDown: ["\uf701", 125], w: ["w", 13], ",": [",", 43], "[": ["[", 33], "]": ["]", 30], a: ["a", 0],
};

export function commandOf(pid) {
  try { return execFileSync("/bin/ps", ["-o", "comm=", "-p", String(pid)], { encoding: "utf8" }).trim(); } catch { return ""; }
}

// Whether process `pid` is the fixture executable in its other role, the agent.
export function inAgent(pid) {
  try { return execFileSync("/bin/ps", ["-wwE", "-o", "command=", "-p", String(pid)], { encoding: "utf8" }).includes("LUNAR_FIXTURE_RECORD="); } catch { return false; }
}

// One running app, over its driver's socket.
export class App {
  #mode;
  #socket;
  #answers = new Map();
  #next = 1;
  #greet;
  #greeting = new Promise((ok) => { this.#greet = ok; });

  constructor(socket, mode) {
    this.#mode = isHidden(mode) ? hidden : mode;
    this.#socket = socket;
    let buffer = "";
    socket.setEncoding("utf8");
    socket.on("data", (data) => {
      buffer += data;
      for (let end; (end = buffer.indexOf("\n")) >= 0; buffer = buffer.slice(end + 1)) {
        const message = JSON.parse(buffer.slice(0, end));
        if (message.pid) this.#greet(message);
        else this.#answers.get(message.id)?.(message);
      }
    });
    socket.on("error", () => {});
    socket.on("close", () => { for (const answer of this.#answers.values()) answer({ error: "the app closed the connection" }); });
  }

  async hello(ms) {
    let timer;
    const late = new Promise((_, fail) => { timer = setTimeout(() => fail(new Error("the app's driver did not greet")), ms); });
    try { this.pid = (await Promise.race([this.#greeting, late])).pid; } finally { clearTimeout(timer); }
  }

  // Sends one request; fails if it is not answered within `seconds` and a little.
  async #ask(request, seconds) {
    if (this.#mode !== hidden || !hiddenOps.has(request.op)) requireInteractive(this.#mode);
    const id = this.#next++;
    if (this.#socket.destroyed) throw new Error("the app is not connected");
    let timer;
    const answer = await new Promise((ok) => {
      this.#answers.set(id, ok);
      timer = setTimeout(() => ok({ error: `the app did not answer within ${seconds + 3} s` }), (seconds + 3) * 1000);
      this.#socket.write(`${JSON.stringify({ id, ...request })}\n`);
    });
    clearTimeout(timer);
    this.#answers.delete(id);
    if (answer.error) throw new Error(answer.error);
    return answer.value;
  }

  // Runs fn(arg) in the page, like Playwright's evaluate. fn sees only the page.
  evaluate(fn, arg = null, seconds = 10) {
    const script = `const value = await (${fn})(${JSON.stringify(arg)}); return JSON.stringify(value ?? null);`;
    return this.#ask({ op: "eval", script, seconds }, seconds);
  }

  probe(step, argument) { return this.#ask({ op: "probe", step, argument }, 10); }

  get hidden() { return this.#mode === hidden; }

  environment() { return this.#ask({ op: "environment" }, 5); }

  // What AppKit says of the window; the page is not asked.
  window() { return this.#ask({ op: "window" }, 5); }

  // Answers the app's own folder panel, once it is open, with the folder.
  async chooseFolder(path, ms = 10000) {
    if (!(await until(() => this.#ask({ op: "chooseFolder", path }, 5), ms))) throw new Error(`waited ${ms} ms for the folder panel`);
  }

  // The folder panel's Cancel, once it is open.
  async cancelFolder(ms = 10000) {
    if (!(await until(() => this.#ask({ op: "cancelFolder" }, 5), ms))) throw new Error(`waited ${ms} ms for the folder panel`);
  }

  // How many folder panels the window has.
  panels() { return this.#ask({ op: "panels" }, 5); }

  // A key press posted to the app's own events, which the menu and then the key
  // window take as one from the keyboard: `key` is a name of keys below or the
  // character, `mods` a list of "cmd", "shift" and "alt". Only a key window
  // gets them, as from a keyboard.
  key(key, mods = []) {
    const [chars, code] = keys[key] ?? [key, 0];
    const flags = mods.reduce((sum, mod) => sum | { cmd: 1, shift: 2, alt: 4 }[mod], 0);
    return this.#ask({ op: "key", key: chars, code, mods: flags }, 5);
  }
  commandW() { return this.key("w", ["cmd"]); }

  // Types text, a key press for each character.
  async type(text) { for (const char of text) await this.key(char === "\n" ? "Enter" : char, char === "\n" ? ["shift"] : []); }

  // The text of the app's modal alert, or null. With `button`, counted from 1,
  // also answers it as that button would.
  alert(button = 0) { return this.#ask({ op: "alert", button }, 5); }

  // What a click on a delivered notification of the run reports to the app:
  // `profile` is the "profile" of its log entry; without it, the click is one on
  // a notification of an earlier build, which names no profile.
  notificationClick(card, run, profile = "") { return this.#ask({ op: "notificationClick", card, run, profile }, 5); }

  // Chooses Quit, as the menu item does, and returns at once.
  askToQuit() { return this.#ask({ op: "quit" }, 5); }

  // Chooses Quit, and waits until the process has ended.
  async quit(ms = 20000) {
    try {
      await this.askToQuit();
      if (await until(async () => {
        if (!alive(this.pid)) return true;
        if (this.#mode === hidden) return false;
        const warning = await this.alert();
        if (warning !== null) throw new Error(`unexpected alert on Quit: ${warning}`);
        return false;
      }, ms)) return;
    } catch (error) {
      // Normal termination can close the driver before it answers.
      if (!["the app closed the connection", "the app is not connected"].includes(error.message)) throw error;
      if (await until(() => !alive(this.pid), 5000)) return;
      throw error;
    }
    throw new Error(`the app did not quit within ${ms} ms`);
  }

  disconnect() { this.#socket.destroy(); }

  // Script-made events, not the system's: they do not test the mouse or keyboard.
  async wait(what, fn, arg, ms = 10000) {
    let last;
    const seen = await until(async () => {
      try { return await this.evaluate(fn, arg); } catch (error) { last = error; return false; }
    }, ms);
    if (!seen) throw new Error(`waited ${ms} ms for ${what}${last ? `; last error: ${last.message}` : ""}`);
  }

  async click(selector, ms) {
    await this.wait(`${selector} to click`, (s) => {
      const node = document.querySelector(s);
      if (!node || node.disabled || node.getAttribute("aria-disabled") === "true" || !node.checkVisibility()) return false;
      node.click();
      return true;
    }, selector, ms);
  }

  async fill(selector, text) {
    await this.wait(`${selector} to fill`, ([s, value]) => {
      const node = document.querySelector(s);
      if (!node || node.readOnly || node.disabled) return false;
      node.focus();
      node.value = value;
      node.dispatchEvent(new Event("input", { bubbles: true }));
      return true;
    }, [selector, text]);
  }

  // Shows the card's conversation, as the app's own controls do: a history entry
  // made with pushState, which the page stamps as its own. Setting location.hash
  // would not do: the Mac page takes an unstamped conversation address for one
  // of another board, and shows the Overview instead.
  openConversation(card) {
    return this.evaluate((id) => {
      history.pushState(null, "", `#conversation=${encodeURIComponent(id)}`);
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    }, card);
  }

  text(selector) { return this.evaluate((s) => document.querySelector(s)?.textContent ?? null, selector); }

  // The binding of the page now shown (the meta lunar-binding of its head), or null.
  binding() { return this.evaluate(() => document.querySelector('meta[name="lunar-binding"]')?.content ?? null); }

  // A request from the page itself: { status, body }. It carries the page's
  // binding (see docs/MACOS_APP.md) unless `binding` says otherwise: null sends
  // none, a string sends that one, as a test of a missing, forged or stale
  // binding needs. It never renews or retries anything: a refusal is returned
  // as it is, so a stale request cannot be replayed on another board.
  async request(method, path, { body, headers, binding, timeoutMs = 30_000 } = {}) {
    if (this.#mode === hidden) return this.probe("request", { method, path, body, headers, binding });
    // Keep long fetches in the page. WebKit can drop a pending evaluation's
    // completion handler before the fetch returns.
    const id = timeoutMs > 30_000 ? this.#next++ : null;
    const start = () => this.evaluate(async (r) => {
      const own = document.querySelector('meta[name="lunar-binding"]')?.content;
      const sent = r.binding === undefined ? own : r.binding;
      const request = async (signal) => {
        const response = await fetch(r.path, { method: r.method, headers: { ...(sent ? { "X-Lunar-Binding": sent } : {}), ...r.headers }, body: r.body === undefined ? undefined : JSON.stringify(r.body), signal });
        const text = await response.text();
        let parsed = text;
        try { parsed = JSON.parse(text); } catch { /* not JSON */ }
        return { status: response.status, body: parsed };
      };
      if (r.id === null) return request();
      const job = { controller: new AbortController() };
      (window.lunarQARequests ??= new Map()).set(r.id, job);
      job.pending = request(job.controller.signal).then(
        (value) => { job.result = { value }; },
        (error) => { job.result = { error: String(error) }; },
      );
      return null;
    }, { method, path, body, headers, binding, id }, Math.min(timeoutMs, 30_000) / 1000);
    if (id === null) return start();

    let result;
    try {
      await start();
      const ready = await until(async () => {
        result = await this.evaluate((id) => {
          const job = window.lunarQARequests?.get(id);
          return job ? job.result : { error: "the request page was replaced" };
        }, id);
        return result !== null;
      }, timeoutMs);
      if (!ready) throw new Error(`the page request did not finish within ${timeoutMs} ms`);
      if (result.error) throw new Error(result.error);
      return result.value;
    } finally {
      await this.evaluate((id) => {
        const job = window.lunarQARequests?.get(id);
        if (job) {
          if (!job.result) job.controller.abort();
          window.lunarQARequests.delete(id);
        }
      }, id).catch(() => {}); // A replaced or closed page already lost its jobs.
    }
  }
}
