//go:build darwin && desktop && fixture && fixturehidden

#import <Cocoa/Cocoa.h>
#import <objc/runtime.h>
#include <stdbool.h>
#include <stdio.h>

// The harness retains this append-only stderr evidence through process exit.
// A transient notification remains a failure even if a later snapshot is quiet.
static void violation(const char *event) {
	fprintf(stderr, "hidden fixture: %s\n", event);
}

static void (*orderWindow)(id, SEL, NSWindowOrderingMode, NSInteger);
static void orderOutOnly(id window, SEL cmd, NSWindowOrderingMode order, NSInteger relativeTo) {
	if (order != NSWindowOut) {
		violation("window order on screen requested");
		return;
	}
	orderWindow(window, cmd, order, relativeTo);
}

static BOOL (*setPolicy)(id, SEL, NSApplicationActivationPolicy);
static BOOL accessoryOnly(id app, SEL cmd, NSApplicationActivationPolicy policy) {
	if (policy != NSApplicationActivationPolicyAccessory) {
		violation("non-accessory activation policy requested");
		return NO;
	}
	NSApplication *application = app;
	if (application.activationPolicy == policy) {
		fprintf(stderr, "hidden fixture accessory policy confirmed\n");
		return YES;
	}
	BOOL applied = setPolicy(app, cmd, policy);
	if (applied && application.activationPolicy == policy) {
		fprintf(stderr, "hidden fixture accessory policy confirmed\n");
		return YES;
	}
	fprintf(stderr, "hidden fixture: could not apply accessory policy (current %ld)\n",
		(long)application.activationPolicy);
	return NO;
}

static IMP guard(Class cls, SEL selector, IMP replacement) {
	Method method = class_getInstanceMethod(cls, selector);
	return method ? method_setImplementation(method, replacement) : NULL;
}

static bool watchFixtureEvents(void) {
	NSNotificationCenter *center = NSNotificationCenter.defaultCenter;
	for (NSNotificationName event in @[NSApplicationWillBecomeActiveNotification, NSApplicationDidBecomeActiveNotification,
		NSWindowDidBecomeKeyNotification, NSWindowDidChangeOcclusionStateNotification]) {
		if (![center addObserverForName:event object:nil queue:nil usingBlock:^(NSNotification *note) {
			if ([note.name isEqualToString:NSWindowDidChangeOcclusionStateNotification] &&
				!([(NSWindow *)note.object occlusionState] & NSWindowOcclusionStateVisible)) return;
			violation(note.name.UTF8String);
		}]) return false;
	}
	if (![center addObserverForName:NSApplicationWillTerminateNotification object:nil queue:nil
		usingBlock:^(NSNotification *note) { fprintf(stderr, "hidden fixture terminated\n"); }]) return false;

	return true;
}

static bool installFixtureInterceptors(void) {
	orderWindow = (void *)guard(NSWindow.class, @selector(orderWindow:relativeTo:), (IMP)orderOutOnly);
	setPolicy = (void *)guard(NSApplication.class, @selector(setActivationPolicy:), (IMP)accessoryOnly);
	if (!orderWindow || !setPolicy) return false;

	// Wails' explicit activation, focus and show paths. Never forward these.
	if (!guard(NSApplication.class, @selector(activateIgnoringOtherApps:),
		imp_implementationWithBlock(^(id app, BOOL ignore) { violation("application activation requested"); })) ||
		!guard(NSWindow.class, @selector(makeKeyAndOrderFront:),
		imp_implementationWithBlock(^(id window, id sender) { violation("key and order front requested"); })) ||
		!guard(NSWindow.class, @selector(orderFront:),
		imp_implementationWithBlock(^(id window, id sender) { violation("order front requested"); })) ||
		!guard(NSAlert.class, @selector(runModal),
		imp_implementationWithBlock(^NSModalResponse(id alert) {
			violation("modal alert requested");
			return NSModalResponseAbort;
		})) ||
		!guard(NSWindow.class, @selector(orderFrontRegardless),
		imp_implementationWithBlock(^(id window) { violation("order front requested"); })) ||
		!guard(NSWindow.class, @selector(makeKeyWindow),
		imp_implementationWithBlock(^(id window) { violation("key window requested"); }))) {
		return false;
	}

	return true;
}

bool lunarPrepareHiddenFixture(void) {
	@autoreleasepool {
		NSString *identity = NSBundle.mainBundle.bundleIdentifier;
		NSString *prefix = @"io.github.apogeedev.lunar.fixture.qa-";
		if (![NSThread isMainThread] || NSApp != nil ||
			![[NSBundle.mainBundle objectForInfoDictionaryKey:@"LSUIElement"] boolValue] ||
			![identity hasPrefix:prefix] || identity.length == prefix.length) {
			return false;
		}

		if (!installFixtureInterceptors()) return false;

		if (!watchFixtureEvents()) return false;

		fprintf(stderr, "hidden fixture armed\n");
		return true;
	}
}
