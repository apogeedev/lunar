import { button, dismissOutside, el } from "./dom.js";
import { createFolders } from "./folders.js";
import { autoOpens, bannerText, classify, introText, needsAttention } from "./runtimes-model.js";

// The Settings dialog: Runtimes here, Folders in folders.js. `source` is { load(): Promise<snapshot>, actions } as in
// adapter.js. Checks run on landing, on return from the provider, when an
// action completes and on "Check again". Only the landing check and explicit
// ones (action completion, "Check again") may open the dialog, once per
// attention state and never after the person opened or dismissed Settings
// while the check was pending. Polling and focus/visibility returns only
// refresh what is on screen.
export function initSettings({ source, folderSource, opener, banner, pollMs = 30000 }) {
  let section = "runtimes"; // the rail section showing
  const folders = createFolders({ source: folderSource, repaint: () => { if (section === "folders") paint(); } });
  let summary = classify(null);
  let loadFailed = false;
  let haveSnapshot = false; // a snapshot was accepted; kept when a later refresh fails
  let dialog = null;
  let content = null;
  let loginFor = null;
  let loginName = "";
  let loginPanelSeq = 0; // identifies the login panel an action was launched from
  let loginEvent = null; // what the running sign-in is waiting for, from the adapter
  let loginAlternates = null; // methods offered after a failure that another one may fix
  let notice = "";
  const busy = new Set();
  const expanded = new Set();
  const autoOpened = new Set();
  let checks = 0;
  let dialogEvents = 0; // opens and closes, to honor a dismissal during a pending check
  let landingEvents = null; // dialogEvents when the landing check began, until a snapshot is accepted
  const bannerText_ = el("span");
  const bannerLink = el("a", { href: "#runtimes" }, "Review runtimes");
  bannerLink.addEventListener("click", (event) => {
    event.preventDefault();
    open({ target: "row", from: bannerLink });
  });
  banner.replaceChildren(bannerText_, " ", bannerLink);

  let explicitChecks = 0; // explicit checks still in flight
  let returnQueued = false; // a provider return arrived during an explicit check
  let returnsRunning = 0; // provider-return checks in flight
  async function check({ mode, since, refresh = mode !== "passive" }) {
    // A routine poll never supersedes an explicit check under way: the explicit
    // check owns the result, however far along its probe and reads are.
    // A provider return still needs its fresh read, so it runs once the
    // explicit check ends, without opening the dialog or taking focus.
    if (mode === "passive" && explicitChecks > 0) {
      if (refresh) returnQueued = true;
      return;
    }
    if (mode === "passive" && refresh) {
      // A provider return owns the result until it ends: a routine poll cannot
      // supersede it, though it keeps the dialog and focus alone.
      returnsRunning++;
      try {
        return await run({ mode, since, refresh });
      } finally {
        returnsRunning--;
      }
    }
    if (mode === "passive") return returnsRunning > 0 ? undefined : run({ mode, since, refresh });
    explicitChecks++;
    try {
      return await run({ mode, since, refresh });
    } finally {
      explicitChecks--;
      if (explicitChecks === 0 && returnQueued) {
        returnQueued = false;
        check({ mode: "passive", refresh: true });
      }
    }
  }

  async function run({ mode, since, refresh }) {
    const mine = ++checks;
    let events = since ?? dialogEvents;
    if (mode === "landing") landingEvents = events;
    let snapshot;
    let failed = false;
    try {
      snapshot = await source.load({ refresh });
    } catch (error) {
      console.error(error);
      failed = true;
    }
    if (mine !== checks) return; // a newer check owns the result, success or failure
    loadFailed = failed;
    // A failed refresh never confirms anything: keep the last accepted state
    // (and its banner) and only report the failure.
    if (failed && !haveSnapshot) {
      summary = classify(null);
      summary.state = "check_failed";
    }
    // The landing decision survives a passive refresh that superseded it.
    let mayOpen = mode !== "passive";
    if (landingEvents !== null) {
      mayOpen = true;
      events = landingEvents;
      landingEvents = null;
    }
    if (!failed) {
      summary = classify(snapshot);
      haveSnapshot = true;
    }
    paintBanner();
    // Sign-in only makes sense while the runtime is installed, supported and
    // signed out. An accepted snapshot that says otherwise (now configured, or
    // outdated, missing...) ends the panel and shows the row, with its action.
    const loginRow = !failed && loginFor && summary.rows.find((r) => r.id === loginFor);
    // A failed, timed-out or inconclusive check cannot show the flow is obsolete:
    // the panel (and its draft and focus) stays and the flow reports its own end.
    const inconclusive = ["signed_out", "auth_failed", "auth_timeout", "auth_unknown", "version_unknown"];
    if (loginRow && !inconclusive.includes(loginRow.state)) {
      const id = loginFor;
      abandonLogin(); // the snapshot ended the panel; cancel its flow if one runs
      notice = "";
      const active = document.activeElement;
      paint();
      // Focus moves only when retiring the panel removed the focused control;
      // Close, the rail and anything else still mounted keep it.
      if (!active?.isConnected) {
        const row = content?.querySelector(`[data-id="${CSS.escape(id)}"]`);
        (loginRow.configured ? row : row?.querySelector("[data-focus]") ?? row)?.focus({ preventScroll: true });
      }
    } else {
      paint();
    }
    if (mayOpen && events === dialogEvents && autoOpens(summary) && !autoOpened.has(summary.key) && !document.querySelector("dialog[open]")) {
      autoOpened.add(summary.key);
      open({ target: "anchor" });
    }
  }

  function paintBanner() {
    // The banner stays while Settings is open so its link survives for focus restoration.
    const show = needsAttention(summary);
    // Hiding a focused banner would drop focus to the body; hand it to the opener.
    if (!show && banner.contains(document.activeElement)) opener.focus({ preventScroll: true });
    banner.hidden = !show;
    // One persistent link; only the message changes, so focus is never dropped.
    if (show) {
      const next = bannerText(summary);
      if (bannerText_.textContent !== next) bannerText_.textContent = next;
    }
  }

  // Replaces the content, keeping the focused control focused. A poll must not
  // move focus, so nothing is focused unless focus would otherwise be lost.
  function paint() {
    if (!dialog) return;
    const active = document.activeElement;
    const key = content.contains(active) ? active.dataset.focus : null;
    const next = section === "folders" ? folders.panel() : loginFor ? loginPanel() : runtimesPanel();
    // An unchanged view keeps its nodes, so a poll cannot interrupt a native
    // activation (key or pointer held down) on the focused control.
    if (content.childElementCount === 1 && content.firstElementChild.outerHTML === next.outerHTML) return;
    const { scrollTop } = content;
    if (!patch(content.firstElementChild, next)) content.replaceChildren(next);
    content.scrollTop = scrollTop;
    if (key && !content.contains(document.activeElement)) {
      (content.querySelector(`[data-focus="${CSS.escape(key)}"]`) ?? content.querySelector("[data-anchor]"))?.focus({ preventScroll: true });
    }
  }

  // Updates `old` in place from `next`, keeping every unchanged descendant (and
  // so any control mid-activation) while replacing only what differs. Rows are
  // matched by runtime id; inside a row only the differing children change, so
  // a metadata update (such as a version) leaves its controls untouched.
  function patch(old, next) {
    if (!old || old.tagName !== next.tagName || old.id !== next.id) return false;
    if (old.outerHTML === next.outerHTML) return true;
    // Controls carry handlers bound to their own render, so they are replaced.
    // The disclosure reads the current catalog when activated, so it only needs
    // its label and state refreshed.
    if (old.matches("button.more") && next.matches("button.more")) {
      syncAttributes(old, next);
      if (old.textContent !== next.textContent) old.textContent = next.textContent;
      return true;
    }
    if (old.matches("button, a")) return false;
    const hasText = (n) => [...n.childNodes].some((c) => c.nodeType === 3 && c.textContent.trim());
    if (!next.childElementCount) {
      if (old.childElementCount) return false;
      syncAttributes(old, next);
      if (old.textContent !== next.textContent) old.textContent = next.textContent;
      return true;
    }
    if (old.childElementCount !== next.childElementCount || hasText(old) || hasText(next)) return false;
    if (old.classList.contains("runtime-rows") &&
        ![...old.children].every((li, j) => li.dataset.id === next.children[j].dataset.id)) return false;
    syncAttributes(old, next);
    // Snapshot both lists: replaceWith moves nodes out of `next` mid-loop.
    const olds = [...old.children], news = [...next.children];
    news.forEach((b, i) => { if (!patch(olds[i], b)) olds[i].replaceWith(b); });
    return true;
  }

  function syncAttributes(old, next) {
    for (const { name } of [...old.attributes]) if (!next.hasAttribute(name)) old.removeAttribute(name);
    for (const { name, value } of next.attributes) if (old.getAttribute(name) !== value) old.setAttribute(name, value);
  }

  function runtimesPanel() {
    const section = el("section", { id: "runtimes", "aria-labelledby": "runtimes-anchor" });
    const anchor = el("h3", { id: "runtimes-anchor", tabindex: "-1", "data-anchor": "", "data-focus": "anchor" }, "Detected runtimes");
    const head = el("div", { class: "runtimes-head" }, anchor,
      button("Check again", { "data-focus": "check-again" }, () => recheck()));
    const intro = el("p", { class: "runtimes-intro" },
      loadFailed ? "Couldn’t check your runtimes. Check again to continue." : introText(summary));
    section.append(head, intro, el("p", { class: "settings-notice", role: "status" }, notice));
    if (summary.state === "checking") return section;
    section.append(el("ul", { class: "runtime-rows" }, ...summary.rows.map(rowItem)));
    return section;
  }

  function rowItem(row) {
    const li = el("li", { class: `runtime-row ${row.state}`, "data-id": row.id, tabindex: "-1", "data-focus": `row:${row.id}` });
    const head = el("div", { class: "runtime-line" },
      el("h4", {}, row.name),
      el("span", { class: "mono runtime-version" }, row.version),
      el("span", { class: "runtime-status" }, row.status),
    );
    const a = row.action;
    if (a?.kind === "install") {
      head.append(el("a", { class: "button-link", href: a.href, target: "_blank", rel: "noopener noreferrer", "data-focus": `${row.id}:install` }, `${a.label} ${row.name}`));
    } else if (a) {
      const node = button(a.label, { "aria-label": `${a.label} ${row.name}`, "data-focus": `${row.id}:${a.kind}` }, () => { if (!busy.has(row.id)) runAction(row, a.kind); });
      if (busy.has(row.id)) { node.setAttribute("aria-disabled", "true"); node.setAttribute("aria-busy", "true"); }
      head.append(node);
    }
    li.append(head);
    if (row.note) li.append(el("p", { class: "runtime-note" }, row.note));
    if (row.pills?.total) li.append(pillList(row));
    return li;
  }

  function pillList(row) {
    const { total, visible, hidden } = row.pills;
    const open = expanded.has(row.id) || !hidden.length;
    const shown = open ? [...visible, ...hidden] : visible;
    // Groups of the same provider across the cut are merged for display.
    const merged = [];
    for (const group of shown) {
      const last = merged.find((g) => g.id === group.id);
      if (last) last.models.push(...group.models); else merged.push({ id: group.id, provider: group.provider, models: [...group.models] });
    }
    const wrap = el("div", { class: "models", "aria-label": `${row.name} models, ${total}` });
    for (const group of merged) {
      const list = el("ul", { class: "pills" },
        ...group.models.map((m) => el("li", { class: "pill", tabindex: "-1", "data-focus": `pill:${row.id}:${m.index}` }, m.name)));
      if (group.provider) wrap.append(el("p", { class: "provider mono" }, group.provider));
      wrap.append(list);
    }
    if (!open) {
      const last = [...wrap.querySelectorAll("ul.pills")].at(-1);
      const more = button("more...", { class: "pill more", "aria-expanded": "false", title: `Show ${hidden.reduce((n, g) => n + g.models.length, 0)} more models`, "data-focus": `more:${row.id}` }, () => {
        // Use the catalog rendered now, not the one this button was built from.
        const current = summary.rows.find((r) => r.id === row.id)?.pills?.hidden ?? [];
        expanded.add(row.id);
        paint();
        const first = current[0]?.models[0];
        if (first) content.querySelector(`[data-focus="pill:${row.id}:${first.index}"]`)?.focus({ preventScroll: true });
      });
      last.append(el("li", {}, more));
    }
    return wrap;
  }

  function loginPanel() {
    const row = summary.rows.find((r) => r.id === loginFor);
    const section = el("section", { "aria-labelledby": "login-title" });
    const name = row?.name ?? loginName;
    const running = busy.has(loginFor);
    section.append(
      el("h3", { id: "login-title", tabindex: "-1", "data-anchor": "", "data-focus": "anchor" }, `Log in to ${name}`),
      el("p", {}, `Sign in with ${name} in your browser, then come back here. Lunar checks again when you return.`),
      el("p", { class: "settings-notice", role: "status" }, notice || (loadFailed ? "Couldn’t check your runtimes. Go back to check again, or open sign-in to continue." : "")),
    );
    const step = running ? flowStep(name) : null;
    if (step) section.append(step);
    const start = (action) => () => {
      const current = summary.rows.find((r) => r.id === loginFor);
      // An inconclusive sign-in check cannot show the runtime is signed in, so
      // sign-in stays available; any other state is an obsolete panel.
      if (current && !["signed_out", "auth_failed", "auth_timeout", "auth_unknown"].includes(current.state)) {
        notice = "Sign-in isn’t available for this runtime right now. Go back to check again.";
        paint();
        return;
      }
      if (!busy.has(loginFor)) runAction({ id: loginFor, name }, "loginStart", action);
    };
    const methods = source.actions.loginMethods?.(loginFor) ?? [];
    const open = button("Open sign-in", { class: "primary", "data-focus": "login-open" }, start(methods[0]?.action));
    if (running) open.setAttribute("aria-disabled", "true");
    const actions = el("div", { class: "actions" },
      button("Back", { "data-focus": "login-back" }, () => leaveLogin(false)),
      button("Cancel", { "data-focus": "login-cancel" }, () => leaveLogin(true)),
      open,
    );
    section.append(actions);
    // Other methods the runtime declares, or the ones its failure suggested.
    const others = loginAlternates ?? methods.slice(1);
    if (!running && others.length) {
      section.append(el("p", { class: "login-other" }, "Other ways to sign in"),
        el("div", { class: "actions" }, ...others.map((m) => button(m.label, { "data-focus": `login:${m.action}` }, start(m.action)))));
    }
    return section;
  }

  // The question or link the running sign-in is showing, as controls.
  function flowStep(name) {
    const ev = loginEvent;
    const box = el("div", { class: "login-step", "aria-live": "polite" });
    if (!ev) {
      box.append("Starting sign-in…");
      return box;
    }
    if (ev.detail) box.append(el("p", {}, ev.detail));
    if (ev.kind === "browser" && /^https:\/\//.test(ev.url ?? "")) {
      box.append(el("p", {}, "Finish signing in at the provider’s page. Lunar continues when you are done."),
        el("a", { class: "button-link", href: ev.url, target: "_blank", rel: "noopener noreferrer", "data-focus": "login-link" }, "Open provider page"));
      if (ev.code) box.append(el("p", {}, "Enter this code there: ", el("span", { class: "mono" }, ev.code)));
    } else if (ev.kind === "input") {
      if (/^https:\/\//.test(ev.url ?? "")) {
        box.append(el("a", { class: "button-link", href: ev.url, target: "_blank", rel: "noopener noreferrer", "data-focus": "login-link" }, "Open provider page"));
      }
      const id = "login-input";
      const input = el("input", { id, class: "login-input", type: ev.masked ? "password" : "text", autocomplete: "off", spellcheck: "false", "data-focus": "login-input" });
      const submit = () => {
        const value = input.value;
        if (!value.trim()) return;
        input.value = "";
        answer(value);
      };
      input.addEventListener("keydown", (event) => { if (event.key === "Enter") { event.preventDefault(); submit(); } });
      box.append(el("label", { for: id }, ev.label || "Enter the requested value"), input, button("Submit", { class: "primary", "data-focus": "login-submit" }, submit));
    } else if (ev.kind === "choice") {
      box.append(el("p", {}, ev.label || "Choose how to continue"),
        el("div", { class: "actions" }, ...(ev.choices ?? []).map((c) => button(c.label, { "data-focus": `choice:${c.action}` }, () => answer(c.action)))));
    } else if (!ev.detail) {
      box.append(el("p", {}, `Waiting for ${name}…`));
    }
    return box;
  }

  async function answer(value) {
    const id = loginFor;
    const panel = loginPanelSeq;
    try {
      await source.actions.answerLogin(id, value);
    } catch (error) {
      if (loginFor !== id || loginPanelSeq !== panel) return console.error(error);
      notice = error.notice ?? "Couldn’t send that. Try again.";
      paint();
    }
  }

  // Drops the sign-in panel and cancels its flow when one is running, so no
  // attempt outlives the controls that could answer it.
  function abandonLogin() {
    const id = loginFor;
    if (!id) return;
    loginFor = null;
    loginEvent = loginAlternates = null;
    if (busy.has(id)) source.actions.cancelLogin(id).catch(console.error);
  }

  async function leaveLogin(cancelled) {
    const id = loginFor;
    // Going back with a sign-in running abandons it too, so no flow lingers.
    cancelled ||= busy.has(id);
    // Leave the panel at once so a slow cancellation can never dismiss a newer one.
    loginFor = null;
    loginEvent = loginAlternates = null;
    notice = "";
    const since = dialogEvents; // a dismissal while cancellation runs must hold
    paint();
    content?.querySelector(`[data-focus="${CSS.escape(`${id}:login`)}"]`)?.focus({ preventScroll: true });
    if (!cancelled) return;
    await source.actions.cancelLogin(id).catch(console.error);
    // The account may have changed while the provider page was open, even if
    // Settings has since closed.
    await check({ mode: "explicit", since });
  }

  async function runAction(row, kind, method) {
    if (kind === "login") {
      loginFor = row.id;
      loginPanelSeq++;
      loginName = row.name;
      loginEvent = loginAlternates = null;
      notice = "";
      paint();
      content.querySelector("[data-anchor]")?.focus({ preventScroll: true });
      return;
    }
    const id = row.id;
    if (kind === "check") return recheck();
    const name = kind === "loginStart" ? "login" : kind;
    const since = dialogEvents; // a dismissal while the action runs must hold
    const panel = loginPanelSeq;
    busy.add(id);
    notice = "";
    paint();
    const mine = () => loginFor === id && loginPanelSeq === panel;
    if (kind === "loginStart") { loginEvent = loginAlternates = null; paint(); }
    try {
      if (kind === "loginStart") {
        await source.actions.login(id, {
          action: method,
          onEvent: (event) => {
            if (!mine()) return; // a late event of an abandoned attempt
            const next = event.kind === "input" || event.kind === "choice";
            loginEvent = event;
            paint();
            if (next) content.querySelector("[data-focus='login-input'], [data-focus^='choice:']")?.focus({ preventScroll: true });
          },
        });
      } else {
        await source.actions[name](id);
      }
    } catch (error) {
      // A failure belongs to the login panel that launched it, never a newer one.
      if (kind === "loginStart" && !mine()) {
        console.error(error);
      } else if (error.code === "cancelled") {
        notice = "";
      } else {
        notice = error.notice ?? (error.code === "unavailable" ? "That action isn’t available yet." : "Couldn’t finish. Try again.");
        if (kind === "loginStart" && error.choices?.length) {
          loginAlternates = error.choices.map((c) => ({ action: c.action, label: c.label }));
        }
      }
    }
    if (kind === "loginStart" && mine()) loginEvent = null;
    busy.delete(id);
    await check({ mode: "explicit", since });
  }

  function recheck() {
    notice = "";
    paint();
    return check({ mode: "explicit" });
  }

  // target: "anchor" focuses "Detected runtimes"; "row" the first affected row.
  function open({ target, from }) {
    if (dialog) return focusTarget(target);
    dialogEvents++;
    const returnTo = from ?? (document.activeElement && document.activeElement !== document.body ? document.activeElement : opener);
    const close = button("×", { class: "close", "aria-label": "Close" }, () => dialog.close());
    const rail = el("div", { class: "settings-rail", role: "navigation", "aria-label": "Settings sections" });
    const links = [["runtimes", "Runtimes"], ["folders", "Folders"]].map(([id, label]) => {
      const link = el("a", { href: `#${id}`, "data-section": id }, label);
      link.addEventListener("click", (event) => { event.preventDefault(); show(id); });
      return link;
    });
    rail.append(...links);
    content = el("div", { class: "settings-content", tabindex: "-1" });
    dialog = el("dialog", { class: "settings", "aria-labelledby": "settings-title" },
      el("div", { class: "dialog-strip" }, el("h2", { id: "settings-title" }, "Settings"), close),
      el("div", { class: "settings-layout" }, rail, content),
    );
    dialog.addEventListener("close", () => {
      dialogEvents++;
      dialog.remove();
      dialog = content = null;
      // Dismissing Settings (Escape included) abandons a running sign-in.
      abandonLogin();
      notice = "";
      paintBanner();
      // The board underneath was never touched, so only focus needs restoring.
      (returnTo.isConnected && !returnTo.closest("[hidden]") ? returnTo : opener).focus({ preventScroll: true });
    });
    // People return from the provider's page with a click, which must not cancel
    // the sign-in.
    dismissOutside(dialog, { heldOpen: () => loginFor !== null });
    document.body.append(dialog);
    paintBanner();
    dialog.showModal();
    section = "runtimes"; // every opening starts here
    markRail();
    paint();
    focusTarget(target);
  }

  function markRail() {
    for (const link of dialog.querySelectorAll(".settings-rail a")) {
      if (link.dataset.section === section) link.setAttribute("aria-current", "page");
      else link.removeAttribute("aria-current");
    }
  }

  function show(id) {
    // Leaving through the rail abandons a running sign-in.
    const leaving = loginFor;
    section = id;
    markRail();
    if (id === "folders") { folders.reset(); folders.load(); }
    if (leaving) leaveLogin(false); else paint();
    focusTarget("anchor");
  }

  function focusTarget(target) {
    if (loginFor) return;
    let node;
    if (target === "row") {
      const first = summary.affected[0];
      node = first && content.querySelector(`.runtime-row[data-id="${CSS.escape(first.id)}"]`);
    }
    (node ?? content.querySelector("[data-anchor]"))?.focus({ preventScroll: false });
  }

  opener.addEventListener("click", () => open({ target: "anchor", from: opener }));

  // Return from the provider's sign-in page.
  // A return rereads model catalogs, since the account may have changed; the
  // background poll reuses recent ones.
  window.addEventListener("focus", () => check({ mode: "passive", refresh: true }));
  // A folder may have moved while the person was away.
  window.addEventListener("focus", () => { if (dialog && section === "folders") folders.load(); });
  document.addEventListener("visibilitychange", () => { if (!document.hidden) check({ mode: "passive", refresh: true }); });
  setInterval(() => { if (!document.hidden) check({ mode: "passive" }); }, pollMs);

  paintBanner();
  return check({ mode: "landing" });
}
