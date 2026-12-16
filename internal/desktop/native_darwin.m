//go:build darwin && desktop

#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <objc/runtime.h>

#include "_cgo_export.h"
#include "native_darwin.h"

// Only the main frame may load, so no frames and, as those have no target
// frame, no new windows.
static void decidePolicy(id self, SEL cmd, WKWebView *view, WKNavigationAction *action,
                         void (^decide)(WKNavigationActionPolicy)) {
	const char *url = action.request.URL.absoluteString.UTF8String;
	BOOL allow = url != NULL && action.targetFrame != nil && action.targetFrame.isMainFrame &&
		lunarAllowNavigation((char *)url);
	decide(allow ? WKNavigationActionPolicyAllow : WKNavigationActionPolicyCancel);
}

// Wails sets its own navigation delegate, which has no policy and so allows
// everything, and offers no option for one. The method is added to that class.
bool lunarInstallNavigationGuard(void) {
	Class delegate = objc_getClass("WebviewWindowDelegate");
	// WebKit would prefer this variant to ours.
	SEL other = @selector(webView:decidePolicyForNavigationAction:preferences:decisionHandler:);
	if (delegate == Nil || class_getInstanceMethod(delegate, other) != NULL) {
		return false;
	}
	// Fails if a later Wails has a policy of its own.
	return class_addMethod(delegate, @selector(webView:decidePolicyForNavigationAction:decisionHandler:),
		(IMP)decidePolicy, "v@:@@@?");
}

static void (*appTerminate)(id, SEL, id);

// Asked to quit again while the first time still waits for the shutdown, AppKit
// would exit at once, with the stores open.
static void terminateOnce(id self, SEL cmd, id sender) {
	static BOOL asked = NO;
	if (asked) {
		return;
	}
	asked = YES;
	appTerminate(self, cmd, sender);
	asked = NO; // it was refused
}

void lunarInstallQuitGuard(void) {
	if (appTerminate == NULL) {
		Method method = class_getInstanceMethod([NSApplication class], @selector(terminate:));
		appTerminate = (void (*)(id, SEL, id))method_getImplementation(method);
		method_setImplementation(method, (IMP)terminateOnce);
	}
}

bool lunarIsMainThread(void) { return [NSThread isMainThread]; }

void lunarTurnMainLoop(double seconds) {
	@autoreleasepool {
		CFRunLoopRunInMode(kCFRunLoopDefaultMode, seconds, true);
	}
}

void lunarShowError(const char *title, const char *message) {
	NSString *heading = [NSString stringWithUTF8String:title];
	NSString *text = [NSString stringWithUTF8String:message];
	void (^show)(void) = ^{
		@autoreleasepool {
			[NSApplication sharedApplication];
			[NSApp setActivationPolicy:NSApplicationActivationPolicyRegular];
			[NSApp activateIgnoringOtherApps:YES];
			NSAlert *alert = [[[NSAlert alloc] init] autorelease];
			alert.alertStyle = NSAlertStyleCritical;
			alert.messageText = heading ?: @"Lunar";
			alert.informativeText = text ?: @"";
			[alert addButtonWithTitle:@"Quit"];
			[alert runModal];
		}
	};
	if ([NSThread isMainThread]) {
		show();
	} else {
		dispatch_sync(dispatch_get_main_queue(), show);
	}
}
