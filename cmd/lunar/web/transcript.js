// The conversation model: run events (see internal/runs/activity.go) folded into
// the items a transcript shows, and a Markdown subset parsed into a tree. Pure
// data, so that nothing here can turn recorded text into markup.

const asText = (value) => typeof value === "string" ? value
  : value === undefined || value === null ? "" : JSON.stringify(value, null, 2);

// Content as a list of { type: "text", text } and { type: "image" } parts.
export function parts(value) {
  if (!Array.isArray(value)) return value ? [{ type: "text", text: asText(value) }] : [];
  return value.map((block) => {
    if (typeof block === "string") return { type: "text", text: block };
    if (String(block?.type).includes("image")) return { type: "image" };
    return { type: "text", text: typeof block?.text === "string" ? block.text : asText(block) };
  });
}

const defined = (object) => Object.fromEntries(Object.entries(object).filter(([, value]) => value !== undefined));

// A message still streaming is built from its partial events in turn: each either
// gives the content so far or adds to the text it ends in.
function stream(before = [], chunk) {
  if (chunk.parts) return chunk.parts;
  const last = before.at(-1);
  return last?.type === "text"
    ? [...before.slice(0, -1), { type: "text", text: last.text + chunk.delta }]
    : [...before, { type: "text", text: chunk.delta }];
}

// One item out of two that turned out to be the same: it takes the place of the
// earlier, and the canonical one's content, unless only the other was committed.
function merge(canonical, temporary) {
  const [first, second] = canonical.seq < temporary.seq ? [canonical, temporary] : [temporary, canonical];
  const [weak, strong] = temporary.committed && !canonical.committed ? [canonical, temporary] : [temporary, canonical];
  const merged = { ...defined(weak), ...defined(strong), key: first.key, seq: first.seq, time: first.time };
  merged.keys = [...first.keys, ...second.keys];
  if (merged.request) merged.request = { ...weak.request, ...strong.request };
  // Neither message was committed, so each holds only some of the stream.
  if (merged.chunks && !merged.committed) {
    merged.chunks = [...(canonical.chunks ?? []), ...(temporary.chunks ?? [])].sort((a, b) => a.seq - b.seq);
    merged.parts = merged.chunks.reduce(stream, []);
  }
  return [Object.assign(first, merged), second];
}

// Folds events, in sequence order, into items placed where each first appeared.
// Events sharing an id update one item, whichever of them came first. An item's
// keys are those of every id it has gone by.
export function transcript(events) {
  const items = [];
  const byKey = new Map();
  const answers = new Map(); // request key -> its latest resolved event
  const item = (type, event, id, replaces) => {
    const key = `${type}:${id ?? `#${event.seq}`}`;
    let found = byKey.get(key);
    const former = replaces === undefined ? undefined : byKey.get(`${type}:${replaces}`);
    if (found && former && found !== former) {
      const [kept, dropped] = merge(found, former);
      items.splice(items.indexOf(dropped), 1);
      for (const [other, value] of byKey) if (value === dropped) byKey.set(other, kept);
      found = kept;
    }
    found ??= former;
    if (!found) {
      found = { type, key, keys: [], seq: event.seq, time: event.createdAt };
      items.push(found);
    }
    for (const known of replaces === undefined ? [key] : [key, `${type}:${replaces}`]) {
      byKey.set(known, found);
      if (!found.keys.includes(known)) found.keys.push(known);
    }
    return found;
  };
  for (const event of events) {
    const p = event.payload ?? {};
    switch (event.kind) {
      case "message": {
        const m = item("message", event, p.id, p.replaces);
        // A late partial never undoes the committed turn.
        if (m.committed && p.partial) break;
        m.role = p.role ?? m.role ?? "assistant";
        const chunk = typeof p.delta === "string" ? { seq: event.seq, delta: p.delta }
          : p.content !== undefined || p.text !== undefined ? { seq: event.seq, parts: parts(p.content ?? p.text) } : null;
        if (chunk) {
          m.parts = stream(m.parts, chunk);
          (m.chunks ??= []).push(chunk);
        }
        m.parts ??= [];
        m.partial = Boolean(p.partial);
        m.committed = !p.partial;
        break;
      }
      case "tool_call": {
        const t = item("tool", event, p.id, p.replaces);
        t.name = p.name ?? t.name;
        t.input = p.input ?? t.input;
        break;
      }
      case "tool_result": {
        const t = item("tool", event, p.id, p.replaces);
        t.done = true;
        t.error = Boolean(p.error);
        t.output = parts(p.output);
        break;
      }
      case "plan": {
        const plan = item("plan", event, p.id, p.replaces);
        plan.text = p.text ?? plan.text;
        plan.status = p.status ?? plan.status;
        break;
      }
      case "request": {
        const r = item("request", event, p.id, p.replaces);
        r.request = { ...r.request, ...p };
        break;
      }
      case "resolved":
        // Its request may not be known by this id yet, so answers are matched last.
        answers.set(`request:${p.id}`, { seq: event.seq, payload: p });
        break;
      case "notice":
        item("notice", event).text = asText(p.text);
        break;
      case "status":
        if (p.error) Object.assign(item("notice", event), { text: asText(p.error), failed: true });
        break;
    }
  }
  for (const r of items) {
    if (r.type !== "request") continue;
    const answer = r.keys.map((key) => answers.get(key)).filter(Boolean).sort((a, b) => a.seq - b.seq).at(-1);
    if (answer) r.resolved = answer.payload;
  }
  return items;
}

