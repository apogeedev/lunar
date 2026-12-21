export function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attrs)) node.setAttribute(name, value);
  node.append(...children);
  return node;
}

// A stroked icon of a 16-unit box, from path data.
export function icon(path, size, width, attrs = {}) {
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  const all = { viewBox: "0 0 16 16", width: size, height: size, fill: "none", stroke: "currentColor", "stroke-width": width, "aria-hidden": "true", ...attrs };
  for (const [name, value] of Object.entries(all)) svg.setAttribute(name, value);
  const line = document.createElementNS(svg.namespaceURI, "path");
  line.setAttribute("d", path);
  svg.append(line);
  return svg;
}

export const ARROW = "M6 4l4 4-4 4";

export function button(text, attrs, onClick) {
  const node = el("button", { type: "button", ...attrs }, text);
  node.addEventListener("click", onClick);
  return node;
}

// A streamed message may replace its links while a modal has the keyboard.
export function linkFocus(link, fallback) {
  const row = link.closest("article, .decision");
  const matching = () => [...row?.querySelectorAll(".file-link") ?? []].filter((other) => other.title === link.title);
  const index = matching().indexOf(link);
  return () => {
    const target = link.isConnected ? link : matching()[index];
    (target?.checkVisibility() ? target : fallback).focus({ preventScroll: true });
  };
}

// Pointer clicks the browser counts as one double click share a sequence. A click
// made with the keyboard has none.
let sequence = null;
let current = null; // the last click or dialog close, and the sequence behind it
const closers = new WeakMap(); // by dialog, the sequence that closed it
addEventListener("click", (event) => {
  if (event.detail === 0) sequence = null;
  else if (event.detail === 1 || !sequence) sequence = {};
  current = { event, sequence };
}, true);
addEventListener("close", (event) => { current = { event, sequence: closers.get(event.target) ?? null }; }, true);

// The pointer clicks being handled right now, directly or through the close of a
// dialog, or null. What opens a dialog after waiting has to ask before it waits.
export const clickSequence = () => current && current.event.eventPhase !== Event.NONE ? current.sequence : null;

// Lets a click outside a modal dismiss it as Escape does, through a `cancel`
// event that its guards can prevent. Both the press and the release have to be
// outside, so selecting text past the edge keeps it open. `heldOpen` says whether
// such a click is to be ignored, and is asked at both, as a key can change the
// answer in between. `opener` is the clickSequence() that opened the dialog: the
// rest of it does not close it.
export function dismissOutside(dialog, { heldOpen = () => false, opener = clickSequence() } = {}) {
  let pressed = false;
  // The dialog is also the target of clicks on its own padding.
  const outside = (event) => {
    if (event.target !== dialog) return false;
    const box = dialog.getBoundingClientRect();
    return event.clientX < box.left || event.clientX >= box.right || event.clientY < box.top || event.clientY >= box.bottom;
  };
  // An open menu takes the click. The press closes it, so the release alone
  // would not tell.
  const ignored = () => dialog.querySelector(":popover-open") !== null || heldOpen();
  dialog.addEventListener("pointerdown", (event) => { pressed = outside(event) && !ignored(); });
  // Focus stays in the dialog, where its Escape guards see the key.
  dialog.addEventListener("mousedown", (event) => { if (outside(event)) event.preventDefault(); });
  dialog.addEventListener("click", (event) => {
    const dismissed = pressed && outside(event) && !ignored();
    pressed = false;
    if (dismissed && !(opener && opener === sequence)
      && dialog.dispatchEvent(new Event("cancel", { cancelable: true }))) dialog.close();
    // Closed by this click, here or by a button. The close event comes later.
    if (!dialog.open) closers.set(dialog, sequence);
  });
}
