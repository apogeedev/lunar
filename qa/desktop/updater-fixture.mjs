// Only used by the guarded fixture-hidden build. No runtime switches or
// caller-provided commands, prefixes, bundle identities or launch paths.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";

export const sha = data => createHash("sha256").update(data).digest("hex");

function change(source, from, to) {
  assert.equal(source.split(from).length, 2, `fixture seam changed: ${from}`);
  return source.replace(from, () => to);
}

export function updaterOverlay(d, checkout, version) {
  const prefix = join(d.work, "brew");
  const keg = join(prefix, "Cellar/lunar", version);
  for (const dir of ["bin", "libexec"]) mkdirSync(join(keg, dir), { recursive: true });
  writeFileSync(join(keg, "INSTALL_RECEIPT.json"), JSON.stringify({ source: { tap: "apogeedev/tap" } }));
  const read = path => readFileSync(join(checkout, path), "utf8");
  const original = read("packaging/homebrew/lunar-install");
  const isolated = change(original, "let restarting = args.first == \"--restart\"", `
let restarting = args.first == "--restart"
let privateRoot = ${JSON.stringify(d.work)}
guard ProcessInfo.processInfo.environment["HOME"] == privateRoot + "/home",
      restarting ? args.dropFirst().first == privateRoot + "/Lunar.app" :
        args == ["--destination-dir", privateRoot] else { exit(2) }
if restarting {
    let marker = URL(fileURLWithPath: privateRoot + "/home/helper-" + String(getpid()))
    try Data().write(to: marker, options: .withoutOverwriting)
}`);
  const helper = change(change(isolated, 'let bundleID = "io.github.apogeedev.lunar"', `let bundleID = "${d.id}"`),
    'run("open", [target.path])', "requestHiddenLaunch(target.path)") + `
func requestHiddenLaunch(_ path: String) throws -> Int32 {
    let file = URL(fileURLWithPath: ProcessInfo.processInfo.environment["HOME"]! + "/launch")
    try Data((path + "\\n" + String(getpid())).utf8).write(to: file, options: .withoutOverwriting)
    return 0
}
`;
  assert.ok(!helper.includes('run("open"'));
  writeFileSync(join(keg, "bin/lunar-install"), helper, { mode: 0o755 });

  const overlay = {};
  function replace(name, data) {
    const copy = join(d.link, name);
    writeFileSync(copy, data);
    overlay[join(checkout, "cmd/lunar", name)] = copy;
  }
  const go = name => read("cmd/lunar/" + name);
  let native = go("homebrew_darwin.go");
  assert.ok(native.includes(`const installerDigest = "${sha(original)}"`));
  native = native.slice(native.indexOf("package main")).replaceAll("io.github.apogeedev.lunar", d.id);
  native = change(native, '"os/user"', "");
  native = change(native, sha(original), sha(helper));
  native = change(native, native.slice(native.indexOf("if desktop.HiddenFixture"), native.indexOf("path, err := os.Executable()")),
    `if !desktop.HiddenFixture || !qaDriverConnected { return nil }
    home := ${JSON.stringify(d.home)}
    `);
  native = change(native, '"/opt/homebrew"', JSON.stringify(prefix));
  native = change(native, 'if err != nil || !strings.HasSuffix(path,', `if err != nil || path != ${JSON.stringify(d.binary)} || !strings.HasSuffix(path,`);
  replace("update_disabled_darwin.go", "//go:build desktop && fixture && fixturehidden\n\n" + native);

  // The scripted click cannot be trusted input. Keep the one-shot native
  // gesture consumption and the rest of the page's save protocol intact.
  const platform = change(go("desktop/platform.js"), "!event.isTrusted || ", "");
  replace("main_desktop.go", change(change(go("main_desktop.go"), '"io/fs"', '"io/fs"\n "testing/fstest"'),
    'return desktopFiles.Open("desktop/platform.js")',
    `return fstest.MapFS{"platform.js": {Data: []byte(${JSON.stringify(platform)})}}.Open("platform.js")`));
  const versionSource = go("version.go");
  const versionLine = /^var Version = "(.*)"$/gm;
  assert.equal(versionSource.match(versionLine)?.length ?? 0, 1, `fixture seam changed: ${versionLine}`);
  replace("version.go", versionSource.replace(versionLine, () => `var Version = "${version}"`));
  // An external agent lives outside the bundle, even while it is replaced.
  replace("adapters_fixture.go", change(go("adapters_fixture.go"), "self, err := os.Executable()",
    `self := ${JSON.stringify(join(d.work, "agent"))}; var err error`));
  const scripts = Object.entries(probes).map(([name, body]) => `"${name}": \`${body}\`,`).join("\n");
  replace("qa_driver.go", change(read("qa/desktop/testdata/driver.go"), "var hiddenProbeScripts = map[string]string{",
    "var hiddenProbeScripts = map[string]string{\n" + scripts));
  return overlay;
}

const probes = {
  state: `return JSON.stringify({
    profile: document.querySelector('meta[name="lunar-profile"]')?.content,
    ready: document.documentElement.dataset.profileReady === "true",
    offer: document.querySelector("#desktop-update")?.hidden === false,
    title: document.querySelector("#desktop-update-title")?.textContent,
    error: document.querySelector("#desktop-update-dialog [role=alert]")?.textContent,
    draft: document.querySelector("#card-prompt")?.value,
    posts: Number(localStorage.getItem("qa.installPosts"))
  });`,
  queue: `if (!/^[a-zA-Z0-9_-]+$/.test(arg)) throw new Error("invalid run");
    const result = await (await import("/adapter.js")).sendFollowUp(arg, { id: "restart", text: "After restart" });
    return JSON.stringify(result.queue.state);`,
  status: `return JSON.stringify((await (await import("/adapter.js")).loadDesktopUpdate()).state);`,
  switchWork: `window.lunarProfiles.switchProfile(arg); return "true";`,
  focus: `window.dispatchEvent(new Event("focus")); return "true";`,
  openDraft: `document.querySelector('section.lane[aria-label="Unassigned"] .new-card-button').click(); return "true";`,
  draft: `const input = document.querySelector("#card-prompt");
    input.value = "saved across update";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    document.querySelector("dialog.new-card [aria-label=Close]").click(); return "true";`,
  offer: `document.querySelector("#desktop-update").click(); return "true";`,
  later: `document.querySelector("#desktop-update-dialog [autofocus]").click(); return "true";`,
  watch: `const send = window.fetch; localStorage.setItem("qa.installPosts", "0");
    window.fetch = (url, opts) => {
      if (url === "/api/desktop/update" && opts?.method === "POST") {
        localStorage.setItem("qa.installPosts", String(Number(localStorage.getItem("qa.installPosts")) + 1));
      }
      return send(url, opts);
    };
    const save = lunarHost.saveUpdate;
    lunarHost.saveUpdate = async token => { lunarHost.saveUpdate = save; throw new Error("injected failed save"); };
    return "true";`,
  install: `const button = document.querySelector("#desktop-update-dialog .primary");
    button.click(); return "true";`,
};
