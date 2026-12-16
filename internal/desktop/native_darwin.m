//go:build darwin && desktop

#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <objc/runtime.h>

#include "_cgo_export.h"
#include "native_darwin.h"

// A new window has no target frame. Go decides on all of it; see links.decide.
static void decidePolicy(id self, SEL cmd, WKWebView *view, WKNavigationAction *action,
                         void (^decide)(WKNavigationActionPolicy)) {
	const char *url = action.request.URL.absoluteString.UTF8String;
	WKFrameInfo *source = action.sourceFrame, *target = action.targetFrame;
	WKSecurityOrigin *from = source.securityOrigin;
	NSString *origin = [NSString stringWithFormat:@"%@://%@", from.protocol ?: @"", from.host ?: @""];
	if (from.port != 0) {
		origin = [origin stringByAppendingFormat:@":%ld", (long)from.port];
	}
	BOOL allow = url != NULL && lunarDecideNavigation((char *)url, (char *)origin.UTF8String,
		source.isMainFrame, target.isMainFrame, target == nil,
		action.navigationType == WKNavigationTypeLinkActivated);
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
