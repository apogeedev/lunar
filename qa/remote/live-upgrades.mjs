// Invoked by providers.mjs --live-upgrades. All binaries, profiles and
// provider input belong to that invocation's disposable lab.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { gzipSync, gunzipSync } from "node:zlib";
import { Lunar, repo, run, until } from "./harness.mjs";

const sha = (bytes) => createHash("sha256").update(bytes).digest("hex");
const readJSON = (file) => JSON.parse(fs.readFileSync(file, "utf8"));

function bundle(dir, source, arch, change, version) {
  fs.cpSync(source, dir, { recursive: true });
  const file = path.join(dir, "manifest.json");
  const manifest = readJSON(file);
  if (version !== undefined) manifest.version = version;
  const payload = manifest.artifacts.find((a) => a.target === `linux/${arch}`);
  assert.ok(payload, "bundle contains a relay for the lab");
  const artifact = path.join(dir, payload.compressed.file);
  const bytes = change(gunzipSync(fs.readFileSync(artifact)));
  const compressed = gzipSync(bytes);
  Object.assign(payload, { size: bytes.length, sha256: sha(bytes) });
  Object.assign(payload.compressed, { size: compressed.length, sha256: sha(compressed) });
  fs.writeFileSync(artifact, compressed);
  fs.writeFileSync(file, JSON.stringify(manifest));
  return { dir, digest: payload.sha256 };
}

const releaseCommit = "2c292c7";
const releaseVersion = "2.0.2";

async function releaseBuilds(base, relays, arch) {
  const source = path.join(base, "release-source");
  fs.mkdirSync(source);
  // Stream the archive so binary files never pass through run's text output.
  await run("bash", ["-o", "pipefail", "-c", 'git archive "$1" | tar -xf - -C "$2"',
    "release-source", releaseCommit, source]);
  const binary = path.join(base, "release-lunar");
  const relay = path.join(base, "release-relay");
  const flags = ["-trimpath", "-buildvcs=false", "-ldflags", `-X main.Version=${releaseVersion}`];
  await Promise.all([
    run("go", ["build", "-C", source, ...flags, "-o", relay, "./cmd/lunar-relay"], {
      env: { ...process.env, GOWORK: "off", GOOS: "linux", GOARCH: arch, CGO_ENABLED: "0" }, seconds: 300,
    }),
    // The production loader requires the Lunar and asset versions to agree.
    // Both client binaries come from the current checkout.
    run("go", ["build", ...flags, "-o", binary, "./cmd/lunar"], { seconds: 300 }),
  ]);
  return { binary, ...bundle(path.join(base, "release-assets"), relays, arch,
    () => fs.readFileSync(relay), releaseVersion) };
}

async function overlayBundle(base, relays, arch, version, name, sourceFile, change) {
  const source = path.join(repo, sourceFile);
  const original = fs.readFileSync(source, "utf8");
  const replacement = change(original);
  assert.notEqual(replacement, original, `${name} overlay no longer matches the relay source`);
  const changed = path.join(base, `${name}.go`);
  const overlay = path.join(base, `${name}.json`);
  const binary = path.join(base, `${name}-relay`);
  fs.writeFileSync(changed, replacement);
  fs.writeFileSync(overlay, JSON.stringify({ Replace: { [source]: changed } }));
  await run("go", ["build", "-trimpath", "-buildvcs=false", "-overlay", overlay,
    "-ldflags", `-X main.Version=${version}`, "-o", binary, "./cmd/lunar-relay"],
  { env: { ...process.env, GOOS: "linux", GOARCH: arch, CGO_ENABLED: "0" }, seconds: 300 });
  return bundle(path.join(base, `${name}-assets`), relays, arch, () => fs.readFileSync(binary));
}

// These probes run only in the disposable target binary. They start after
// beginRecovery has recorded the attempted owner, before the target recovers
// any agents or reports readiness.
const recoveryProbe = `
		if replacement != nil {
			if _, err := os.Stat(l.Dir + "/qa-fail-start"); err == nil {
				return fmt.Errorf("QA injected startup failure")
			}
			if _, err := os.Stat(l.Dir + "/qa-hold-start"); err == nil {
				if err := os.WriteFile(l.Dir + "/qa-target-entered", nil, 0600); err != nil {
					return err
				}
				for {
					if _, err := os.Stat(l.Dir + "/qa-hold-start"); os.IsNotExist(err) {
						break
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(25 * time.Millisecond):
					}
				}
			}
		}
`;

