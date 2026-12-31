import { button, dismissOutside, el, icon } from "./dom.js";
import { createFolders, CROSS, REFRESH } from "./folders.js";
import { onCommand, switchActive } from "./platform.js";
import { createProfileSettings } from "./profile-settings.js";
import { createSummarizationSettings } from "./summarization-settings.js";
import { autoOpens, bannerText, classify, introText, needsAttention } from "./runtimes-model.js";

const JUMP_OFFSET = 18; // space kept above a section that was jumped to; --jump-offset in style.css

// The Settings dialog, one scrolling page with Runtimes, Summarization,
// Targets, Notifications and (in the Mac app) Profiles. `source` is { load(): Promise<snapshot>,
// actions } as in adapter.js. Checks run on landing, on return from the provider,
// when an action completes and on "Check again". Only the landing check and explicit
// ones (action completion, "Check again") may open the dialog, once per
// attention state and never after the person opened or dismissed Settings
// while the check was pending. Polling and focus/visibility returns only
// refresh what is on screen.
export function initSettings({ source, folderSource, remoteAdd, remoteRuntimes, notifications, opener, banner, pollMs = 30000 }) {
  const folders = createFolders({ source: folderSource, remoteAdd, remoteRuntimes, repaint: () => paint() });
  const summarization = createSummarizationSettings(folderSource);
  notifications.onChange(() => paint());
  const profiles = createProfileSettings({ repaint: () => paint() });
  // The page, in order. Each entry gets a rail link; `badge` returns what the link
  // shows after its label, or null, and `render` a <section> with the entry's id.
  const sections = [
    { id: "runtimes", label: "Runtimes", badge: attentionBadge, render: runtimesPanel },
    { id: "summarization", label: "Summarization", badge: () => null, render: summarization.render },
    { id: "targets", label: "Targets", badge: () => folders.count() === null ? null : el("span", { class: "badge" }, String(folders.count())), render: folders.panel },
    { id: "notifications", label: "Notifications", badge: () => null, render: notifications.panel },
  ];
  if (profiles) sections.push({ id: "profiles", label: "Profiles", badge: () => profiles.count() === null ? null : el("span", { class: "badge" }, String(profiles.count())), render: profiles.panel });
  let summary = classify(null);
  let loadFailed = false;
  let haveSnapshot = false; // a snapshot was accepted; kept when a later refresh fails
  let dialog = null;
  let content = null;
  let jumpingTo = null; // the section a jump is still scrolling to
  let landing = false; // that jump was finished at once, not by its smooth scroll
  let held = null; // the control the pointer is pressed on, until it is released
  let heldPad = 0; // px added above the page to keep `held` under the pointer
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
      summarization.setRuntimes(snapshot);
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
      const elsewhere = leftRuntimes();
      paint();
      // Focus moves only when retiring the panel removed the focused control;
      // Close, the rail and anything else still mounted keep it.
      if (!active?.isConnected) {
        const row = content?.querySelector(`[data-id="${CSS.escape(id)}"]`);
        const target = loginRow.configured ? row : row?.querySelector("[data-focus]") ?? row;
        if (elsewhere) target?.focus({ preventScroll: true });
        else if (target) reveal(row, target);
      }
    } else {
      paint();
    }
    if (!failed || !haveSnapshot) remoteRuntimes?.setLocalVersions(snapshot);
    if (mayOpen && events === dialogEvents && autoOpens(summary) && !autoOpened.has(summary.key) && !document.querySelector("dialog[open]")) {
      await remoteRuntimes?.load();
      if (mine !== checks || events !== dialogEvents || document.querySelector("dialog[open]")) return;
      if (remoteRuntimes?.snapshot().machines.some((machine) => machine.folders.length)) return;
      autoOpened.add(summary.key);
      open({ target: "row" });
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

  // Redraws every section, keeping the focused control focused. A poll must not
  // move focus, so nothing is focused unless focus would otherwise be lost. An
  // unchanged section keeps its nodes, so a poll cannot interrupt a native
  // activation (key or pointer held down) on the focused control. A change of
  // height above the control being pressed, or else above the section the person
  // is looking at, does not move it.
  function paint() {
    if (!dialog) return;
    const at = content.childElementCount ? place() : sections[0].id;
    const top = () => content.querySelector(`:scope > #${at}`).getBoundingClientRect().top;
    const was = content.childElementCount ? top() : null;
    const pressed = held?.isConnected ? held : null;
    const pressedWas = pressed?.getBoundingClientRect().top;
    for (const { id, badge, render } of sections) {
      const old = content.querySelector(`:scope > #${id}`);
      const next = render();
      const active = document.activeElement;
      const key = old?.contains(active) ? active.dataset.focus : null;
      if (!old) content.append(next);
      else if (!patch(old, next)) old.replaceWith(next);
      if (key && !content.contains(document.activeElement)) {
        const now = content.querySelector(`:scope > #${id}`);
        const fallback = active.dataset.focusFallback;
        // The last anchor is the sign-in panel's title while that shows.
        (now.querySelector(`[data-focus="${CSS.escape(key)}"]`) ??
          (fallback ? now.querySelector(`[data-focus="${CSS.escape(fallback)}"]`) : null) ?? [...now.querySelectorAll("[data-anchor]")].at(-1))?.focus({ preventScroll: true });
      }
      const link = dialog.querySelector(`.settings-rail [data-section="${id}"]`);
      const shown = badge();
      const badged = link.querySelector(".badge");
      if (badged?.outerHTML !== shown?.outerHTML) {
        badged?.remove();
        if (shown) link.append(shown);
      }
    }
    if (pressed?.isConnected) {
      keepUnderPointer(pressed, pressedWas);
    } else if (at !== sections[0].id) {
      const moved = top() - was;
      // A jump under way has the old position as its end, so finish it here.
      if (moved && jumpingTo) {
        landing = true;
        content.scrollTo({ top: jumpTop(at), behavior: "instant" });
      }
      else if (moved) content.scrollBy({ top: moved, behavior: "instant" });
    }
    markRail(); // a section may have moved without a scroll
  }

  // Scrolls `node` back to `was`, its top before a repaint: released anywhere
  // else, the pointer would not activate it. Near the top of the page there may
  // be too little to scroll back; space above makes up the rest until release.
  function keepUnderPointer(node, was) {
    const moved = () => node.getBoundingClientRect().top - was;
    if (Math.abs(moved()) >= 1) content.scrollBy({ top: moved(), behavior: "instant" });
    const short = -moved();
    if (short < 1) return;
    heldPad += short;
    content.style.paddingTop = `${JUMP_OFFSET + heldPad}px`;
  }

  // The click follows the release, so the added space goes after it.
  function releaseHeld() {
    if (!held && !heldPad) return;
    held = null;
    setTimeout(() => {
      if (held || !heldPad) return; // a new press needs the page to stay put
      const pad = heldPad;
      heldPad = 0;
      if (!content) return;
      const top = content.scrollTop - pad;
      content.style.paddingTop = "";
      // A jump the click began ends at its section's new position.
      if (jumpingTo) jump(jumpingTo);
      else content.scrollTo({ top, behavior: "instant" });
    });
  }

  function attentionBadge() {
    const count = summary.affected.length;
    return count ? el("span", { class: "badge attention-badge" }, el("span", { class: "dot" }), String(count), el("span", { class: "visually-hidden" }, " needing attention")) : null;
  }

  // Updates `old` in place from `next`, keeping every unchanged descendant (and
  // so any control mid-activation) while replacing only what differs. Rows are
  // matched by id; inside a row only the differing children change, so
  // a metadata update (such as a version) leaves its controls untouched.
  function patch(old, next) {
    if (old === next) return true;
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
    if (![...old.children].every((li, j) => li.dataset.id === next.children[j].dataset.id)) return false;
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

  // Its children keep their number and order in every state, so that patch()
  // only ever replaces what differs.
  function runtimesPanel() {
    const again = button("Check again", { class: "section-button", title: "Check runtimes again", "data-focus": "check-again" }, () => recheck());
    again.prepend(icon(REFRESH, 12, 1.6, { "stroke-linecap": "round", "stroke-linejoin": "round" }));
    let body;
    if (loginFor) body = loginPanel();
    else if (summary.rows.length) body = el("ul", { class: "runtime-rows", "aria-label": "Detected runtimes" }, ...summary.rows.map(rowItem));
    else body = el("p", { class: "settings-intro" });
    // The sign-in panel reports in its own words.
    const intro = loginFor ? "" : loadFailed ? "Couldn’t check your runtimes. Check again to continue." : introText(summary);
    return el("section", { id: "runtimes", "aria-labelledby": "runtimes-anchor" },
      el("div", { class: "section-head" },
        el("h2", { id: "runtimes-anchor", tabindex: "-1", "data-anchor": "", "data-focus": "runtimes-anchor" }, "Runtimes"), again),
      folders.modeRow(),
      el("p", { class: "settings-intro" }, intro),
      el("p", { class: "settings-notice", role: "status" }, loginFor ? "" : notice),
      body);
  }

  function rowItem(row) {
    const li = el("li", { class: `runtime-row ${row.state}`, "data-id": row.id, tabindex: "-1", "data-focus": `row:${row.id}` });
    const head = el("div", { class: "runtime-line" },
      el("h3", {}, row.name),
      el("span", { class: "mono runtime-version" }, row.version),
      el("span", { class: "runtime-status" }, row.status),
    );
    const a = row.action;
    if (a?.kind === "install") {
      head.append(el("a", { class: "button-link", href: a.href, target: "_blank", rel: "noopener noreferrer", "data-focus": `${row.id}:install` }, `${a.label} ${row.name}`));
    } else if (a) {
      const running = busy.has(row.id);
      const upgrading = running && a.kind === "update";
      const node = button(upgrading ? "Upgrading…" : a.label, {
        "aria-label": `${upgrading ? "Upgrading" : a.label} ${row.name}`,
        "data-focus": `${row.id}:${a.kind}`,
      }, () => { if (!busy.has(row.id)) runAction(row, a.kind); });
      if (a.kind === "login") node.className = "primary";
      if (running) { node.setAttribute("aria-disabled", "true"); node.setAttribute("aria-busy", "true"); }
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
      const count = hidden.reduce((n, g) => n + g.models.length, 0);
      const more = button(`+${count} more`, { class: "pill more", "aria-expanded": "false", title: `Show ${count} more models`, "data-focus": `more:${row.id}` }, () => {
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
    const panel = el("div", { class: "login", role: "group", "aria-labelledby": "login-title" });
    const name = row?.name ?? loginName;
    const running = busy.has(loginFor);
    panel.append(
      el("h3", { id: "login-title", tabindex: "-1", "data-anchor": "", "data-focus": "login-title" }, `Sign in to ${name}`),
      el("p", {}, `Sign in with ${name} in your browser, then come back here. Lunar checks again when you return.`),
      el("p", { class: "settings-notice", role: "status" }, notice || (loadFailed ? "Couldn’t check your runtimes. Go back to check again, or open sign-in to continue." : "")),
    );
    const step = running ? flowStep(name) : null;
    if (step) panel.append(step);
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
    panel.append(actions);
    // Other methods the runtime declares, or the ones its failure suggested.
    const others = loginAlternates ?? methods.slice(1);
    if (!running && others.length) {
      panel.append(el("p", { class: "login-other" }, "Other ways to sign in"),
        el("div", { class: "actions" }, ...others.map((m) => button(m.label, { "data-focus": `login:${m.action}` }, start(m.action)))));
    }
    return panel;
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
      const input = el("input", { id, class: "login-input text-field", type: ev.masked ? "password" : "text", autocomplete: "off", spellcheck: "false", "data-focus": "login-input" });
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
    const back = content?.querySelector(`[data-focus="${CSS.escape(`${id}:login`)}"]`);
    if (back) reveal(back.closest(".runtime-row"), back);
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
      reveal(content.querySelector(".login"), content.querySelector("#login-title"));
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
            const elsewhere = leftRuntimes();
            loginEvent = event;
            paint();
            // A question takes focus, unless the person went on to another section
            // or is pressing a control, which scrolling to it would move away.
            const prompt = next && !elsewhere && !held && content.querySelector("[data-focus='login-input'], [data-focus^='choice:']");
            if (prompt) reveal(prompt.closest(".login-step"), prompt);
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

  // target: "anchor" focuses the Runtimes heading; "row" the first affected row,
  // or the heading when there is none.
  function open({ target, from }) {
    if (dialog) return focusTarget(target);
    // A switch of profile has fenced the page, and the board shown is changing.
    if (switchActive()) return;
    dialogEvents++;
    const returnTo = from ?? (document.activeElement && document.activeElement !== document.body ? document.activeElement : opener);
    const close = button(icon(CROSS, 12, 1.6, { "stroke-linecap": "round" }), { class: "icon-button", "aria-label": "Close" }, () => { if (!profiles?.held()) dialog.close(); });
    const rail = el("nav", { class: "settings-rail", "aria-label": "Jump to section" });
    const links = sections.map(({ id, label }) => {
      const link = el("a", { href: `#${id}`, "data-section": id }, label);
      link.addEventListener("click", (event) => { event.preventDefault(); jump(id); });
      return link;
    });
    rail.append(...links);
    content = el("div", { class: "settings-content", tabindex: "-1" });
    jumpingTo = held = null;
    heldPad = 0;
    content.addEventListener("pointerdown", (event) => { held = event.target.closest("button, a"); });
    content.addEventListener("scroll", () => {
      if (jumpingTo && Math.abs(content.scrollTop - jumpTop(jumpingTo)) < 2) jumpingTo = null;
      // The browser can still add the last step of the smooth scroll cut short.
      else if (jumpingTo && landing) content.scrollTo({ top: jumpTop(jumpingTo), behavior: "instant" });
      markRail();
    });
    // Scrolling by hand takes over from a jump.
    for (const type of ["wheel", "pointerdown", "keydown"]) content.addEventListener(type, () => { jumpingTo = null; }, { passive: true });
    dialog = el("dialog", { class: "settings", "aria-labelledby": "settings-title" },
      el("div", { class: "dialog-strip" }, el("h1", { id: "settings-title" }, "Settings"), el("span", { class: "mono", "aria-hidden": "true" }, "esc"), close),
      el("div", { class: "settings-layout" }, rail, content),
    );
    // Escape first cancels what is open in Profiles, and does nothing while the
    // app works on it. Held back at the key, as a browser lets a second Escape
    // close a dialog whatever its cancel event says.
    dialog.addEventListener("keydown", (event) => {
      if (event.key === "Escape" && !event.isComposing && event.keyCode !== 229 && profiles?.escape()) event.preventDefault();
    });
    dialog.addEventListener("cancel", (event) => { if (profiles?.held()) event.preventDefault(); });
    dialog.addEventListener("close", () => {
      profiles?.closed();
      summarization.closed();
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
    dismissOutside(dialog, { heldOpen: () => loginFor !== null || Boolean(profiles?.open()) });
    document.body.append(dialog);
    paintBanner();
    dialog.showModal();
    folders.reset();
    notifications.reset();
    summarization.open();
    paint();
    folders.load();
    profiles?.load();
    focusTarget(target);
  }

  // The section in view: the last one whose top has come near the top of the page.
  function sectionInView() {
    let current = sections[0].id;
    for (const { id } of sections) {
      if (content.querySelector(`:scope > #${id}`).offsetTop - 2 * JUMP_OFFSET <= content.scrollTop) current = id;
    }
    return current;
  }

  // Whether the person went on to another section, by focus or by scrolling. A
  // jump moves focus at once, ahead of its smooth scroll.
  function leftRuntimes() {
    if (!content) return false;
    const focused = document.activeElement?.closest(".settings-content > section");
    return (focused && focused.id !== "runtimes") || place() !== "runtimes";
  }

  // The section the person is looking at: where a jump is taking them, else that
  // of the control they are pressing, else the one in view. Once the sign-in buttons have left over the top they
  // are past Runtimes too, though the rail does not mark the next section yet.
  function place() {
    if (jumpingTo) return jumpingTo;
    const pressed = held?.closest(".settings-content > section");
    if (pressed) return pressed.id;
    const inView = sectionInView();
    if (inView !== "runtimes") return inView;
    const last = [...content.querySelectorAll(".login button")].at(-1);
    const past = last && last.getBoundingClientRect().top < content.getBoundingClientRect().top;
    return past ? sections[1].id : "runtimes";
  }

  // Focuses `node` and brings it into view, with all of `box` around it if that
  // fits. At once: a smooth scroll would leave the focus offscreen meanwhile.
  function reveal(box, node) {
    jumpingTo = null;
    node.focus({ preventScroll: true });
    for (const each of [box, node]) each.scrollIntoView({ block: "nearest", behavior: "instant" });
  }

  // Marks the link of the section in view.
  function markRail() {
    if (!dialog) return;
    const current = sectionInView();
    for (const link of dialog.querySelectorAll(".settings-rail a")) {
      if (link.dataset.section === current) {
        if (!link.hasAttribute("aria-current")) link.setAttribute("aria-current", "true");
      } else link.removeAttribute("aria-current");
    }
  }

  // Scrolls to a section, whose heading takes focus so that Tab goes on from there.
  // markRail follows the scroll.
  function jump(id) {
    const top = jumpTop(id);
    jumpingTo = Math.abs(content.scrollTop - top) < 2 ? null : id;
    landing = false;
    content.scrollTop = top;
    content.querySelector(`:scope > #${id} [data-anchor]`).focus({ preventScroll: true });
  }

  function jumpTop(id) {
    return content.querySelector(`:scope > #${id}`).offsetTop - JUMP_OFFSET;
  }

  function focusTarget(target) {
    if (loginFor) return;
    const first = target === "row" && summary.affected[0];
    const row = first && content.querySelector(`.runtime-row[data-id="${CSS.escape(first.id)}"]`);
    if (row) return reveal(row, row);
    jumpingTo = null;
    content.querySelector("[data-anchor]").focus({ preventScroll: true });
    content.scrollTo({ top: 0, behavior: "instant" });
  }

  opener.addEventListener("click", () => open({ target: "anchor", from: opener }));
  // Not over another dialog, which the button could not be clicked behind either.
  onCommand("settings", () => { if (dialog || !document.querySelector("dialog[open]")) open({ target: "anchor" }); });
  for (const type of ["pointerup", "pointercancel"]) document.addEventListener(type, releaseHeld, true);

  // Return from the provider's sign-in page.
  // A return rereads model catalogs, since the account may have changed; the
  // background poll reuses recent ones.
  window.addEventListener("focus", () => check({ mode: "passive", refresh: true }));
  // A folder may have moved while the person was away.
  window.addEventListener("focus", () => { if (dialog) folders.load(); });
  document.addEventListener("visibilitychange", () => { if (!document.hidden) check({ mode: "passive", refresh: true }); });
  setInterval(() => { if (!document.hidden) check({ mode: "passive" }); }, pollMs);
  // Profiles start and stop on their own; the list follows while it shows.
  if (profiles) setInterval(() => { if (dialog && !document.hidden && !switchActive()) profiles.load(); }, pollMs);

  paintBanner();
  return check({ mode: "landing" });
}
