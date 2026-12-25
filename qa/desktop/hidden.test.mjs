import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { existsSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";
import { buildMonitor, gradeHiddenExit, HiddenMonitor } from "./hidden-monitor.mjs";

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

test("workspace observation ignores other bundles and retains a fixture activation through shutdown", {
  skip: process.platform !== "darwin",
}, async (t) => {
  const dir = scratch(t);
  const binary = join(dir, "watch");
  const source = fileURLToPath(new URL("./testdata/watch-hidden-test.m", import.meta.url));
  await buildMonitor(source, binary);
  const id = `io.github.apogeedev.lunar.fixture.watch-test-${process.pid}`;
  for (const [activated, expectedStatus] of [[`${id}-other`, 0], [id, 1]]) {
    const result = spawnSync(binary, [id, activated], { input: "q", encoding: "utf8", timeout: 5000 });
    assert.equal(result.status, expectedStatus, result.error?.message ?? result.stderr);
    assert.equal(result.stdout, "ready\nfinished\n");
    assert.equal(result.stderr, expectedStatus ? "workspace activation for fixture PID 123\n" : "");
  }
});

test("AppKit intercepts forbidden calls and latches transient events without a window", {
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
static int orderOutCount = 0;
static void fakeOrder(id receiver, SEL selector, NSWindowOrderingMode order, NSInteger relativeTo) {
  if (order != NSWindowOut) abort();
  ++orderOutCount;
}
static void unexpectedCall(id receiver, SEL selector, ...) { abort(); }

int main(void) {
  @autoreleasepool {
    if (NSApp != nil || !watchFixtureEvents()) return 2;
    // Originals are inert or abort. No real window, app or alert is created.
    guard(NSWindow.class, @selector(orderWindow:relativeTo:), (IMP)fakeOrder);
    guard(NSApplication.class, @selector(setActivationPolicy:), (IMP)unexpectedCall);
    guard(NSApplication.class, @selector(activateIgnoringOtherApps:), (IMP)unexpectedCall);
    guard(NSAlert.class, @selector(runModal), (IMP)unexpectedCall);
    for (NSString *name in @[@"makeKeyAndOrderFront:", @"orderFront:", @"orderFrontRegardless", @"makeKeyWindow"]) {
      guard(NSWindow.class, NSSelectorFromString(name), (IMP)unexpectedCall);
    }
    if (!installFixtureInterceptors()) return 3;
    SEL selector = @selector(orderWindow:relativeTo:);
    void (*order)(id, SEL, NSWindowOrderingMode, NSInteger) = (void *)[NSWindow instanceMethodForSelector:selector];
    order(nil, selector, NSWindowAbove, 0);
    order(nil, selector, NSWindowBelow, 0);
    order(nil, selector, NSWindowOut, 0);
    if (orderOutCount != 1) return 4;
    selector = @selector(setActivationPolicy:);
    BOOL (*policy)(id, SEL, NSApplicationActivationPolicy) = (void *)[NSApplication instanceMethodForSelector:selector];
    if (policy(nil, selector, NSApplicationActivationPolicyRegular)) return 5;
    selector = @selector(activateIgnoringOtherApps:);
    ((void (*)(id, SEL, BOOL))[NSApplication instanceMethodForSelector:selector])(nil, selector, YES);
    for (NSString *name in @[@"makeKeyAndOrderFront:", @"orderFront:"]) {
      selector = NSSelectorFromString(name);
      ((void (*)(id, SEL, id))[NSWindow instanceMethodForSelector:selector])(nil, selector, nil);
    }
    for (NSString *name in @[@"orderFrontRegardless", @"makeKeyWindow"]) {
      selector = NSSelectorFromString(name);
      ((void (*)(id, SEL))[NSWindow instanceMethodForSelector:selector])(nil, selector);
    }
    selector = @selector(runModal);
    if (((NSModalResponse (*)(id, SEL))[NSAlert instanceMethodForSelector:selector])(nil, selector) != NSModalResponseAbort) return 6;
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
  assert.equal(result.status, 0, result.stderr || result.signal);
  const denials = result.stderr.split("\n").slice(0, 9);
  assert.deepEqual(denials, [
    "window order on screen requested", "window order on screen requested",
    "non-accessory activation policy requested", "application activation requested",
    "key and order front requested", "order front requested", "order front requested",
    "key window requested", "modal alert requested",
  ].map((action) => `hidden fixture: ${action}`));
  assert.match(result.stderr, /hidden fixture: NSApplicationWillBecomeActiveNotification/);
  assert.match(result.stderr, /hidden fixture: NSWindowDidBecomeKeyNotification/);
  assert.equal(result.stderr.match(/hidden fixture: NSWindowDidChangeOcclusionStateNotification/g)?.length, 1);
  const log = join(dir, "log");
  writeFileSync(log, armed + result.stderr + terminated);
  assert.throws(() => gradeHiddenExit({ code: 0 }, log, false), /hidden fixture failed/);
});

const root = fileURLToPath(new URL("../..", import.meta.url));

test("the overlaid hidden driver denies raw interactive requests", { skip: process.platform !== "darwin" }, (t) => {
  const overlay = join(scratch(t), "overlay.json");
  writeFileSync(overlay, JSON.stringify({ Replace: {
    [join(root, "cmd/lunar/qa_driver.go")]: join(root, "qa/desktop/testdata/driver.go"),
    [join(root, "cmd/lunar/qa_driver_hidden_test.go")]: join(root, "qa/desktop/testdata/driver_hidden_test.go"),
  } }));
  const result = spawnSync("go", ["test", "-count=1", "-v", "-run", "^TestHiddenDriverRejectsInteractiveRequests$",
    "-tags", "desktop,production,fixture,fixturehidden", "-overlay", overlay, "./cmd/lunar"], {
    cwd: root, encoding: "utf8", timeout: 120000, env: { ...process.env, LUNAR_QA_SOCKET: "" },
  });
  assert.equal(result.status, 0, result.error?.message ?? result.stderr + result.stdout);
  assert.match(result.stdout, /--- PASS: TestHiddenDriverRejectsInteractiveRequests/);
});

test("the hidden packager rejects absent, unprefixed and empty QA suffixes before setup", (t) => {
  const output = join(scratch(t), "Lunar.app");
  for (const suffix of [[], ["--id-suffix", "check1"], ["--id-suffix", "qa-"]]) {
    const result = spawnSync("bash", ["tools/app.sh", "--variant", "fixture-hidden", ...suffix, "-o", output], {
      cwd: root, encoding: "utf8", timeout: 5000,
    });
    assert.equal(result.status, 1, result.stderr);
    assert.match(result.stderr, /needs a unique --id-suffix starting with qa-/);
    assert.ok(!existsSync(output));
  }
});
