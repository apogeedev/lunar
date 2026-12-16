// The Mac app's version of cmd/lunar/web/platform.js.
export const host = "mac";

// Lets the app run scripts in this page, which Wails holds back until then.
window.webkit.messageHandlers.external.postMessage("wails:runtime:ready");
