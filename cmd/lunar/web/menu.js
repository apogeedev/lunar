// A button that opens a list to choose from. The list or its search box keeps
// focus while the options are drawn again.
import { el, icon } from "./dom.js";

const CHECK = "M3.5 8.5l3 3 6-7";
const PLUS = "M8 3.5v9M3.5 8h9";
const EDGE = 8; // kept clear between a menu and the window
const GAP = 6; // between a menu and its button
const TYPE_MS = 500; // a pause that begins a new type-ahead
const SEARCH_MIN = 11;
const SEARCH_ROOM = 90; // room for the box, a heading and a row

// A path that loses its start, not its end, where it does not fit.
export const pathText = (path) => el("span", { class: "menu-path", title: path }, el("bdi", { dir: "ltr" }, path));

// Mount `trigger` and the returned `list` in the same dialog or on the page.
// `above` opens the menu above the button where there is room.
// `onChoose` gets the value of an enabled option. `decorate(item)` may return
// a node shown before the option's label. Set `search` to the plural name of the
// options (e.g. "models") to add a search box to long lists.
export function createMenu({ id, label, above = false, onChoose, decorate, search }, attrs = {}) {
  const list = el("div", { id: `${id}-menu`, class: search ? "menu-options" : "menu", role: "listbox", "aria-label": label, tabindex: "-1" });
  const input = search ? el("input", {
    class: "menu-search", type: "text", role: "combobox", "aria-label": `Search ${search}`, placeholder: `Search ${search}`,
    "aria-expanded": "false", "aria-autocomplete": "list", "aria-controls": list.id, autocomplete: "off", spellcheck: "false", hidden: "",
  }) : null;
  const status = search && el("div", { class: "menu-status", role: "status" });
  const popup = search ? el("div", { id: `${id}-popup`, class: "menu menu-with-search" }, input, list, status) : list;
  popup.setAttribute("popover", "manual");
  const trigger = el("button", { type: "button", id, "aria-haspopup": "listbox", "aria-expanded": "false", "aria-controls": list.id, ...attrs });
  let groups = [];
  let usable = []; // enabled options in the order shown
  let drawn = "";
  let active = null; // the value of the highlighted option
  let listeners = null; // while open
  let typed = "";
  let typedAt = 0;

  const searchOpen = () => input && !input.hidden;
  const selected = () => usable.find((item) => item.selected)?.value ?? null;
  const firstChoice = () => selected() ?? usable[0]?.value ?? null;

  function highlight(value, scroll = true) {
    active = value;
    const focus = searchOpen() ? input : list;
    focus.removeAttribute("aria-activedescendant");
    for (const node of list.querySelectorAll("[role=option]")) {
      const on = node.dataset.value === value;
      node.classList.toggle("active", on);
      if (!on) continue;
      focus.setAttribute("aria-activedescendant", node.id);
      if (scroll) node.scrollIntoView({ block: "nearest" });
    }
  }

  function option(item, index) {
    const mark = item.add ? PLUS : item.selected ? CHECK : "";
    return el("div", {
      id: `${id}-option-${index}`, class: item.wrap ? "menu-item menu-item-wrap" : "menu-item", role: "option", "data-value": item.value,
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

  function render() {
    const query = input?.value.trim().toLowerCase();
    const words = query ? query.split(/\s+/) : [];
    const visible = query ? groups.map((group) => ({
      ...group,
      items: group.items.filter((item) => {
        const text = `${item.label} ${item.value} ${group.label ?? ""}`.toLowerCase();
        return words.every((word) => text.includes(word));
      }),
    })).filter((group) => group.items.length) : groups;
    usable = visible.flatMap((group) => group.items.filter((item) => !item.disabled));
    let index = 0;
    list.replaceChildren(...visible.flatMap((group) => [
      ...(group.separator ? [el("div", { class: "menu-separator", role: "presentation" })] : []),
      el("div", group.label ? { role: "group", "aria-label": group.label } : { role: "presentation" },
        ...(group.label ? [el("div", { class: "menu-group", "aria-hidden": "true" }, group.label)] : []),
        ...group.items.map((item) => option(item, index++))),
    ]));
    if (status) status.textContent = visible.length === 0 && searchOpen() ? `No ${search} match` : "";
  }

  // Shows groups of { label?, separator?, items }, where an item is { value,
  // label, note?, path?, selected?, disabled?, add? }. An open menu stays open,
  // with its highlight unless that option can no longer be chosen.
  function update(nextGroups) {
    const next = JSON.stringify(nextGroups);
    if (next === drawn) return;
    drawn = next;
    groups = nextGroups;
    const top = list.scrollTop;
    render();
    if (!listeners) return;
    place();
    list.scrollTop = top;
    const kept = usable.some((item) => item.value === active);
    highlight(kept ? active : searchOpen() ? firstChoice() : selected(), searchOpen() && !kept);
  }

  function filter() {
    render();
    place();
    list.scrollTop = 0;
    highlight(firstChoice());
  }

  // Keeps the menu by its button and inside the window.
  function place() {
    const at = trigger.getBoundingClientRect();
    popup.style.maxHeight = "";
    const height = popup.offsetHeight;
    const over = at.top - GAP - EDGE;
    const under = innerHeight - at.bottom - GAP - EDGE;
    const [usual, other] = above ? [over, under] : [under, over];
    // A searchable list scrolls, so keep its side independent of the query.
    const up = above === (usual >= (searchOpen() ? SEARCH_ROOM : height) || usual >= other);
    if (height > (up ? over : under)) popup.style.maxHeight = `${Math.max(up ? over : under, 0)}px`;
    popup.style.top = up ? "auto" : `${at.bottom + GAP}px`;
    popup.style.bottom = up ? `${innerHeight - at.top + GAP}px` : "auto";
    popup.style.left = `${Math.max(EDGE, Math.min(at.left, innerWidth - popup.offsetWidth - EDGE))}px`;
  }

  function open() {
    if (listeners || trigger.disabled || trigger.getAttribute("aria-disabled") === "true") return;
    listeners = new AbortController();
    const { signal } = listeners;
    const dialog = trigger.closest("dialog");
    const scope = dialog ?? document;
    scope.addEventListener("mousedown", (event) => {
      if (popup.contains(event.target) || trigger.contains(event.target)) return;
      // On the page, the click goes where it was meant to, and takes focus there.
      if (!dialog) return close({ focus: false });
      close();
      // Focus stays on the button unless the click is into a text field.
      if (!event.target.closest("textarea")) event.preventDefault();
    }, { capture: true, signal });
    scope.addEventListener("scroll", (event) => { if (event.target !== list) place(); }, { capture: true, signal });
    window.addEventListener("resize", () => { if (popup.isConnected) place(); }, { signal });
    dialog?.addEventListener("close", () => close({ focus: false }), { signal });
    if (input) {
      input.hidden = usable.length < SEARCH_MIN;
      input.setAttribute("aria-expanded", String(!input.hidden));
    }
    popup.showPopover();
    trigger.setAttribute("aria-expanded", "true");
    place();
    typed = "";
    (searchOpen() ? input : list).focus({ preventScroll: true });
    highlight(firstChoice());
  }

  function close({ focus = true } = {}) {
    if (!listeners) return;
    listeners.abort();
    listeners = null;
    trigger.setAttribute("aria-expanded", "false");
    if (focus) trigger.focus();
    popup.hidePopover();
    list.removeAttribute("aria-activedescendant");
    if (input) {
      input.hidden = true;
      input.setAttribute("aria-expanded", "false");
      input.removeAttribute("aria-activedescendant");
      if (input.value || status.textContent) {
        input.value = "";
        render();
      }
    }
  }

  function choose(value) {
    if (!usable.some((item) => item.value === value)) return;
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
    const all = usable;
    const from = all.findIndex((item) => item.value === active) + (cycling ? 1 : 0);
    const found = [...all.slice(Math.max(from, 0)), ...all.slice(0, Math.max(from, 0))]
      .find((item) => item.label.toLowerCase().startsWith(text));
    if (found) highlight(found.value);
  }

  input?.addEventListener("input", filter);
  popup.addEventListener("keydown", (event) => {
    if (event.isComposing || event.keyCode === 229) return;
    // Tab goes on from the button.
    if (event.key === "Tab") return close();
    const modified = event.ctrlKey || event.metaKey || event.altKey;
    if (modified && !(searchOpen() && event.key === "Enter")) return;
    const all = usable;
    const at = all.findIndex((item) => item.value === active);
    const go = (index) => { if (all.length) highlight(all[Math.max(0, Math.min(index, all.length - 1))].value); };
    const typing = typed && Date.now() - typedAt <= TYPE_MS;
    if (event.key === "Escape") {
      // Keep a held Escape from both clearing and closing the search.
      if (!searchOpen()) close();
      else if (!event.repeat) {
        if (input.value) {
          input.value = "";
          filter();
        } else close();
      }
    } else if (event.key === "ArrowDown") go(at + 1);
    else if (event.key === "ArrowUp") go(at < 0 ? all.length - 1 : at - 1);
    else if (event.key === "Enter") {
      if (!event.repeat && !modified) choose(active);
    } else if (searchOpen()) return; // the remaining keys edit the query
    else if (event.key === "Home") go(0);
    else if (event.key === "End") go(all.length - 1);
    else if (event.key === " " && !typing) {
      if (!event.repeat) choose(active);
    } else if ([...event.key].length === 1) typeAhead(event.key.toLowerCase());
    else return;
    // Also keeps Escape from closing the dialog.
    event.preventDefault();
    event.stopPropagation();
  });
  popup.addEventListener("focusout", (event) => {
    // Without a target, the window lost focus or the button was clicked in Safari.
    const to = event.relatedTarget;
    if (to && !popup.contains(to) && !trigger.contains(to)) close({ focus: false });
  });
  list.addEventListener("mousedown", (event) => {
    if (searchOpen() && event.target.closest("[role=option]")) event.preventDefault();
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
    trigger, list: popup, update, close,
    // Takes the button away, handing any focus it or its menu has to `next`.
    hide(hidden, next) {
      const focused = trigger === document.activeElement || popup.contains(document.activeElement);
      if (hidden) close({ focus: false });
      trigger.hidden = hidden;
      if (hidden && focused) next.focus();
    },
  };
}
