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