// At this check, recovery has opened and migrated the stores. The relay must
// already have saved the migrated State so the original build can take over.
const postMigrationProbe = `
			if _, err := os.Stat(l.Dir + "/qa-fail-after-migration"); err == nil {
				return fmt.Errorf("QA injected post-migration startup failure")
			}
`;

const ticks = (events) => events.flatMap((event) => {
  const match = /^upgrade tick (\d+)$/.exec(event.payload?.text);
  return match ? [Number(match[1])] : [];
});

async function crossRelease({ base, lab, profiles, binary, release, migratedFailure, version,
  fixture, work, launch, cut, step, state, owner, panes }) {
  const lunar = new Lunar({ name: "cross-release", binary: release.binary, relays: release.dir,
    dir: path.join(base, "cross-release"), sshConfig: lab.config, production: true });
  profiles.push(lunar);
  await lunar.start();
  const { target, asked } = await lunar.addDirectory(lab.alias, work);
  assert.deepEqual(asked, ["first_install", "board"]);
  const machine = `/api/ssh/machines/${target.machine}`;
  const refresh = () => lunar.ok("POST", machine + "/refresh", undefined, { timeoutMs: 30000 });
  const store = async () => JSON.parse(await state(`
    ${fixture}/node --no-warnings -e '
      const { DatabaseSync } = require("node:sqlite");
      const db = new DatabaseSync("runs/db.sqlite", { readOnly: true });
      const column = db.prepare("SELECT name FROM pragma_table_info(?) WHERE name = ?").get("runs", "interrupted");
      const sessions = db.prepare("SELECT runtime_session FROM runs ORDER BY id").all().map((row) => row.runtime_session);
      console.log(JSON.stringify({ interrupted: Boolean(column), sessions }));
    '
  `));
  const initial = await refresh();
  assert.equal(initial.relayVersion, releaseVersion);
  assert.equal(initial.relayBuild, release.digest);
  const codex = await launch(lunar, target, "codex", "fixture-model", "scen:plain");
  const events = () => lunar.events(codex.id);
  await codex.trust();
  const waitIdle = () => codex.wait("original Codex connected and idle", (v) =>
    v.activity === "idle" && !v.request && !v.run.disconnected && !v.run.endedAt);
  const question = await codex.request(/Which color/);
  assert.equal((await codex.answer(question.id, { answers: [{ selected: ["Blue"] }, { selected: ["Large"] }] })).status, 200);
  await waitIdle();
  const originalPanes = await panes();
  assert.equal(originalPanes.length, 1);
  const originalStore = await store();
  assert.equal(originalStore.interrupted, false, "the release store predates interrupted");
  assert.equal(originalStore.sessions.length, 1);
  assert.ok(originalStore.sessions[0], "the original Codex runtime session is recorded");
  const originalPID = await owner(release.digest);
  const prefix = await events();
  assert.ok(prefix.some((event) => event.kind === "message" && event.payload.text === "scen:plain"));
  step(`relay ${releaseVersion} from ${releaseCommit} owns an idle Codex with the original run schema`);

  await state("touch qa-fail-after-migration");
  await cut(lunar);
  await codex.wait("release Codex disconnected", (v) => v.run.disconnected);
  await lunar.stop();
  lunar.binary = binary;
  lunar.env.LUNAR_RELAY_ASSETS = migratedFailure.dir;
  await lunar.start();
  await lab.partition("off");

  const continuity = async () => {
    assert.deepEqual(await panes(), originalPanes, "tmux session, pane and process IDs survive");
    assert.deepEqual(await store(), { ...originalStore, interrupted: true },
      "the run store migrated and retained the Codex runtime session");
    await waitIdle();
    assert.deepEqual((await events()).slice(0, prefix.length), prefix);
  };
  const restored = await refresh();
  assert.equal(restored.upgradeState, "restored", JSON.stringify(restored));
  assert.equal(restored.relayVersion, releaseVersion);
  assert.equal(restored.relayBuild, release.digest);
  const restoredPID = await owner(release.digest);
  assert.notEqual(restoredPID, originalPID, "rollback restarted the release supervisor");
  await continuity();
  step(`post-migration startup failure restored ${releaseVersion} with the migrated schema and original conversation`);

  await state("rm qa-fail-after-migration");
  const ready = await refresh();
  assert.equal(ready.upgradeState, "ready", JSON.stringify(ready));
  assert.equal(ready.relayVersion, version);
  assert.equal(ready.relayBuild, migratedFailure.digest);
  assert.notEqual(await owner(migratedFailure.digest), restoredPID);
  await continuity();

  const prompt = "scen:asyncremote";
  const reply = "Still preparing the report.";
  await codex.queue("after-release-upgrade", prompt);
  await codex.event("message", reply);
  await lab.look(`touch ${fixture}/codex/asyncremote.finish`);
  await waitIdle();
  const transcript = await events();
  assert.deepEqual(transcript.slice(0, prefix.length), prefix);
  assert.deepEqual(transcript.filter((e) => e.kind === "message" && e.payload.role === "user")
    .map((e) => e.payload.text), ["scen:plain", prompt]);
  assert.equal(transcript.filter((e) => e.kind === "message" && e.payload.role === "assistant" &&
    e.payload.text === reply).length, 1);
  await lab.look(`rm ${fixture}/codex/asyncremote.finish`);
  step("explicit refresh upgraded the original conversation and Codex answered one follow-up");

  await lunar.end(codex.id);
  await codex.wait("cross-release Codex stopped", (v) => v.run.endedAt);
  assert.equal((await lunar.ok("POST", machine + "/uninstall",
    { confirmed: true, token: ready.uninstallToken })).uninstall, "done");
  await lunar.stop();
}

