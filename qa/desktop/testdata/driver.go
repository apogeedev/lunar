//go:build darwin && desktop && fixture

// The entry point of the desktop checks (qa/desktop). It is no part of Lunar:
// run.mjs adds it to cmd/lunar with "go build -overlay", and only to the fixture
// app it builds for itself. It lives in testdata so that no other Go command
// compiles it.
//
// The app connects to the Unix socket named by LUNAR_QA_SOCKET, in a private
// temporary directory, and answers one JSON request per line. It runs scripts in
// the window's own WKWebView, as the page. If the other end goes away the app
// quits, so a killed check leaves no app behind.
package main

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa -framework WebKit
#include <stdlib.h>
#include <string.h>
#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <objc/runtime.h>

static WKWebView *qaFind(NSView *view) {
	if ([view isKindOfClass:[WKWebView class]]) return (WKWebView *)view;
	for (NSView *child in view.subviews) {
		WKWebView *found = qaFind(child);
		if (found) return found;
	}
	return nil;
}

// Shared by the waiting thread and WebKit, whichever of them ends last.
@interface LunarQACall : NSObject {
@public
	dispatch_semaphore_t done;
	NSString *script, *value, *error;
}
@end
@implementation LunarQACall
- (void)dealloc {
	[script release]; [value release]; [error release];
	dispatch_release(done);
	[super dealloc];
}
- (void)start {
	WKWebView *view = nil;
	for (NSWindow *window in NSApp.windows) {
		if ((view = qaFind(window.contentView))) break;
	}
	if (!view) {
		error = [@"no web view yet" retain];
		dispatch_semaphore_signal(done);
		return;
	}
	[view callAsyncJavaScript:script arguments:nil inFrame:nil inContentWorld:WKContentWorld.pageWorld
		completionHandler:^(id result, NSError *failure) {
			if (failure) {
				NSString *message = failure.userInfo[@"WKJavaScriptExceptionMessage"];
				error = [(message ?: failure.localizedDescription) copy];
			} else if ([result isKindOfClass:[NSString class]]) {
				value = [result copy];
			}
			dispatch_semaphore_signal(done);
		}];
}
@end

// Runs the body of an async function that returns a string. Never call it on the
// main thread. Gives the string or sets *failure; the caller frees both.
static char *qaEval(const char *script, double seconds, char **failure) {
	@autoreleasepool {
		LunarQACall *call = [[[LunarQACall alloc] init] autorelease];
		call->done = dispatch_semaphore_create(0);
		call->script = [[NSString alloc] initWithUTF8String:script];
		[call performSelectorOnMainThread:@selector(start) withObject:nil waitUntilDone:NO];
		if (dispatch_semaphore_wait(call->done, dispatch_time(DISPATCH_TIME_NOW, (int64_t)(seconds * NSEC_PER_SEC)))) {
			*failure = strdup("the script did not finish in time");
			return NULL;
		}
		if (call->error) {
			*failure = strdup(call->error.UTF8String);
			return NULL;
		}
		return strdup(call->value ? call->value.UTF8String : "null");
	}
}

static NSWindow *qaWindow(void) {
	for (NSWindow *window in NSApp.windows) {
		if (qaFind(window.contentView)) return window;
	}
	return nil;
}

// What AppKit says of the window, without asking the page. The caller frees it.
static char *qaState(void) {
	__block char *state = NULL;
	dispatch_sync(dispatch_get_main_queue(), ^{
		NSWindow *window = qaWindow();
		state = strdup([NSString stringWithFormat:@"{\"window\":%d,\"visible\":%d,\"key\":%d,\"miniaturized\":%d,\"active\":%d}",
			window != nil, window.visible, window.keyWindow, window.miniaturized, NSApp.active].UTF8String);
	});
	return state;
}

// Posts Command-W to this app's own event queue, so that it takes the way of a
// key press from the menu's key equivalent on. No other app can receive it.
static void qaCommandW(void) {
	dispatch_sync(dispatch_get_main_queue(), ^{
		[NSApp postEvent:[NSEvent keyEventWithType:NSEventTypeKeyDown location:NSZeroPoint
			modifierFlags:NSEventModifierFlagCommand timestamp:NSProcessInfo.processInfo.systemUptime
			windowNumber:qaWindow().windowNumber context:nil characters:@"w"
			charactersIgnoringModifiers:@"w" isARepeat:NO keyCode:13] atStart:NO];
	});
}

