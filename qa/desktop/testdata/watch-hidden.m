// A separate, non-AppKit-app process observes LaunchServices activation from
// before fixture start until after exit. It never activates or talks to an app.
#import <Cocoa/Cocoa.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <unistd.h>

int main(int argc, const char *argv[]) {
	if (argc != 2 || fcntl(STDIN_FILENO, F_SETFL, O_NONBLOCK) < 0) return 2;
	@autoreleasepool {
		NSString *bundleID = [NSString stringWithUTF8String:argv[1]];
		NSWorkspace *workspace = NSWorkspace.sharedWorkspace;
		NSNotificationCenter *center = workspace.notificationCenter;
		__block BOOL violation = NO;
		void (^inspect)(NSRunningApplication *) = ^(NSRunningApplication *app) {
			if ([app.bundleIdentifier isEqualToString:bundleID]) {
				violation = YES;
				fprintf(stderr, "workspace activation for fixture PID %d\n", app.processIdentifier);
			}
		};
		id observer = [center addObserverForName:NSWorkspaceDidActivateApplicationNotification object:nil
			queue:NSOperationQueue.mainQueue usingBlock:^(NSNotification *note) {
				inspect(note.userInfo[NSWorkspaceApplicationKey]);
			}];
		if (!observer || [NSRunningApplication runningApplicationsWithBundleIdentifier:bundleID].count) return 2;
		inspect(workspace.frontmostApplication);
		puts("ready");
		fflush(stdout);

		for (;;) {
			@autoreleasepool {
				[NSRunLoop.currentRunLoop runUntilDate:[NSDate dateWithTimeIntervalSinceNow:0.05]];
				char command;
				ssize_t count = read(STDIN_FILENO, &command, 1);
				if (count == 1 && command == 'q') break;
				if (count >= 0 || (errno != EAGAIN && errno != EINTR)) return 2;
			}
		}
		// Allow queued workspace notifications to arrive after the child exits.
		[NSRunLoop.currentRunLoop runUntilDate:[NSDate dateWithTimeIntervalSinceNow:0.25]];
		inspect(workspace.frontmostApplication);
		[center removeObserver:observer];
		if ([NSRunningApplication runningApplicationsWithBundleIdentifier:bundleID].count) {
			fprintf(stderr, "fixture is still registered with the workspace\n");
			return 2;
		}
		puts("finished");
		return violation ? 1 : 0;
	}
}
