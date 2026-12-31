// Programmatic focus can match :focus-visible even after a pointer press.
// Track navigation separately so the stylesheet can gate those outlines.
const root = document.documentElement;
const navigationKeys = new Set([
  "ArrowDown", "ArrowUp", "ArrowLeft", "ArrowRight",
  "Home", "End", "PageUp", "PageDown", " ", "Enter",
]);
const textField = `textarea,
  input:is(:not([type]), [type="text"], [type="search"], [type="password"], [type="email"], [type="tel"], [type="url"], [type="number"])`;

document.addEventListener("keydown", (event) => {
  if (event.metaKey || event.ctrlKey || event.altKey || event.isComposing || event.keyCode === 229) return;
  const target = event.target;
  if (event.key === "Tab" || (navigationKeys.has(event.key) && !target.isContentEditable && !target.matches?.(textField))) {
    root.toggleAttribute("data-keyboard-navigation", true);
  }
}, true);

document.addEventListener("pointerdown", () => {
  root.removeAttribute("data-keyboard-navigation");
}, true);