// Answers the folder panel on the window as choosing the folder at path would.
// False while there is no panel. A panel cannot be made to choose from outside
// its own UI, so its answer is replaced and its sheet ended with OK, which runs
// the app's completion handler.
static int qaChooseFolder(const char *path) {
	__block int chosen = 0;
	dispatch_sync(dispatch_get_main_queue(), ^{
		NSWindow *window = qaWindow();
		for (NSWindow *sheet in window.sheets) {
			if (![sheet isKindOfClass:[NSOpenPanel class]]) continue;
			NSArray *urls = @[ [NSURL fileURLWithPath:[NSString stringWithUTF8String:path] isDirectory:YES] ];
			class_replaceMethod(object_getClass(sheet), @selector(URLs),
				imp_implementationWithBlock(^NSArray *(id panel) { return urls; }), "@@:");
			[window endSheet:sheet returnCode:NSModalResponseOK];
			chosen = 1;
			break;
		}
	});
	return chosen;
}

// What the Quit menu item does.
static void qaQuit(void) {
	@autoreleasepool {
		[NSApp performSelectorOnMainThread:@selector(terminate:) withObject:nil waitUntilDone:NO];
	}
}
*/
import "C"

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"time"
	"unsafe"
)

func init() {
	// The executable is also the scripted agent, which inherits the variable.
	address := os.Getenv("LUNAR_QA_SOCKET")
	if address == "" || os.Getenv(fixtureEnv) != "" {
		return
	}
	conn, err := net.DialTimeout("unix", address, 5*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "qa driver:", err)
		os.Exit(1)
	}
	go qaServe(conn)
}

func qaServe(conn net.Conn) {
	out := json.NewEncoder(conn)
	_ = out.Encode(map[string]any{"pid": os.Getpid()})
	in := bufio.NewReader(conn)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			break
		}
		var request struct {
			ID      int     `json:"id"`
			Op      string  `json:"op"`
			Script  string  `json:"script"`
			Seconds float64 `json:"seconds"`
			Path    string  `json:"path"`
		}
		answer := map[string]any{}
		if err := json.Unmarshal(line, &request); err != nil {
			answer["error"] = err.Error()
		}
		answer["id"] = request.ID
		switch request.Op {
		case "eval":
			value, failure := qaEval(request.Script, request.Seconds)
			if failure != "" {
				answer["error"] = failure
			} else {
				answer["value"] = json.RawMessage(value)
			}
		case "environment":
			// Names only: values can be private.
			var names []string
			for _, entry := range os.Environ() {
				name, _, _ := strings.Cut(entry, "=")
				names = append(names, name)
			}
			answer["value"] = map[string]any{"names": names, "home": os.Getenv("HOME"), "path": os.Getenv("PATH")}
		case "window":
			state := C.qaState()
			answer["value"] = json.RawMessage(C.GoString(state))
			C.free(unsafe.Pointer(state))
		case "commandW":
			C.qaCommandW()
			answer["value"] = true
		case "chooseFolder":
			path := C.CString(request.Path)
			answer["value"] = C.qaChooseFolder(path) != 0
			C.free(unsafe.Pointer(path))
		case "quit":
			C.qaQuit()
			answer["value"] = true
		default:
			answer["error"] = "unknown request"
		}
		if out.Encode(answer) != nil {
			break
		}
	}
	// The checks are gone. Quit as a user would, but not for ever.
	C.qaQuit()
	time.Sleep(15 * time.Second)
	os.Exit(1)
}

func qaEval(script string, seconds float64) (value, failure string) {
	text := C.CString(script)
	defer C.free(unsafe.Pointer(text))
	var problem *C.char
	result := C.qaEval(text, C.double(seconds), &problem)
	if problem != nil {
		defer C.free(unsafe.Pointer(problem))
		return "", C.GoString(problem)
	}
	defer C.free(unsafe.Pointer(result))
	return C.GoString(result), ""
}
