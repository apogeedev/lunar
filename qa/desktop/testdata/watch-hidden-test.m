// Drive the real workspace observer with in-process notifications.
// This never launches or activates an app.
#import <Cocoa/Cocoa.h>

#define main watchHidden
#include "watch-hidden.m"
#undef main

@interface ActivationSample : NSObject
@property(copy) NSString *bundleIdentifier;
@property pid_t processIdentifier;
@end

@implementation ActivationSample
@end

int main(int argc, const char *argv[]) {
	if (argc != 3) return 2;
	@autoreleasepool {
		NSString *identity = [NSString stringWithUTF8String:argv[2]];
		dispatch_async(dispatch_get_main_queue(), ^{
			ActivationSample *sample = [ActivationSample new];
			sample.processIdentifier = 123;
			sample.bundleIdentifier = identity;
			[NSWorkspace.sharedWorkspace.notificationCenter
				postNotificationName:NSWorkspaceDidActivateApplicationNotification
				object:nil userInfo:@{NSWorkspaceApplicationKey: sample}];
			[sample release];
		});
		return watchHidden(2, argv);
	}
}
