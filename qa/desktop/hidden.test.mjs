import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";
import { gradeHiddenExit, HiddenMonitor } from "./hidden-monitor.mjs";

function scratch(t) {
  const dir = mkdtempSync(join(tmpdir(), "lunar-hidden-test-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  return dir;
}

const armed = "hidden fixture armed\n";
const terminated = "hidden fixture accessory policy confirmed\nhidden fixture terminated\n";
const startupFailure = "lunar: LUNAR_DESKTOP_ROOT: invalid root\nhidden fixture: Lunar could not start\n";

test("exit grading requires safeguards, clean termination and the exact controlled failure", (t) => {
  const log = join(scratch(t), "log");
  const grade = (output, code = 0, failure = false, signal) => {
    writeFileSync(log, output);
    gradeHiddenExit({ code, signal }, log, failure);
  };
  grade(armed + terminated);
  grade(armed + startupFailure, 1, true);
  assert.throws(() => grade(terminated), /without proof/);
  assert.throws(() => grade(armed), /failed/);
  assert.throws(() => grade(armed + terminated, 0, false, "SIGKILL"), /without proof/);
  assert.throws(() => grade(armed + startupFailure, 1), /failed/);
  assert.throws(() => grade(armed + startupFailure + "hidden fixture: NSApplicationDidBecomeActiveNotification\n", 1, true), /failed/);
  assert.throws(() => grade(armed + "hidden fixture: save before quitting failed\n" + terminated), /failed/);
});

test("the observer must arm and finish, and a transient activation fails the run", async (t) => {
  const script = join(scratch(t), "watch");
  const monitor = (body) => {
    writeFileSync(script, `#!/bin/sh\n${body}\n`, { mode: 0o700 });
    return new HiddenMonitor(script, "fixture");
  };
  const clean = monitor("echo ready; read -r command; test \"$command\" = q; echo finished");
  await clean.ready();
  await clean.finish();
  const activation = monitor("echo ready; read -r command; echo 'workspace activation for fixture PID 1' >&2; echo finished; exit 1");
  await activation.ready();
  await assert.rejects(activation.finish(), /workspace activation/);
  const missing = monitor("exit 2");
  await assert.rejects(missing.ready(), /failed to arm/);
  await assert.rejects(missing.finish(), /failed/);
});

test("AppKit activation and key-window notifications latch without a real window", {
  skip: process.platform !== "darwin",
}, (t) => {
  const dir = scratch(t);
  const binary = join(dir, "inject");
  const native = fileURLToPath(new URL("../../internal/desktop/", import.meta.url));
  execFileSync("/usr/bin/xcrun", ["clang", "-x", "objective-c", "-I", native, "-framework", "Cocoa", "-o", binary, "-"], {
    timeout: 30000,
    input: `
#include "fixture_hidden_darwin.m"
@interface OcclusionSample : NSObject
@property NSWindowOcclusionState occlusionState;
@end
@implementation OcclusionSample
@end
int main(void) {
  @autoreleasepool {
    if (!watchFixtureEvents() || NSApp != nil) return 2;
    NSNotificationCenter *center = NSNotificationCenter.defaultCenter;
    [center postNotificationName:NSApplicationWillBecomeActiveNotification object:nil];
    [center postNotificationName:NSApplicationDidResignActiveNotification object:nil];
    [center postNotificationName:NSWindowDidBecomeKeyNotification object:nil];
    [center postNotificationName:NSWindowDidResignKeyNotification object:nil];
    OcclusionSample *sample = [OcclusionSample new];
    sample.occlusionState = NSWindowOcclusionStateVisible;
    [center postNotificationName:NSWindowDidChangeOcclusionStateNotification object:sample];
    sample.occlusionState = 0;
    [center postNotificationName:NSWindowDidChangeOcclusionStateNotification object:sample];
    [sample release];
  }
}`,
  });
  const result = spawnSync(binary, { encoding: "utf8", timeout: 5000 });
  assert.equal(result.status, 0);
  assert.match(result.stderr, /hidden fixture: NSApplicationWillBecomeActiveNotification/);
  assert.match(result.stderr, /hidden fixture: NSWindowDidBecomeKeyNotification/);
  assert.equal(result.stderr.match(/hidden fixture: NSWindowDidChangeOcclusionStateNotification/g)?.length, 1);
  const log = join(dir, "log");
  writeFileSync(log, armed + result.stderr + terminated);
  assert.throws(() => gradeHiddenExit({ code: 0 }, log, false), /hidden fixture failed/);
});
