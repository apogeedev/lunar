import { button, el, icon } from "./dom.js";

const CHECK = "M3.5 8.5l3 3 6-7";
const SERVER = "M3 2.5h10a1 1 0 0 1 1 1V6a1 1 0 0 1-1 1H3a1 1 0 0 1-1-1V3.5a1 1 0 0 1 1-1ZM3 9h10a1 1 0 0 1 1 1v2.5a1 1 0 0 1-1 1H3a1 1 0 0 1-1-1V10a1 1 0 0 1 1-1ZM4 4.75h1M4 11.25h1";

export function machineName(view, destination = view?.destination) {
  const { user, host, port } = view?.canonical ?? {};
  if (!host) return destination;
  const address = !port || port === 22 ? host : `${host.includes(":") ? `[${host}]` : host}:${port}`;
  return `${destination} → ${user}@${address}`;
}

export function checkMark(size = 10) {
  return icon(CHECK, size, 2.4, { "stroke-linecap": "round", "stroke-linejoin": "round" });
}

export function targetBox(view, destination, directory) {
  return el("div", { class: "remote-target-box" },
    el("span", { class: "remote-target-icon" }, icon(SERVER, 16, 1.4, { "stroke-linejoin": "round" })),
    el("div", {}, el("p", { class: "mono remote-machine" }, machineName(view, view?.destination ?? destination)),
      ...(directory || view?.target?.path || view?.directory
        ? [el("p", { class: "mono remote-target-directory" }, view?.target?.path ?? view?.directory ?? directory)] : [])));
}

export function remoteClose(onClose) {
  return button(icon("M4.5 4.5l7 7m0-7-7 7", 12, 1.6, { "stroke-linecap": "round" }),
    { class: "close", "aria-label": "Close" }, onClose);
}
