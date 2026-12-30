//go:build darwin && desktop

#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <UserNotifications/UserNotifications.h>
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

void lunarScheduleRestart(uintptr_t handle) {
	onMainLoop(^{ lunarRestartOnMain(handle); });
}

void lunarTerminateNow(void) { [NSApp terminate:nil]; }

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

void lunarCallPage(const char *name, uintptr_t handle) { lunarCallPageWith(name, "[]", false, handle); }

void lunarCallPageWith(const char *name, const char *args, bool required, uintptr_t handle) {
	NSDictionary *arguments = @{
		@"name" : [NSString stringWithUTF8String:name],
		@"args" : [NSString stringWithUTF8String:args],
		@"required" : @(required),
	};
	onMainLoop(^{
		WKWebView *view = pageView();
		if (view == nil) {
			lunarPageAnswered(handle, required ? "lunar:not-ready" : NULL);
			return;
		}
		[view callAsyncJavaScript:@"if (!globalThis.lunarHost) { if (required) throw new Error('lunar:not-ready'); return; }"
		                           "if (required && typeof globalThis.lunarHost[name] !== 'function') throw new Error('lunar:not-ready');"
		                           "await globalThis.lunarHost[name]?.(...JSON.parse(args))"
			arguments:arguments
			inFrame:nil
			inContentWorld:WKContentWorld.pageWorld
			completionHandler:^(id result, NSError *error) {
				// With the page's process gone there is nothing left to save.
				if (error == nil || error.code == WKErrorWebContentProcessTerminated && !required) {
					lunarPageAnswered(handle, NULL);
					return;
				}
				NSString *message = error.userInfo[@"WKJavaScriptExceptionMessage"] ?: error.localizedDescription;
				if (error.code == WKErrorWebContentProcessTerminated) {
					message = @"lunar:not-ready";
				}
				lunarPageAnswered(handle, (char *)message.UTF8String);
			}];
	});
}

// --- Notifications ---

@interface LunarNotificationDelegate : NSObject <UNUserNotificationCenterDelegate>
@end

@implementation LunarNotificationDelegate
// Lunar decides itself whether the person is looking; what it sends is shown,
// also while it is the active app with its window closed.
- (void)userNotificationCenter:(UNUserNotificationCenter *)center
       willPresentNotification:(UNNotification *)notification
         withCompletionHandler:(void (^)(UNNotificationPresentationOptions))done {
	done(UNNotificationPresentationOptionBanner | UNNotificationPresentationOptionList | UNNotificationPresentationOptionSound);
}

- (void)userNotificationCenter:(UNUserNotificationCenter *)center
didReceiveNotificationResponse:(UNNotificationResponse *)response
         withCompletionHandler:(void (^)(void))done {
	if ([response.actionIdentifier isEqualToString:UNNotificationDefaultActionIdentifier]) {
		NSDictionary *info = response.notification.request.content.userInfo;
		id profile = info[@"profile"], card = info[@"card"], run = info[@"run"];
		// One of an earlier build has no profile: Go decides what that opens.
		if (![profile isKindOfClass:[NSString class]]) {
			profile = @"";
		}
		if ([card isKindOfClass:[NSString class]] && [run isKindOfClass:[NSString class]]) {
			lunarProfileNotificationClicked((char *)[profile UTF8String], (char *)[card UTF8String], (char *)[run UTF8String]);
		}
	}
	done();
}
@end

bool lunarNotificationsSupported(void) {
	return NSBundle.mainBundle.bundleIdentifier != nil && NSClassFromString(@"UNUserNotificationCenter") != Nil;
}

void lunarInstallNotificationDelegate(void) {
	static LunarNotificationDelegate *delegate;
	if (delegate == nil && lunarNotificationsSupported()) {
		delegate = [[LunarNotificationDelegate alloc] init];
		UNUserNotificationCenter.currentNotificationCenter.delegate = delegate;
	}
}

static int permissionOf(UNAuthorizationStatus status) {
	switch (status) {
	case UNAuthorizationStatusNotDetermined:
		return 0;
	case UNAuthorizationStatusDenied:
		return 2;
	default: // authorized, provisional
		return 1;
	}
}

void lunarNotificationPermission(uintptr_t handle) {
	[UNUserNotificationCenter.currentNotificationCenter getNotificationSettingsWithCompletionHandler:^(UNNotificationSettings *settings) {
		lunarNotificationAnswered(handle, permissionOf(settings.authorizationStatus), NULL);
	}];
}

