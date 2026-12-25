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

// Posts a key press, down and up, to this app's own event queue, so that it takes
// the way of one from the keyboard on: the menu's key equivalents, then the key
// window and WebKit. No other app can receive it. mods: 1 Command, 2 Shift, 4
// Option.
static void qaKey(const char *characters, unsigned short keyCode, int mods) {
	NSString *chars = [NSString stringWithUTF8String:characters];
	NSEventModifierFlags flags = (mods & 1 ? NSEventModifierFlagCommand : 0) | (mods & 2 ? NSEventModifierFlagShift : 0) | (mods & 4 ? NSEventModifierFlagOption : 0);
	if (keyCode >= 123 && keyCode <= 126) flags |= NSEventModifierFlagFunction | NSEventModifierFlagNumericPad;
	dispatch_sync(dispatch_get_main_queue(), ^{
		NSInteger number = qaWindow().windowNumber;
		NSTimeInterval now = NSProcessInfo.processInfo.systemUptime;
		[NSApp postEvent:[NSEvent keyEventWithType:NSEventTypeKeyDown location:NSZeroPoint modifierFlags:flags timestamp:now
			windowNumber:number context:nil characters:chars charactersIgnoringModifiers:chars isARepeat:NO keyCode:keyCode] atStart:NO];
		[NSApp postEvent:[NSEvent keyEventWithType:NSEventTypeKeyUp location:NSZeroPoint modifierFlags:flags timestamp:now
			windowNumber:number context:nil characters:chars charactersIgnoringModifiers:chars isARepeat:NO keyCode:keyCode] atStart:NO];
	});
}

