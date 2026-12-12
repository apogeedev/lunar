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

// The click count of the last pointer click, or 0 once a key was used since. A
// click made with the keyboard counts 0 too.
let clicks = 0;
addEventListener("click", (event) => { clicks = event.detail; }, true);
addEventListener("keydown", () => { clicks = 0; }, true);

// Lets a click outside a modal dismiss it as Escape does, through a `cancel`
// event that its guards can prevent. Both the press and the release have to be
// outside, so selecting text past the edge keeps it open. `heldOpen` says, at
// the press, whether such a click is to be ignored.
export function dismissOutside(dialog, heldOpen = () => false) {
  const clicked = clicks > 0; // opened by a pointer click, not a key
  let pressed = false;
  let presses = 0; // seen by this dialog
  // The dialog is also the target of clicks on its own padding.
  const outside = (event) => {
    if (event.target !== dialog) return false;
    const box = dialog.getBoundingClientRect();
    return event.clientX < box.left || event.clientX >= box.right || event.clientY < box.top || event.clientY >= box.bottom;
  };
  dialog.addEventListener("pointerdown", (event) => {
    presses++;
    // An open menu takes the click. It will have closed by the release.
    pressed = outside(event) && !dialog.querySelector(":popover-open") && !heldOpen();
  });
  // Focus stays in the dialog, where its Escape guards see the key.
  dialog.addEventListener("mousedown", (event) => { if (outside(event)) event.preventDefault(); });
  dialog.addEventListener("click", (event) => {
    const dismissed = pressed && outside(event);
    pressed = false;
    // The rest of a double click that opened the dialog does not close it. After
    // a key opened it, the count may go on from a click that closed another one.
    if (!dismissed || (clicked && event.detail > presses)) return;
    if (dialog.dispatchEvent(new Event("cancel", { cancelable: true }))) dialog.close();
  });
}