void lunarRequestNotifications(uintptr_t handle) {
	UNUserNotificationCenter *center = UNUserNotificationCenter.currentNotificationCenter;
	[center requestAuthorizationWithOptions:UNAuthorizationOptionAlert | UNAuthorizationOptionSound
		completionHandler:^(BOOL granted, NSError *failure) {
			NSString *message = [failure.localizedDescription copy];
			[center getNotificationSettingsWithCompletionHandler:^(UNNotificationSettings *settings) {
				int permission = permissionOf(settings.authorizationStatus);
				// A failure that decided nothing is reported.
				lunarNotificationAnswered(handle, permission, permission == 0 && message != nil ? (char *)message.UTF8String : NULL);
				[message release];
			}];
		}];
}

void lunarDeliverNotification(const char *identifier, const char *title, const char *subtitle, const char *body,
                              const char *profile, const char *card, const char *run, uintptr_t handle) {
	@autoreleasepool {
		// The identifier names the profile and the run, so a notification replaces
		// only the earlier one of the same run of the same profile.
		NSString *ident = [NSString stringWithUTF8String:identifier];
		UNMutableNotificationContent *content = [[[UNMutableNotificationContent alloc] init] autorelease];
		content.title = [NSString stringWithUTF8String:title] ?: @"";
		content.subtitle = [NSString stringWithUTF8String:subtitle] ?: @"";
		content.body = [NSString stringWithUTF8String:body] ?: @"";
		content.sound = UNNotificationSound.defaultSound;
		// The profile's stable ID, never its name or a path: what a click opens is
		// looked up in that profile only.
		content.userInfo = @{
			@"profile" : [NSString stringWithUTF8String:profile] ?: @"",
			@"card" : [NSString stringWithUTF8String:card] ?: @"",
			@"run" : [NSString stringWithUTF8String:run] ?: @"",
		};
		UNUserNotificationCenter *center = UNUserNotificationCenter.currentNotificationCenter;
		// The earlier one of the run goes, so that this one alerts again.
		[center removeDeliveredNotificationsWithIdentifiers:@[ ident ]];
		UNNotificationRequest *request = [UNNotificationRequest requestWithIdentifier:ident content:content trigger:nil];
		[center addNotificationRequest:request withCompletionHandler:^(NSError *failure) {
			lunarNotificationAnswered(handle, 1, failure != nil ? (char *)failure.localizedDescription.UTF8String : NULL);
		}];
	}
}

// ofProfile says whether a notification's payload is of the profile: it names
// the profile, or, as an earlier build sent it, its card starts with the
// profile's ID and a colon.
static BOOL ofProfile(NSDictionary *info, NSString *want) {
	id profile = info[@"profile"], card = info[@"card"];
	if ([profile isKindOfClass:[NSString class]] && [profile length] > 0) {
		return [profile isEqualToString:want];
	}
	return [card isKindOfClass:[NSString class]] && [card hasPrefix:[want stringByAppendingString:@":"]];
}

// lunarWithdrawNotifications removes the notifications, delivered or still
// pending, of one profile, and of no other.
void lunarWithdrawNotifications(const char *profile) {
	@autoreleasepool {
		if (!NSBundle.mainBundle.bundleIdentifier) {
			return;
		}
		NSString *want = [NSString stringWithUTF8String:profile];
		if (want.length == 0) {
			return;
		}
		UNUserNotificationCenter *center = UNUserNotificationCenter.currentNotificationCenter;
		[center getDeliveredNotificationsWithCompletionHandler:^(NSArray<UNNotification *> *list) {
			NSMutableArray *ids = [NSMutableArray array];
			for (UNNotification *n in list) {
				if (ofProfile(n.request.content.userInfo, want)) {
					[ids addObject:n.request.identifier];
				}
			}
			[center removeDeliveredNotificationsWithIdentifiers:ids];
		}];
		[center getPendingNotificationRequestsWithCompletionHandler:^(NSArray<UNNotificationRequest *> *list) {
			NSMutableArray *ids = [NSMutableArray array];
			for (UNNotificationRequest *r in list) {
				if (ofProfile(r.content.userInfo, want)) {
					[ids addObject:r.identifier];
				}
			}
			[center removePendingNotificationRequestsWithIdentifiers:ids];
		}];
	}
}

void lunarAskForeground(uintptr_t handle) {
	onMainLoop(^{
		BOOL front = NO;
		if (NSApp.isActive) {
			for (NSWindow *window in NSApp.windows) {
				if ([window isKindOfClass:objc_getClass("WebviewWindow")] && window.isVisible && !window.isMiniaturized
					&& (window.occlusionState & NSWindowOcclusionStateVisible)) {
					front = YES;
				}
			}
		}
		lunarForegroundAnswered(handle, front);
	});
}
