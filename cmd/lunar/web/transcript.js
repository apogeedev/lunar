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

// How Lunar's own briefing to an agent begins. Codex runs used to record it as a
// notice, and saved events are never rewritten.
const BRIEFING = "You were started from Lunar on card ";

// The first line of the instructions that a bug report is sent with, and the end
// of their last line; a blank line and the report follow. bugreport_test.go holds
// both to bug_report.md.
const INSTRUCTIONS_START = "help me debug lunar. Investigate only.";
const INSTRUCTIONS_END = "That is the only change you may make.";

// A user's message without the instructions Lunar put before a bug report. Only
// for display: a message being sent is matched to its round by the full text.
export function withoutInstructions(text) {
  if (!text.startsWith(`${INSTRUCTIONS_START}\n`)) return text;
  const end = `${INSTRUCTIONS_END}\n\n`;
  const at = text.indexOf(end);
  return at < 0 ? text : text.slice(at + end.length);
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
        if (asText(p.text).startsWith(BRIEFING)) break;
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

// The length of the longest run of lines that a shares, in order, with the first
// j of b, for every j. One bit per line of b holds whether the length stays the
// same there, so that a step handles 32 lines at once (Hyyrö's bit-parallel
// method) and the cost does not depend on what the lines are.
function sharedLengths(a, b) {
  const words = Math.ceil(b.length / 32);
  const places = new Map(); // where each line is in b
  b.forEach((line, j) => places.has(line) ? places.get(line).push(j) : places.set(line, [j]));
  const mark = (mask, at) => { for (const j of at) mask[j >> 5] |= 1 << (j & 31); };
  const masks = new Map(); // of the lines that b repeats so often that it pays to keep them
  const scratch = new Uint32Array(words);
  const same = new Uint32Array(words).fill(0xffffffff);
  for (const line of a) {
    const at = places.get(line);
    if (!at) continue;
    let mask = masks.get(line);
    if (!mask) {
      mask = at.length > words ? new Uint32Array(words) : scratch;
      mark(mask, at);
      if (mask !== scratch) masks.set(line, mask);
    }
    let carry = 0;
    for (let w = at[0] >> 5; w < words; w++) {
      const matched = (same[w] & mask[w]) >>> 0;
      const sum = same[w] + matched + carry;
      carry = sum > 0xffffffff ? 1 : 0;
      same[w] = sum | (same[w] & ~mask[w]);
    }
    if (mask === scratch) for (const j of at) scratch[j >> 5] = 0;
  }
  const lengths = new Int32Array(b.length + 1);
  for (let j = 0; j < b.length; j++) lengths[j + 1] = lengths[j] + (same[j >> 5] >>> (j & 31) & 1 ? 0 : 1);
  return lengths;
}

// The lines two texts share in order, as pairs of their indexes: always the
// longest such run, found by halving a and splitting b where the halves share
// the most (Hirschberg's method).
function sharedLines(a, b) {
  // Numbers compare faster than lines. A line only one side has is a change
  // wherever it is, so it is left out.
  const ids = new Map();
  const number = (line) => ids.get(line) ?? (ids.set(line, ids.size), ids.size - 1);
  const [an, bn] = [a.map(number), b.map(number)];
  const common = (lines, other) => {
    const known = new Set(other);
    return lines.map((_, i) => i).filter((i) => known.has(lines[i]));
  };
  const [as, bs] = [common(an, bn), common(bn, an)];
  const [from, to] = [Int32Array.from(as, (i) => an[i]), Int32Array.from(bs, (j) => bn[j])];
  const pairs = [];
  const find = (i, iEnd, j, jEnd) => {
    while (i < iEnd && j < jEnd && from[i] === to[j]) pairs.push([as[i++], bs[j++]]);
    let tail = 0;
    while (i < iEnd - tail && j < jEnd - tail && from[iEnd - tail - 1] === to[jEnd - tail - 1]) tail++;
    [iEnd, jEnd] = [iEnd - tail, jEnd - tail];
    if (iEnd - i === 1) {
      const at = to.subarray(j, jEnd).indexOf(from[i]);
      if (at >= 0) pairs.push([as[i], bs[j + at]]);
    } else if (i < iEnd && j < jEnd) {
      const middle = (i + iEnd) >> 1;
      const right = to.subarray(j, jEnd);
      const head = sharedLengths(from.subarray(i, middle), right);
      const rest = sharedLengths(from.slice(middle, iEnd).reverse(), right.slice().reverse());
      let split = 0;
      for (let k = 1; k < head.length; k++) {
        if (head[k] + rest[right.length - k] > head[split] + rest[right.length - split]) split = k;
      }
      find(i, middle, j, j + split);
      find(middle, iEnd, j + split, jEnd);
    }
    for (let k = 0; k < tail; k++) pairs.push([as[iEnd + k], bs[jEnd + k]]);
  };
  find(0, from.length, 0, to.length);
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

// The first line of a text input that tells what it does: neither blank nor the
// settings Codex puts ahead of a script.
const SETTINGS_LINE = /^\s*\/\/\s*@exec:\s*\{.*\}\s*$/;
const LINE_BREAK = /\r\n|[\n\r\u2028\u2029]/; // all that end a line in JavaScript
const firstLine = (text) => text.split(LINE_BREAK).find((line) => line.trim() && !SETTINGS_LINE.test(line)) ?? "";

// What a tool was asked to do: a short subject, and the full input as diff lines
// for patches and edits, or else as text, which is empty if the subject says it all.
// The diff of an edit is only worked out when it is read.
export function toolInput(input) {
  const o = input && typeof input === "object" ? input : {};
  const path = o.file_path ?? o.path ?? o.filePath;
  const patch = typeof input === "string" && PATCH_LINE.test(input) ? input : o.patch ?? o.patchText ?? o.diff;
  if (typeof patch === "string") {
    const diff = diffLines(patch);
    const subject = asText(path ?? patchFiles(diff).join(", "));
    return { subject: subject || (patch === input ? firstLine(input) : ""), diff };
  }
  const before = o.old_string ?? o.oldString;
  const after = o.new_string ?? o.newString;
  if (typeof before === "string" && typeof after === "string") {
    return { subject: asText(path), get diff() { return replacement(before, after); } };
  }
  if (typeof input === "string") {
    const subject = firstLine(input);
    return { subject, text: input.trim() === subject.trim() ? "" : input };
  }
  const main = o.command ?? o.cmd ?? path ?? o.pattern ?? o.query ?? o.url ?? o.description ?? "";
  const subject = asText(Array.isArray(main) ? main.join(" ") : main).split("\n")[0];
  const text = input === o && !Array.isArray(input) ? fields(input) : asText(input);
  return { subject, text: text === subject ? "" : text };
}

export const looksLikeDiff = (text) => /^(diff --git |\*\*\* Begin Patch|@@ )|^--- .*\n\+\+\+ /m.test(text);

// Only these may become links. Anything else is a file or stays text.
export function safeHref(url) {
  return /^(https?:\/\/|mailto:)[^\s]+$/i.test(url) ? url : null;
}

const INLINE = /(`+)([\s\S]*?[^`])\1(?!`)|(!?)\[((?:[^\[\]]|\[[^\]]*\])*)\]\(\s*(?:<([^<>\n]*)>|<?([^()\s<>]*(?:\([^()\s]*\)[^()\s<>]*)*)>?)(?:\s+"[^"]*")?\s*\)|\*\*([\s\S]+?)\*\*|(?<![\w*])\*([^\s*](?:[^*]*[^\s*])?)\*(?![\w*])|\bhttps?:\/\/[^\s<>()\[\]"'`]*[^\s<>()\[\]"'`.,;:!?*]/g;

// The label of a button, which can hold no link of its own.
const unlinked = (nodes) => nodes.flatMap((node) => !node.children ? node
  : node.href || node.target ? unlinked(node.children) : { ...node, children: unlinked(node.children) });

// Whether a link's target is a local path, absolute or relative: neither empty, nor
// another host, an anchor, a query or a URL with a scheme. The line it may end in
// goes first, as main.go:12 would otherwise have the scheme "main.go:".
const FILE_LINE = /(?::(\d+)(?::\d+)?|#L(\d+)(?:C\d+)?)$/;

function isPath(target) {
  const path = target.trim().replace(FILE_LINE, "");
  return path !== "" && !/^(\/\/|[#?]|[a-z][a-z\d+.-]*:)/i.test(path);
}

// Detect an anchor only if the reader opened the spelling with the suffix
// stripped. It tries literal paths and percent-decoded spellings as well.
export function linkedLine(target, path, cwd) {
  const anchor = FILE_LINE.exec(target);
  if (!anchor) return null;
  const absolute = (name) => "/" + (name.startsWith("/") ? name : `${cwd}/${name}`)
    .split("/").filter((part) => part && part !== ".").join("/");
  const bare = target.slice(0, anchor.index);
  const line = Number(anchor[1] ?? anchor[2]);
  if (line < 1 || !Number.isSafeInteger(line)) return null;
  if (path === absolute(target)) return null;
  if (path === absolute(bare)) return line;
  try {
    if (path === absolute(decodeURIComponent(target))) return null;
    if (path === absolute(decodeURIComponent(bare))) return line;
  } catch {
    // An invalid percent escape can still be part of a literal filename.
  }
  return null;
}

// Inline nodes: plain strings and { type, ... }. A link to a path is a file,
// with its target as written; the server decides what it opens.
export function inline(text) {
  const out = [];
  let end = 0;
  for (const m of text.matchAll(INLINE)) {
    if (m.index > end) out.push(text.slice(end, m.index));
    end = m.index + m[0].length;
    if (m[1]) out.push({ type: "code", text: m[2] });
    else if (m[4] !== undefined) {
      const target = m[5] ?? m[6]; // in angle brackets, where a path may have spaces, or not
      if (m[3]) out.push(`[image: ${m[4] || "no description"}]`);
      else if (safeHref(target)) out.push({ type: "link", href: target, children: inline(m[4]) });
      else if (isPath(target) && m[4].trim()) out.push({ type: "file", target, children: unlinked(inline(m[4])) });
      else out.push(m[0]);
    } else if (m[7] !== undefined) out.push({ type: "strong", children: inline(m[7]) });
    else if (m[8] !== undefined) out.push({ type: "em", children: inline(m[8]) });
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