// Runs of consecutive tool calls become one activity cluster.
export function blocks(items) {
  const out = [];
  for (const next of items) {
    if (next.type !== "tool") out.push(next);
    else if (out.at(-1)?.type === "cluster") out.at(-1).tools.push(next);
    else out.push({ type: "cluster", key: `cluster:${next.key}`, tools: [next] });
  }
  return out;
}

// The one call a collapsed group shows: the most recently started one still
// running, or else the last. Nothing runs once the run has ended.
export const previewCall = (tools, ended) => (ended ? undefined : tools.findLast((tool) => !tool.done)) ?? tools.at(-1);

const PATCH_LINE = /^(\*\*\* (Begin|Add|Update|Delete|End)|diff --git |@@|--- |\+\+\+ )/m;

// Each line of a patch with how to mark it. A removed "-- x" reads "--- x", like
// the header of a file, so a hunk that gives its length is taken at its word, and
// elsewhere a header is a pair of lines.
export function diffLines(text) {
  const lines = text.replace(/\n$/, "").split("\n");
  let [before, after] = [0, 0]; // lines the hunk still holds of either side
  let header = false; // whether the last line was the first of such a pair
  const sign = (line) => line.startsWith("+") ? "add" : line.startsWith("-") ? "del" : "";
  return lines.map((line, i) => {
    const second = header && line.startsWith("+++ ");
    header = false;
    if ((before > 0 || after > 0) && /^([-+ \\]|$)/.test(line)) {
      const kind = sign(line);
      if (!line.startsWith("\\")) {
        if (kind !== "add") before--;
        if (kind !== "del") after--;
      }
      return { text: line, kind };
    }
    before = after = 0;
    if (line.startsWith("@@")) {
      const size = line.match(/^@@ -\d+(?:,(\d+))? \+\d+(?:,(\d+))? @@/);
      if (size) [before, after] = [Number(size[1] ?? 1), Number(size[2] ?? 1)];
      return { text: line, kind: "hunk" };
    }
    header = line.startsWith("--- ") && Boolean(lines[i + 1]?.startsWith("+++ "));
    return { text: line, kind: header || second || /^(\*\*\*|diff --git |index )/.test(line) ? "file" : sign(line) };
  });
}

export const countChanges = (diff) => ({
  added: diff.filter((line) => line.kind === "add").length,
  removed: diff.filter((line) => line.kind === "del").length,
});

// How many changes one search for shared lines goes through before it settles for
// the furthest it got and goes on from there, so that no edit takes long.
const SEARCH = 1000;

