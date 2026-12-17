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

void lunarDismissFolderPanel(void *window) {
	for (NSWindow *sheet in [[((NSWindow *)window).sheets copy] autorelease]) {
		if ([sheet isKindOfClass:[NSOpenPanel class]]) {
			[(NSOpenPanel *)sheet cancel:nil];
		}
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

static NSAlert *quitAlert;

bool lunarAskQuitAnyway(const char *failure) {
	@autoreleasepool {
		[NSApp activateIgnoringOtherApps:YES];
		NSAlert *alert = [[[NSAlert alloc] init] autorelease];
		alert.alertStyle = NSAlertStyleWarning;
		alert.messageText = @"Some changes could not be saved";
		alert.informativeText = [NSString stringWithFormat:@"If you quit now, they may be lost. Agents go on either way.\n\n%@",
			[NSString stringWithUTF8String:failure] ?: @""];
		[alert addButtonWithTitle:@"Cancel"];
		[alert addButtonWithTitle:@"Quit Anyway"];
		quitAlert = alert;
		NSModalResponse answer = [alert runModal];
		quitAlert = nil;
		return answer != NSAlertFirstButtonReturn;
	}
}

// Not through the main dispatch queue: nothing else on it, such as scripts for
// the page, would run until terminate: returns.
static void onMainLoop(void (^block)(void)) {
	CFRunLoopPerformBlock(CFRunLoopGetMain(), kCFRunLoopCommonModes, block);
	CFRunLoopWakeUp(CFRunLoopGetMain());
}

void lunarQuit(void) {
	onMainLoop(^{
		if (quitAlert != nil) {
			[NSApp abortModal];
		} else {
			[NSApp terminate:nil];
		}
	});
}

void lunarStayAwake(void) {
	static id activity;
	if (activity == nil) {
		activity = [[[NSProcessInfo processInfo]
			beginActivityWithOptions:NSActivityUserInitiatedAllowingIdleSystemSleep
			reason:@"Following agents and delivering messages to them"] retain];
	}
}

static WKWebView *pageView(void) {
	for (NSWindow *window in NSApp.windows) {
		if ([window isKindOfClass:objc_getClass("WebviewWindow")]) {
			return [window valueForKey:@"webView"];
		}
	}
	return nil;
}

void lunarCallPage(const char *name, uintptr_t handle) {
	NSDictionary *arguments = @{@"name" : [NSString stringWithUTF8String:name]};
	onMainLoop(^{
		WKWebView *view = pageView();
		if (view == nil) {
			lunarPageAnswered(handle, NULL);
			return;
		}
		[view callAsyncJavaScript:@"await globalThis.lunarHost?.[name]()"
			arguments:arguments
			inFrame:nil
			inContentWorld:WKContentWorld.pageWorld
			completionHandler:^(id result, NSError *error) {
				// With the page's process gone there is nothing left to save.
				if (error == nil || error.code == WKErrorWebContentProcessTerminated) {
					lunarPageAnswered(handle, NULL);
					return;
				}
				NSString *message = error.userInfo[@"WKJavaScriptExceptionMessage"] ?: error.localizedDescription;
				lunarPageAnswered(handle, (char *)message.UTF8String);
			}];
	});
}
