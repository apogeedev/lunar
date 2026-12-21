// A button that opens a list to choose from. Focus moves to the list itself, so
// its options can be drawn again without losing it.
import { el, icon } from "./dom.js";

const CHECK = "M3.5 8.5l3 3 6-7";
const PLUS = "M8 3.5v9M3.5 8h9";
const EDGE = 8; // kept clear between a menu and the window
const GAP = 6; // between a menu and its button
const TYPE_MS = 500; // a pause that begins a new type-ahead

// A path that loses its start, not its end, where it does not fit.
export const pathText = (path) => el("span", { class: "menu-path", title: path }, el("bdi", { dir: "ltr" }, path));

// `trigger` is the button and `list` the menu; both go in the same dialog, or both
// in the page outside any dialog. `above` opens it above the button where there is
// room. `onChoose` gets the value of an enabled option. `decorate(item)` may return
// a node shown before the option's label.
export function createMenu({ id, label, above = false, onChoose, decorate }, attrs = {}) {
  const list = el("div", { id: `${id}-menu`, class: "menu", role: "listbox", "aria-label": label, tabindex: "-1", popover: "manual" });
  const trigger = el("button", { type: "button", id, "aria-haspopup": "listbox", "aria-expanded": "false", "aria-controls": list.id, ...attrs });
  let items = []; // in the order shown
  let drawn = "";
  let active = null; // the value of the highlighted option
  let listeners = null; // while open
  let typed = "";
  let typedAt = 0;

  const usable = () => items.filter((item) => !item.disabled);
  const selected = () => usable().find((item) => item.selected)?.value ?? null;

  function highlight(value, scroll = true) {
    active = value;
    list.removeAttribute("aria-activedescendant");
    for (const node of list.querySelectorAll("[role=option]")) {
      const on = node.dataset.value === value;
      node.classList.toggle("active", on);
      if (!on) continue;
      list.setAttribute("aria-activedescendant", node.id);
      if (scroll) node.scrollIntoView({ block: "nearest" });
    }
  }

  function option(item) {
    const mark = item.add ? PLUS : item.selected ? CHECK : "";
    return el("div", {
      id: `${id}-option-${items.indexOf(item)}`, class: item.wrap ? "menu-item menu-item-wrap" : "menu-item", role: "option", "data-value": item.value,
      "aria-selected": String(Boolean(item.selected)), ...(item.disabled ? { "aria-disabled": "true" } : {}),
      ...(item.guidance ? { title: [item.note, item.guidance].filter(Boolean).join(" "), "aria-description": item.guidance } : {}),
    },
      el("span", { class: "menu-mark" }, ...(mark ? [icon(mark, 14, 1.8, { "stroke-linecap": "round", "stroke-linejoin": "round" })] : [])),
      ...[decorate?.(item)].filter(Boolean),
      ...(item.marker ? [el("span", { class: "menu-remote" }, item.marker)] : []),
      el("span", { class: "menu-label", title: item.label }, item.label),
      ...(item.note || item.path ? [el("span", { class: "menu-note" },
        ...(item.note ? [el("span", {}, item.path ? `${item.note} ·\u00a0` : item.note, ...(item.wrap && item.guidance ? [` ${item.guidance}`] : []))] : []),
        ...(item.path ? [pathText(item.path)] : []))] : []));
  }

  // Shows `groups` of { label?, separator?, items }, where an item is { value,
  // label, note?, path?, selected?, disabled?, add? }. An open menu stays open,
  // with its highlight unless that option can no longer be chosen.
  function update(groups) {
    const next = JSON.stringify(groups);
    if (next === drawn) return;
    drawn = next;
    items = groups.flatMap((group) => group.items);
    const top = list.scrollTop;
    list.replaceChildren(...groups.flatMap((group) => [
      ...(group.separator ? [el("div", { class: "menu-separator", role: "presentation" })] : []),
      el("div", group.label ? { role: "group", "aria-label": group.label } : { role: "presentation" },
        ...(group.label ? [el("div", { class: "menu-group", "aria-hidden": "true" }, group.label)] : []),
        ...group.items.map(option)),
    ]));
    if (!listeners) return;
    place();
    list.scrollTop = top;
    highlight(usable().some((item) => item.value === active) ? active : selected(), false);
  }

  // Keeps the menu by its button and inside the window.
  function place() {
    const at = trigger.getBoundingClientRect();
    list.style.maxHeight = "";
    const height = list.offsetHeight;
    const over = at.top - GAP - EDGE;
    const under = innerHeight - at.bottom - GAP - EDGE;
    const [usual, other] = above ? [over, under] : [under, over];
    const up = above === (usual >= height || usual >= other);
    if (height > (up ? over : under)) list.style.maxHeight = `${Math.max(up ? over : under, 0)}px`;
    list.style.top = up ? "auto" : `${at.bottom + GAP}px`;
    list.style.bottom = up ? `${innerHeight - at.top + GAP}px` : "auto";
    list.style.left = `${Math.max(EDGE, Math.min(at.left, innerWidth - list.offsetWidth - EDGE))}px`;
  }

  function open() {
    if (listeners || trigger.disabled) return;
    listeners = new AbortController();
    const { signal } = listeners;
    const dialog = trigger.closest("dialog");
    const scope = dialog ?? document;
    scope.addEventListener("mousedown", (event) => {
      if (list.contains(event.target) || trigger.contains(event.target)) return;
      // On the page, the click goes where it was meant to, and takes focus there.
      if (!dialog) return close({ focus: false });
      close();
      // Focus stays on the button unless the click is into a text field.
      if (!event.target.closest("textarea")) event.preventDefault();
    }, { capture: true, signal });
    scope.addEventListener("scroll", (event) => { if (event.target !== list) place(); }, { capture: true, signal });
    window.addEventListener("resize", () => { if (list.isConnected) place(); }, { signal });
    dialog?.addEventListener("close", () => listeners?.abort(), { signal });
    list.showPopover();
    trigger.setAttribute("aria-expanded", "true");
    place();
    typed = "";
    list.focus({ preventScroll: true });
    highlight(selected() ?? usable()[0]?.value ?? null);
  }

  function close({ focus = true } = {}) {
    if (!listeners) return;
    listeners.abort();
    listeners = null;
    trigger.setAttribute("aria-expanded", "false");
    if (focus) trigger.focus();
    list.hidePopover();
  }

  function choose(value) {
    if (!usable().some((item) => item.value === value)) return;
    close();
    onChoose(value);
  }

  // Repeating one letter goes through the options that begin with it.
  function typeAhead(char) {
    const now = Date.now();
    typed = now - typedAt > TYPE_MS ? char : typed + char;
    typedAt = now;
    const cycling = [...typed].every((c) => c === typed[0]);
    const text = cycling ? typed[0] : typed;
    const all = usable();
    const from = all.findIndex((item) => item.value === active) + (cycling ? 1 : 0);
    const found = [...all.slice(Math.max(from, 0)), ...all.slice(0, Math.max(from, 0))]
      .find((item) => item.label.toLowerCase().startsWith(text));
    if (found) highlight(found.value);
  }

  list.addEventListener("keydown", (event) => {
    if (event.isComposing) return;
    // Tab goes on from the button.
    if (event.key === "Tab") return close();
    if (event.ctrlKey || event.metaKey || event.altKey) return;
    const all = usable();
    const at = all.findIndex((item) => item.value === active);
    const go = (index) => { if (all.length) highlight(all[Math.max(0, Math.min(index, all.length - 1))].value); };
    const typing = typed && Date.now() - typedAt <= TYPE_MS;
    if (event.key === "Escape") close();
    else if (event.key === "ArrowDown") go(at + 1);
    else if (event.key === "ArrowUp") go(at < 0 ? all.length - 1 : at - 1);
    else if (event.key === "Home") go(0);
    else if (event.key === "End") go(all.length - 1);
    else if (event.key === "Enter" || (event.key === " " && !typing)) {
      if (!event.repeat) choose(active);
    } else if ([...event.key].length === 1) typeAhead(event.key.toLowerCase());
    else return;
    // Also keeps Escape from closing the dialog.
    event.preventDefault();
    event.stopPropagation();
  });
  list.addEventListener("focusout", (event) => {
    // Without a target, the window lost focus or the button was clicked in Safari.
    const to = event.relatedTarget;
    if (to && !list.contains(to) && !trigger.contains(to)) close({ focus: false });
  });
  list.addEventListener("pointermove", (event) => {
    const value = event.target.closest("[role=option]:not([aria-disabled])")?.dataset.value;
    if (value !== undefined && value !== active) highlight(value, false);
  });
  list.addEventListener("click", (event) => {
    const node = event.target.closest("[role=option]");
    if (node) choose(node.dataset.value);
  });
  trigger.addEventListener("click", () => listeners ? close() : open());
  trigger.addEventListener("keydown", (event) => {
    const arrow = event.key === "ArrowDown" || event.key === "ArrowUp";
    // A held Enter that chose an option must not open the menu again.
    if (arrow || (event.key === "Enter" && event.repeat)) event.preventDefault();
    if (arrow) open();
  });

  return {
    trigger, list, update,
    // Takes the button away, handing any focus it or its menu has to `next`.
    hide(hidden, next) {
      const focused = trigger === document.activeElement || list.contains(document.activeElement);
      if (hidden) close({ focus: false });
      trigger.hidden = hidden;
      if (hidden && focused) next.focus();
    },
  };
}