// The lines two texts share in order, as pairs of their indexes: the longest such
// run, unless a stretch of them differs in more than SEARCH lines. This is Myers'
// greedy diff, whose cost follows the number of changes, not of equal lines.
function sharedLines(a, b) {
  // A line only one side has is a change wherever it is, so it is left out.
  const common = (lines, other) => {
    const known = new Set(other);
    return lines.map((_, i) => i).filter((i) => known.has(lines[i]));
  };
  const [as, bs] = [common(a, b), common(b, a)];
  const pairs = [];
  let [i, j] = [0, 0];
  while (i < as.length && j < bs.length) {
    const [width, height] = [as.length - i, bs.length - j];
    // trace[d][k + d] is how far into a the best path of d changes gets that is k
    // further into a than into b, or -1 if there is none.
    const trace = [];
    const step = (d, k) => {
      if (!d) return 0;
      const before = trace[d - 1];
      const skipA = before[k + d - 2] ?? -1; // from k - 1
      const skipB = before[k + d] ?? -1; // from k + 1
      return Math.max(skipA >= 0 && skipA < width ? skipA + 1 : -1, skipB >= 0 && skipB - k <= height ? skipB : -1);
    };
    let end = null; // the furthest point of the last round, as { d, k, x }
    for (let d = 0; d <= SEARCH && !(end?.x === width && end.x - end.k === height); d++) {
      const reach = new Int32Array(2 * d + 1).fill(-1);
      end = null;
      for (let k = -d; k <= d; k += 2) {
        let x = step(d, k);
        if (x < 0) continue;
        while (x < width && x - k < height && a[as[i + x]] === b[bs[j + x - k]]) x++;
        reach[k + d] = x;
        if (!end || 2 * x - k > 2 * end.x - end.k) end = { d, k, x };
      }
      trace.push(reach);
    }
    const found = [];
    for (let { d, k, x } = end; d >= 0; d--) {
      const start = step(d, k);
      while (x > start) found.push([as[i + --x], bs[j + x - k]]);
      // Back along the change that led here.
      if (d) {
        const skippedA = trace[d - 1][k + d - 2] === start - 1 && start > 0;
        x = skippedA ? start - 1 : start;
        k += skippedA ? -1 : 1;
      }
    }
    for (const pair of found.reverse()) pairs.push(pair);
    [i, j] = [i + end.x, j + end.x - end.k];
  }
  return pairs;
}

// The diff lines of a replacement. Edits quote lines around the change to place
// it, so what both sides share is context, not a change.
function replacement(before, after) {
  // A line includes the break that ends it. Where neither side ends in one, the
  // same text follows both in the file, so their last lines end alike.
  const alike = !before.endsWith("\n") && !after.endsWith("\n");
  const split = (text) => (alike && text ? `${text}\n` : text).match(/[^\n]*\n|[^\n]+/g) ?? [];
  const [a, b] = [split(before), split(after)];
  const out = [];
  const add = (sign, line, kind) => {
    out.push({ text: sign + line.replace(/\n$/, ""), kind });
    if (!line.endsWith("\n")) out.push({ text: "\\ No line break at the end", kind: "hunk" });
  };
  let [i, j] = [0, 0];
  for (const [nextI, nextJ] of [...sharedLines(a, b), [a.length, b.length]]) {
    while (i < nextI) add("-", a[i++], "del");
    while (j < nextJ) add("+", b[j++], "add");
    if (i < a.length) add(" ", a[i], "");
    [i, j] = [nextI + 1, nextJ + 1];
  }
  return out;
}

// The files a patch names. One it deletes has only its old path.
function patchFiles(diff) {
  return diff.filter((line) => line.kind === "file").map(({ text }, i, headers) => {
    const named = /^\+\+\+ \/dev\/null(\t|$)/.test(text) ? headers[i - 1]?.text.match(/^--- (?:a\/)?([^\t]+)/)
      : text.match(/^(?:\*\*\* (?:Add|Update|Delete) File: |\+\+\+ (?:b\/)?)([^\t]+)/);
    return named?.[1];
  }).filter(Boolean);
}