export async function liveUpgrades({ base, lab, profiles, binary, relays, arch, fixture, work, launch, cut, step }) {
  const manifest = readJSON(path.join(relays, "manifest.json"));
  const [old, next, legacy, release, migratedFailure] = await Promise.all([
    overlayBundle(base, relays, arch, manifest.version, "old", "internal/claude/adapter.go",
      (source) => source.replace(/\n\tif yolo \{\n\t\tconfig\["skipDangerousModePermissionPrompt"\] = true\n\t\}/, "")),
    overlayBundle(base, relays, arch, manifest.version, "next", "internal/relay/supervisor.go",
      (source) => source.replace("\t\tif len(opts.Adapters) > 0 {", recoveryProbe + "\t\tif len(opts.Adapters) > 0 {")),
    overlayBundle(base, relays, arch, manifest.version, "legacy", "cmd/lunar-relay/main.go",
      (source) => source.replace('func liveSupported() bool { return runtime.GOOS == "linux" }',
        "func liveSupported() bool { return false }")),
    releaseBuilds(base, relays, arch),
    overlayBundle(base, relays, arch, manifest.version, "post-migration", "internal/relay/supervisor.go",
      (source) => source.replace("\t\t\tif err := s.checkRecoveryState(ctx, released); err != nil {",
        postMigrationProbe + "\t\t\tif err := s.checkRecoveryState(ctx, released); err != nil {")),
  ]);
  const fixed = { dir: relays, digest: manifest.artifacts.find((a) => a.target === `linux/${arch}`).sha256 };
  assert.equal(new Set([old, fixed, next, legacy, release, migratedFailure].map((a) => a.digest)).size, 6);

  const state = (command) => lab.look(`cd ~/.local/state/lunar-relay/* && ${command}`);

  async function owner(expected) {
    const rows = (await lab.look("ps -eo pid=,args= -ww")).trim().split("\n");
    const owners = rows.map((row) => /^\s*(\d+)\s+lunar-relay: \S+ serve /.exec(row)).filter(Boolean);
    assert.equal(owners.length, 1, "one supervisor process at readiness");
    const pid = owners[0][1];
    const [recorded, digest] = (await lab.look(`
      cat ~/.local/state/lunar-relay/*/lock
      sha256sum /proc/${pid}/exe
    `)).trim().split(/\s+/);
    assert.equal(recorded, pid, "the namespace lock records this supervisor");
    assert.equal(digest, expected, "the owner executable has the expected digest");
    await lab.look("if flock -n ~/.local/state/lunar-relay/*/lock true; then exit 1; fi");
    return pid;
  }

  const panes = async () => (await lab.look(`
    socket=$(find ~/.local/state/lunar-relay /tmp -name tmux.sock -type s)
    tmux -S "$socket" list-panes -a -F '#{session_id} #{pane_id} #{pane_pid}'
  `)).trim().split("\n").sort();

  await crossRelease({ base, lab, profiles, binary, release, migratedFailure, version: manifest.version,
    fixture, work, launch, cut, step, state, owner, panes });

  const lunar = new Lunar({ name: "upgrade", binary, relays: old.dir, dir: path.join(base, "upgrade"),
    sshConfig: lab.config, production: true });
  profiles.push(lunar);
  await lunar.start();
  const { target, asked } = await lunar.addDirectory(lab.alias, work);
  assert.deepEqual(asked, ["first_install", "board"]);
  const machine = `/api/ssh/machines/${target.machine}`;
  const refresh = () => lunar.ok("POST", machine + "/refresh", undefined, { timeoutMs: 30000 });
  const machineView = async () => (await lunar.ok("GET", "/api/ssh/machines")).machines.find((m) => m.id === target.machine);
  const settings = async () => (await lab.look(`for file in ${fixture}/claude/*.launch; do cat "$file"; echo; done`))
    .trim().split("\n").map((line) => JSON.parse(line));
  const session = (entry) => entry.args[entry.args.indexOf("--session-id") + 1];
  const newSettings = async (before) => {
    const after = await settings();
    const added = after.filter((entry) => !before.some((old) => session(old) === session(entry)));
    assert.equal(added.length, 1, "exactly one new Claude process");
    assert.deepEqual(after.filter((entry) => session(entry) !== session(added[0])), before);
    return added[0];
  };
  const claudeRun = async (prompt, mode) => {
    await lunar.ok("PUT", "/api/settings/permission-mode", { mode });
    return launch(lunar, target, "claude", "claude-fixture-1", prompt, undefined, "first", mode);
  };
  const expectedHooks = ["PermissionRequest", "PostToolUse", "PostToolUseFailure",
    "PreToolUse", "Stop", "StopFailure", "UserPromptSubmit"];
  const checkSettings = (entry, yolo, override) => {
    assert.equal(entry.args.includes("--dangerously-skip-permissions"), yolo);
    assert.equal(entry.skipDangerousModePermissionPrompt, override);
    assert.deepEqual(entry.hooks, expectedHooks);
  };

  const codex = await launch(lunar, target, "codex", "fixture-model", "scen:relayturn");
  await codex.trust();
  await codex.event("message", "Codex started its reply.");
  await lab.look(`touch ${fixture}/codex/continue`);
  const question = await codex.request(/Which color/);
  assert.equal((await codex.answer(question.id, { answers: [{ selected: ["Blue"] }, { selected: ["Large"] }] })).status, 200);
  await codex.wait("idle Codex", (v) => v.activity === "idle" && !v.request);

  await lab.look(`touch ${fixture}/claude/upgrade-bypass`);
  const existing = await claudeRun("old YOLO launch", "yolo");
  const bypass = await existing.event("notice", "Bypass Permissions warning");
  assert.match(bypass.payload.text, /on the machine where the run is/);
  checkSettings((await settings())[0], true, undefined);
  const claude = await claudeRun("scen:upgrade", "auto");
  await claude.trust();
  const approval = await claude.request(/printf fixture/);
  const events = () => lunar.events(claude.id);
  await until("initial numbered output", async () => ticks(await events()).length >= 3);
  const originalPanes = await panes();
  assert.equal(originalPanes.length, 3);
  const originalSettings = await settings();
  assert.equal(originalSettings.length, 2);
  const codexLaunch = await lab.look(`cat ${fixture}/codex/launch.log`);
  const ids = [claude.id, codex.id, existing.id].sort();
  let pid = await owner(old.digest);
  const requestNote = (stage) => {
    const probe = `${fixture}/claude/upgrade-board-${stage}`;
    return lab.look(`printf '%s' '${claude.card}' > ${probe}.tmp && mv ${probe}.tmp ${probe}`);
  };

  for (const [round, artifact] of [[1, fixed], [2, next]]) {
    const codexPrefix = await lunar.events(codex.id);
    const last = ticks(await events()).at(-1);
    await cut(lunar);
    await claude.wait("Claude disconnected", (v) => v.run.disconnected);
    const offline = await events();
    await lunar.stop();
    lunar.env.LUNAR_RELAY_ASSETS = artifact.dir;
    await lunar.start();
    assert.deepEqual(await events(), offline, "offline restart preserves the acknowledged transcript");
    assert.equal(await owner(round === 1 ? old.digest : fixed.digest), pid);

    if (round === 2) {
      await state("touch qa-fail-start");
      await lab.partition("off");
      const failed = await refresh();
      assert.equal(failed.upgradeState, "restored");
      const restored = await owner(fixed.digest);
      assert.notEqual(restored, pid, "rollback started a new instance of the source");
      pid = restored;
      assert.deepEqual(await panes(), originalPanes);
      assert.equal((await claude.request(/printf fixture/)).id, approval.id);
      await state("rm qa-fail-start; touch qa-hold-start");
      step("injected target startup failure restored the source digest and all three panes");
    } else {
      await lab.partition("off");
    }
    let queued;
    const reconnecting = Promise.all([refresh(), refresh()]);
    reconnecting.catch(() => {}); // awaited after releasing the probe
    if (round === 2) {
      try {
        await until("target waiting before readiness", () => state("test ! -f qa-target-entered || echo entered"), 25);
        assert.equal((await machineView()).upgradeState, "updating");
        await state("if flock -n lock true; then exit 1; fi");
        [queued] = await Promise.all([
          lunar.call("PUT", `/api/runs/${claude.id}/queue`,
            { id: "across-upgrade", text: "scen:plan", request: approval.id }, { timeoutMs: 5000 }),
          requestNote("during"),
        ]);
        await until("provider observed the board request", () =>
          lab.look(`test ! -f ${fixture}/claude/upgrade-board-during-started || echo started`), 4);
      } finally {
        await state("rm -f qa-hold-start");
      }
    }
    const replies = await reconnecting;
    const ready = await until("confirmed replacement", async () => {
      const observed = await machineView();
      return observed?.relayBuild === artifact.digest && observed.upgradeState === "ready" && observed;
    }, 45);
    assert.equal(ready.relayVersion, manifest.version);
    assert.equal(ready.consent.relay.granted, true);
    assert.equal(ready.upgradePending, undefined);
    const successor = await owner(artifact.digest);
    assert.notEqual(successor, pid);
    pid = successor;
    assert.equal((await refresh()).relayBuild, artifact.digest, "same digest is stable on a fresh refresh");
    assert.equal(await owner(artifact.digest), pid);
    assert.ok(replies.every((reply) => reply.id === target.machine));
    assert.deepEqual(await panes(), originalPanes, "same pane IDs, sessions and process IDs");
    assert.deepEqual((await lunar.ok("GET", "/api/runs")).runs.map((r) => r.id).sort(), ids);
    assert.deepEqual(await settings(), originalSettings, "existing Claude processes keep their launch settings");
    assert.equal(await lab.look(`cat ${fixture}/codex/launch.log`), codexLaunch, "Codex never relaunched");
    assert.deepEqual((await lunar.events(codex.id)).slice(0, codexPrefix.length), codexPrefix);
    const recovered = await claude.request(/printf fixture/);
    assert.equal(recovered.id, approval.id);
    const resumed = await until("numbered output past the original cursor", async () => {
      const seen = await events();
      return ticks(seen).at(-1) > last && seen;
    });
    assert.deepEqual(resumed.slice(0, offline.length), offline);

    if (queued) {
      if (queued.status === 200) {
        assert.equal(queued.body.queue.id, "across-upgrade");
      } else {
        assert.ok([
          "409/stale", "409/relay_updating", "503/remote_unreachable",
        ].includes(`${queued.status}/${queued.body?.error}`), JSON.stringify(queued));
        assert.equal((await claude.queue("across-upgrade", "scen:plan", approval.id)).queue.id, "across-upgrade");
      }
      step(`concurrent queue returned HTTP ${queued.status}; checking delivery with its original ID`);
    }
    step(`replacement ${round} confirmed with one owner, three original panes, replayed output and the original approval`);
  }

  await requestNote("after");
  for (const stage of ["during", "after"]) {
    const result = JSON.parse(await until(`${stage} board result`, () =>
      lab.look(`cat ${fixture}/claude/upgrade-board-${stage}-result 2>/dev/null || true`)));
    assert.ok(result.ok || (stage === "during" && result.pending), `board note ${stage} must be acknowledged`);
    const notes = async () => ((await lunar.ok("GET", `/api/cards/${claude.card}`)).notes ?? [])
      .filter((n) => n.body === `live upgrade fixture note ${stage}`);
    assert.equal(await until(`the ${stage} board note to arrive`, async () => (await notes()).length), 1);
  }

  await lab.look(`touch ${fixture}/claude/upgrade-stop`);
  const count = Number(await until("final provider tick count", () =>
    lab.look(`cat ${fixture}/claude/upgrade-count 2>/dev/null || true`)));
  const complete = await until("all numbered events", async () => {
    const seen = await events();
    return ticks(seen).length >= count && seen;
  });
  assert.deepEqual(ticks(complete), Array.from({ length: count }, (_, i) => i + 1));
  assert.ok(complete.every((e, i) => i === 0 || e.seq > complete[i - 1].seq), "event cursor advances strictly");

  assert.equal((await claude.answer(approval.id, { outcome: "Yes" })).status, 200);
  const plan = await claude.request(/Build/);
  assert.deepEqual([(await claude.answer(approval.id, { outcome: "Yes" })).status,
    (await claude.answer(plan.id, { outcome: "approved" })).status], [409, 200]);
  await claude.wait("queued follow-up settled", (v) => v.activity === "idle");
  assert.deepEqual((await events()).filter((e) => e.kind === "message" && e.payload.role === "user")
    .map((e) => e.payload.text), ["scen:upgrade", "scen:plan"]);
  await codex.queue("after-upgrade", "scen:relayinterrupt");
  await codex.event("message", "scen:relayinterrupt");
  await codex.interrupt();
  await codex.wait("original Codex returned to idle", (v) => v.activity === "idle");
  const settled = await events();
  assert.deepEqual(ticks(settled), ticks(complete));
  const notes = (await lunar.ok("GET", `/api/cards/${claude.card}`)).notes
    .filter((n) => n.body.startsWith("live upgrade fixture note")).map((n) => n.body).sort();
  assert.deepEqual(notes, ["live upgrade fixture note after", "live upgrade fixture note during"]);
  assert.deepEqual((await lunar.events(existing.id)).filter((e) => e.kind === "notice" &&
    e.payload.text?.includes("Bypass Permissions warning")), [bypass]);
  step(`all ${count} ticks arrived in order; the queued turn and board notes settled once, and the original Codex accepts controls`);

  const fresh = await claudeRun("new YOLO launch", "yolo");
  await fresh.trust();
  await fresh.event("message", "new YOLO launch");
  checkSettings(await newSettings(originalSettings), true, true);
  assert.ok(!(await lunar.events(fresh.id)).some((e) => e.kind === "notice" && e.payload.text?.includes("Bypass Permissions warning")));
  const beforeAuto = await settings();
  const auto = await claudeRun("new non-YOLO launch", "auto");
  await auto.trust();
  await auto.event("message", "new non-YOLO launch");
  checkSettings(await newSettings(beforeAuto), false, undefined);
  for (const active of [fresh, auto, existing, claude, codex]) {
    await lunar.end(active.id);
    await active.wait("fixture stopped", (v) => v.run.endedAt);
  }
  step("fresh YOLO receives the settings override alongside hooks; fresh auto omits it");

  const { uninstallToken } = await machineView();
  assert.equal((await lunar.ok("POST", machine + "/uninstall", { confirmed: true, token: uninstallToken })).uninstall, "done");
  await lunar.stop();

  // Start a separate profile on a v1-only handover peer. The old supervisor
  // should refuse the idle-only handover while its conversation is live.
  const legacyLunar = new Lunar({ name: "legacy", binary, relays: legacy.dir, dir: path.join(base, "legacy"),
    sshConfig: lab.config, production: true });
  profiles.push(legacyLunar);
  await legacyLunar.start();
  const { target: legacyTarget } = await legacyLunar.addDirectory(lab.alias, work);
  const active = await launch(legacyLunar, legacyTarget, "claude", "claude-fixture-1", "legacy live run");
  await active.trust();
  await active.event("message", "legacy live run");
  const oldPid = await owner(legacy.digest);
  const oldPanes = await panes();
  await legacyLunar.stop();
  legacyLunar.env.LUNAR_RELAY_ASSETS = fixed.dir;
  await legacyLunar.start();
  const legacyRefresh = () => legacyLunar.ok("POST", `/api/ssh/machines/${legacyTarget.machine}/refresh`);
  const pending = await legacyRefresh();
  assert.equal(pending.relayBuild, legacy.digest);
  assert.equal(pending.expectedRelayBuild, fixed.digest);
  assert.equal(pending.upgradeState, "deferred");
  assert.equal(pending.upgradeReason, "handover_legacy_busy");
  assert.equal(await owner(legacy.digest), oldPid);
  assert.deepEqual(await panes(), oldPanes);
  assert.equal((await active.view()).run.endedAt, undefined);
  await legacyLunar.end(active.id);
  await active.wait("legacy conversation finished", (v) => v.run.endedAt);
  const upgraded = await until("legacy peer to relinquish idle ownership", async () => {
    const observed = await legacyRefresh();
    return observed.relayBuild === fixed.digest && observed.upgradeState === "ready" && observed;
  }, 30);
  assert.equal(upgraded.consent.relay.granted, true);
  assert.notEqual(await owner(fixed.digest), oldPid);
  step("separate v1-only supervisor refused replacement while busy and upgraded after completion");
}