// Answers the folder panel on the window as choosing the folder at path would,
// or as Cancel would when path is NULL. False while there is no panel. A panel
// cannot be made to choose from outside its own UI, so its answer is replaced and
// its sheet ended with OK, which runs the app's completion handler.
static int qaChooseFolder(const char *path) {
	__block int chosen = 0;
	dispatch_sync(dispatch_get_main_queue(), ^{
		NSWindow *window = qaWindow();
		for (NSWindow *sheet in window.sheets) {
			if (![sheet isKindOfClass:[NSOpenPanel class]]) continue;
			if (path == NULL) {
				[window endSheet:sheet returnCode:NSModalResponseCancel];
				chosen = 1;
				break;
			}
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

// Returns -1 if Wails has not installed an application menu.
static int qaMenuItems(void) {
	__block int count;
	dispatch_sync(dispatch_get_main_queue(), ^{
		count = NSApp.mainMenu ? (int)NSApp.mainMenu.numberOfItems : -1;
	});
	return count;
}

// How many folder panels are attached to the window.
static int qaPanels(void) {
	__block int count = 0;
	dispatch_sync(dispatch_get_main_queue(), ^{
		for (NSWindow *sheet in qaWindow().sheets) {
			if ([sheet isKindOfClass:[NSOpenPanel class]]) count++;
		}
	});
	return count;
}

static void qaCollect(NSView *view, NSMutableArray *texts) {
	if ([view isKindOfClass:[NSTextField class]] && ((NSTextField *)view).stringValue.length) [texts addObject:((NSTextField *)view).stringValue];
	for (NSView *child in view.subviews) qaCollect(child, texts);
}

// The text of the app's modal alert, or NULL if none shows. With button > 0 the
// alert is then answered as a click on that button, counted from 1, would.
// The caller frees the text.
static char *qaAlert(int button) {
	__block char *text = NULL;
	dispatch_sync(dispatch_get_main_queue(), ^{
		NSWindow *modal = NSApp.modalWindow;
		if (modal == nil) return;
		NSMutableArray *texts = [NSMutableArray array];
		qaCollect(modal.contentView, texts);
		text = strdup([texts componentsJoinedByString:@"\n"].UTF8String);
		if (button > 0) [NSApp stopModalWithCode:NSAlertFirstButtonReturn + button - 1];
	});
	return text;
}

// What a click on a delivered notification reports, from internal/desktop: one
// that names its profile, and one of an earlier build that names none.
extern void lunarProfileNotificationClicked(char *profile, char *card, char *run);
extern void lunarNotificationClicked(char *card, char *run);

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

	"github.com/apogeedev/lunar/internal/desktop"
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
	qaDriverConnected = true
	go qaServe(conn)
}

func qaServe(conn net.Conn) {
	qaRequests(conn)
	// The checks are gone. Quit as a user would, but not for ever.
	C.qaQuit()
	time.Sleep(15 * time.Second)
	os.Exit(1)
}

func qaRequests(conn net.Conn) {
	out := json.NewEncoder(conn)
	_ = out.Encode(map[string]any{"pid": os.Getpid()})
	in := bufio.NewReader(conn)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			break
		}
		var request struct {
			Argument json.RawMessage `json:"argument"`
			ID       int             `json:"id"`
			Op       string          `json:"op"`
			Step     string          `json:"step"`
			Script   string          `json:"script"`
			Seconds  float64         `json:"seconds"`
			Path     string          `json:"path"`
			Key      string          `json:"key"`
			Code     int             `json:"code"`
			Mods     int             `json:"mods"`
			Button   int             `json:"button"`
			Card     string          `json:"card"`
			Run      string          `json:"run"`
			Profile  string          `json:"profile"`
		}
		answer := map[string]any{}
		if err := json.Unmarshal(line, &request); err != nil {
			if out.Encode(map[string]any{"error": err.Error()}) != nil {
				break
			}
			continue
		}
		answer["id"] = request.ID
		if desktop.HiddenFixture {
			switch request.Op {
			case "probe", "window", "panels", "quit", "environment":
			default:
				answer["error"] = "operation forbidden in a hidden fixture"
				// Clear Op so no interactive operation can run.
				request.Op = ""
			}
		}
		switch request.Op {
		case "probe":
			if desktop.HiddenFixture && request.Step == "menuItems" {
				answer["value"] = int(C.qaMenuItems())
				break
			}
			script, ok := hiddenProbeScripts[request.Step]
			if !desktop.HiddenFixture || !ok {
				answer["error"] = "unknown hidden probe step"
				break
			}
			argument := request.Argument
			if len(argument) == 0 {
				argument = json.RawMessage("null")
			}
			seconds := 10.0
			if request.Step == "deadline" {
				seconds = 3
			}
			encoded, _ := json.Marshal(string(argument))
			value, failure := qaEval("const arg = JSON.parse("+string(encoded)+");\n"+script, seconds)
			if failure != "" {
				answer["error"] = failure
			} else {
				answer["value"] = json.RawMessage(value)
			}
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
		case "key":
			chars := C.CString(request.Key)
			C.qaKey(chars, C.ushort(request.Code), C.int(request.Mods))
			C.free(unsafe.Pointer(chars))
			answer["value"] = true
		case "chooseFolder":
			path := C.CString(request.Path)
			answer["value"] = C.qaChooseFolder(path) != 0
			C.free(unsafe.Pointer(path))
		case "cancelFolder":
			answer["value"] = C.qaChooseFolder(nil) != 0
		case "panels":
			answer["value"] = int(C.qaPanels())
		case "alert":
			text := C.qaAlert(C.int(request.Button))
			if text == nil {
				answer["value"] = nil
			} else {
				answer["value"] = C.GoString(text)
				C.free(unsafe.Pointer(text))
			}
		case "notificationClick":
			// What the notification delegate reports for a click on one. Without
			// a profile it is one of an earlier build.
			card, run := C.CString(request.Card), C.CString(request.Run)
			if request.Profile != "" {
				profile := C.CString(request.Profile)
				C.lunarProfileNotificationClicked(profile, card, run)
				C.free(unsafe.Pointer(profile))
			} else {
				C.lunarNotificationClicked(card, run)
			}
			C.free(unsafe.Pointer(card))
			C.free(unsafe.Pointer(run))
			answer["value"] = true
		case "quit":
			C.qaQuit()
			answer["value"] = true
		default:
			if answer["error"] == nil {
				answer["error"] = "unknown request"
			}
		}
		if out.Encode(answer) != nil {
			break
		}
	}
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

// Fixed page scripts keep the hidden fixture away from navigation, external
// processes and HTML controls that can open a native panel.
var hiddenProbeScripts = map[string]string{
	"ready": `return JSON.stringify({
		ready: Boolean(window.lunarHost && document.querySelector('#totals')?.textContent.includes('0 projects')),
		href: location.href, secure: isSecureContext, visibility: document.visibilityState,
		webKit: Boolean(window.webkit?.messageHandlers),
	});`,
	"overview": `return JSON.stringify({
		board: Boolean(document.querySelector('section.lane[aria-label="Unassigned"]')),
		bound: document.documentElement.dataset.profileReady === "true" &&
			Boolean(document.querySelector('meta[name="lunar-binding"]')?.content),
		version: document.querySelector("#build-version")?.textContent,
		platform: (await import("/platform.js")).host,
		chrome: Boolean(window.chrome),
	});`,
	"captureErrors": `const errors = window.qaErrors = [];
		const report = console.error;
		console.error = (...args) => { errors.push(args.map(String).join(" ")); report(...args); };
		window.addEventListener("error", (event) => errors.push(String(event.message)));
		window.addEventListener("unhandledrejection", (event) => errors.push(String(event.reason)));
		return JSON.stringify(true);`,
	"errors": `return JSON.stringify(window.qaErrors);`,
	"uuids":  `return JSON.stringify(Array.from({ length: 50 }, () => crypto.randomUUID()));`,
	"locks": `let release, taken;
		const order = [];
		const held = new Promise((ok) => { release = ok; });
		const granted = new Promise((ok) => { taken = ok; });
		const first = navigator.locks.request("qa", async () => { order.push("first"); taken(); await held; order.push("released"); });
		await granted;
		const refused = await navigator.locks.request("qa", { ifAvailable: true }, (lock) => lock === null);
		const second = navigator.locks.request("qa", () => { order.push("second"); });
		const during = await navigator.locks.query();
		release();
		await Promise.all([first, second]);
		const after = await navigator.locks.query();
		const named = (list) => list.filter((lock) => lock.name === "qa").length;
		return JSON.stringify({ refused, order: order.join(), during: [named(during.held), named(during.pending)].join(), after: named(after.held) });`,
	"request": `const {method, path, body, headers, binding} = arg;
		const allowed = {
			GET: /^\/api\/(settings|runtimes|session|runs|board|cards\/[a-zA-Z0-9_-]+|runs\/[a-zA-Z0-9_-]+\/interaction)$/,
			POST: /^\/api\/(projects|cards|cards\/[a-zA-Z0-9_-]+\/run)$/,
			PUT: /^\/api\/settings\/permission-mode$/,
			DELETE: /^\/api\/projects\/[a-zA-Z0-9_-]+$/,
		};
		if (!Object.hasOwn(allowed, method) || typeof path !== "string" || !allowed[method].test(path) || /\s/.test(path)) {
			throw new Error("request forbidden in a hidden fixture");
		}
		if (method === "POST" && path.endsWith("/run") &&
			(body?.runtime !== "claude" || body?.model !== "claude-fixture-1" || body?.key !== "failure-probe" ||
				!Number.isSafeInteger(body?.folderId) || typeof body?.prompt !== "string" ||
				Object.keys(body).length !== 5)) {
			throw new Error("only the local fixture agent is allowed");
		}
		const own = document.querySelector('meta[name="lunar-binding"]')?.content;
		const sent = binding === undefined ? own : binding;
		const response = await fetch(path, {
			method, redirect: "error",
			headers: { ...(sent ? { "X-Lunar-Binding": sent } : {}), ...headers },
			body: body === undefined ? undefined : JSON.stringify(body),
		});
		const text = await response.text();
		let parsed = text;
		try { parsed = JSON.parse(text); } catch {}
		return JSON.stringify({status: response.status, body: parsed});`,
	"deadline": `window.qaDeadlineStarted = location.protocol === "wails:" && Boolean(window.webkit?.messageHandlers);
		await new Promise((resolve) => setTimeout(resolve, 30000));
		return JSON.stringify(true);`,
	"deadlineStarted": `return JSON.stringify(window.qaDeadlineStarted === true);`,

	"read": `const response = await fetch('/api/settings', {
		headers: {'X-Lunar-Binding': document.querySelector('meta[name=lunar-binding]').content},
	});
	return JSON.stringify({status: response.status, mode: (await response.json()).permissionMode});`,
	"write": `const response = await fetch('/api/settings/permission-mode', {
		method: 'PUT', headers: {'X-Lunar-Binding': document.querySelector('meta[name=lunar-binding]').content},
		body: JSON.stringify({mode: 'yolo'}),
	});
	localStorage.setItem('lunar.hidden-probe', 'stored');
	return JSON.stringify(response.status);`,
	"storage": `return JSON.stringify(localStorage.getItem('lunar.hidden-probe'));`,
	"armTimer": `const started = performance.now();
	performance.clearResourceTimings();
	setTimeout(() => { window.qaTimer = Math.round(performance.now() - started); }, 100);
	return JSON.stringify(true);`,
	"timer": `return JSON.stringify({
		delayMs: window.qaTimer ?? null,
		boardReads: performance.getEntriesByType('resource').filter(({name}) => new URL(name).pathname === '/api/board').length,
		visibility: document.visibilityState,
	});`,
}