// The fields of an input, with line breaks as such rather than escaped.
function fields(input) {
  const entries = Object.entries(input);
  if (entries.length === 1 && typeof entries[0][1] === "string") return entries[0][1];
  return entries.map(([name, value]) => {
    const text = typeof value === "string" ? value : JSON.stringify(value, null, 2);
    return `${name}:${text.includes("\n") ? "\n" : " "}${text}`;
  }).join("\n");
}

// What a tool was asked to do: a short subject, and the full input as diff lines
// for patches and edits, or else as text, which is empty if the subject says it all.
// The diff of an edit is only worked out when it is read.
export function toolInput(input) {
  const o = input && typeof input === "object" ? input : {};
  const path = o.file_path ?? o.path ?? o.filePath;
  const patch = typeof input === "string" && PATCH_LINE.test(input) ? input : o.patch ?? o.patchText ?? o.diff;
  if (typeof patch === "string") {
    const diff = diffLines(patch);
    return { subject: asText(path ?? patchFiles(diff).join(", ")), diff };
  }
  const before = o.old_string ?? o.oldString;
  const after = o.new_string ?? o.newString;
  if (typeof before === "string" && typeof after === "string") {
    return { subject: asText(path), get diff() { return replacement(before, after); } };
  }
  const main = o.command ?? o.cmd ?? path ?? o.pattern ?? o.query ?? o.url ?? o.description ?? "";
  const subject = asText(Array.isArray(main) ? main.join(" ") : main).split("\n")[0];
  const text = input === o && !Array.isArray(input) ? fields(input) : asText(input);
  return { subject, text: text === subject ? "" : text };
}

export const looksLikeDiff = (text) => /^(diff --git |\*\*\* Begin Patch|@@ )|^--- .*\n\+\+\+ /m.test(text);

// Only these may become links. Anything else, relative targets included, stays text.
export function safeHref(url) {
  return /^(https?:\/\/|mailto:)[^\s]+$/i.test(url) ? url : null;
}

const INLINE = /(`+)([\s\S]*?[^`])\1(?!`)|(!?)\[((?:[^\[\]]|\[[^\]]*\])*)\]\(\s*<?([^()\s<>]*(?:\([^()\s]*\)[^()\s<>]*)*)>?(?:\s+"[^"]*")?\s*\)|\*\*([\s\S]+?)\*\*|(?<![\w*])\*([^\s*](?:[^*]*[^\s*])?)\*(?![\w*])|\bhttps?:\/\/[^\s<>()\[\]"'`]*[^\s<>()\[\]"'`.,;:!?*]/g;

// Inline nodes: plain strings and { type, ... }.
export function inline(text) {
  const out = [];
  let end = 0;
  for (const m of text.matchAll(INLINE)) {
    if (m.index > end) out.push(text.slice(end, m.index));
    end = m.index + m[0].length;
    if (m[1]) out.push({ type: "code", text: m[2] });
    else if (m[5] !== undefined) {
      if (m[3]) out.push(`[image: ${m[4] || "no description"}]`);
      else if (safeHref(m[5])) out.push({ type: "link", href: m[5], children: inline(m[4]) });
      else out.push(m[0]);
    } else if (m[6] !== undefined) out.push({ type: "strong", children: inline(m[6]) });
    else if (m[7] !== undefined) out.push({ type: "em", children: inline(m[7]) });
    else out.push({ type: "link", href: m[0], children: [m[0]] });
  }
  if (end < text.length) out.push(text.slice(end));
  return out;
}

const FENCE = /^ {0,3}(`{3,}|~{3,})\s*([\w+-]*)/;
const HEADING = /^(#{1,6})\s+(.*)$/;
const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
const QUOTE = /^ {0,3}>\s?/;
const DIVIDER = /^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$/;
const cells = (line) => line.trim().replace(/^\||\|$/g, "").split("|").map((cell) => inline(cell.trim()));

// Block nodes of a Markdown text. Raw HTML has no meaning here and stays text.
export function markdown(text) {
  const lines = String(text ?? "").replace(/\r\n?/g, "\n").split("\n");
  const out = [];
  let i = 0;
  const startsBlock = (line) => FENCE.test(line) || HEADING.test(line) || ITEM.test(line) || QUOTE.test(line);
  while (i < lines.length) {
    const line = lines[i];
    let m;
    if (!line.trim()) i++;
    else if ((m = line.match(FENCE))) {
      const body = [];
      // An unclosed fence, as while streaming, runs to the end.
      for (i++; i < lines.length && !lines[i].trim().startsWith(m[1]); i++) body.push(lines[i]);
      i++;
      out.push({ type: "pre", lang: m[2], text: body.join("\n") });
    } else if ((m = line.match(HEADING))) {
      out.push({ type: "heading", level: m[1].length, children: inline(m[2]) });
      i++;
    } else if (QUOTE.test(line)) {
      const body = [];
      for (; i < lines.length && QUOTE.test(lines[i]); i++) body.push(lines[i].replace(QUOTE, ""));
      out.push({ type: "quote", blocks: markdown(body.join("\n")) });
    } else if (ITEM.test(line)) {
      const first = line.match(ITEM);
      const ordered = /\d/.test(first[2]);
      const items = [];
      while (i < lines.length && (m = lines[i].match(ITEM)) && m[1].length <= first[1].length && /\d/.test(m[2]) === ordered) {
        const body = [m[3]];
        // Indented lines, nested lists and fences included, belong to the item.
        for (i++; i < lines.length; i++) {
          const indent = lines[i].length - lines[i].trimStart().length;
          const resumes = !lines[i].trim() && /^\s/.test(lines[i + 1] ?? "") && lines[i + 1].trim();
          if (indent <= first[1].length && !resumes) break;
          body.push(lines[i].slice(Math.min(indent, first[1].length + first[2].length + 1)));
        }
        items.push(markdown(body.join("\n")));
        if (!lines[i]?.trim() && ITEM.test(lines[i + 1] ?? "")) i++;
      }
      out.push({ type: "list", ordered, start: ordered ? parseInt(first[2], 10) : 1, items });
    } else if (line.includes("|") && DIVIDER.test(lines[i + 1] ?? "") && lines[i + 1].includes("-")) {
      const head = cells(line);
      const rows = [];
      for (i += 2; i < lines.length && lines[i].includes("|"); i++) rows.push(cells(lines[i]));
      out.push({ type: "table", head, rows });
    } else {
      const body = [line];
      for (i++; i < lines.length && lines[i].trim() && !startsBlock(lines[i]); i++) body.push(lines[i]);
      out.push({ type: "p", children: inline(body.join("\n")) });
    }
  }
  return out;
}

export function elapsed(ms) {
  const s = Math.max(0, Math.floor(ms / 1000));
  const m = Math.floor(s / 60);
  if (m >= 60) return `${Math.floor(m / 60)}h ${String(m % 60).padStart(2, "0")}m`;
  return m ? `${m}m ${String(s % 60).padStart(2, "0")}s` : `${s}s`;
}

// A local date such as "Dec 6 · 11:14", with the year unless it is the current one.
export function shortDate(value, now = new Date()) {
  const date = new Date(value);
  const year = date.getFullYear() === now.getFullYear() ? undefined : "numeric";
  const day = date.toLocaleDateString("en-US", { month: "short", day: "numeric", year });
  return `${day} · ${date.toLocaleTimeString("en-US", { hour: "2-digit", minute: "2-digit", hourCycle: "h23" })}`;
}

// When a run happened: its start, and once ended its end and duration, such as
// "Dec 7 · 16:05–16:43 · 38m".
export function runTimes(start, end, now = new Date()) {
  const from = shortDate(start, now);
  if (!end) return from;
  const to = shortDate(end, now);
  const [day, time] = [to.slice(0, to.lastIndexOf(" · ")), to.slice(to.lastIndexOf(" · ") + 3)];
  const span = from.startsWith(`${day} · `) ? `${from}–${time}` : `${from} – ${to}`;
  const minutes = Math.floor((Date.parse(end) - Date.parse(start)) / 60000);
  const took = minutes < 1 ? "<1m" : minutes < 60 ? `${minutes}m`
    : `${Math.floor(minutes / 60)}h ${String(minutes % 60).padStart(2, "0")}m`;
  return `${span} · ${took}`;
}
