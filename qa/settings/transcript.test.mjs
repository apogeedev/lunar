import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { blocks, countChanges, diffLines, elapsed, linkedLine, markdown, previewCall, runTimes, safeHref, shortDate, toolInput, transcript, withoutInstructions } from "../../cmd/lunar/web/transcript.js";

const events = (...list) => list.map(([kind, payload], i) => ({ seq: i + 1, kind, payload }));

test("file links jump only when the reader strips a line suffix", () => {
  const cwd = "/srv/project";
  for (const [target, path, line] of [
    ["main.go:12", "/srv/project/main.go", 12],
    ["/srv//project/./main.go:12:3", "/srv/project/main.go", 12],
    ["./a%20b.js#L9C4", "/srv/project/a b.js", 9],
    ["main.go#L3", "/srv/project/main.go#L3", null],
    ["a%20b.js:8", "/srv/project/a b.js:8", null],
    ["a%20b.js:8", "/srv/project/a%20b.js", 8],
    ["a%3A8:8", "/srv/project/a:8", 8],
    ["a%ZZ:10", "/srv/project/a%ZZ", 10],
    ["main.go:0", "/srv/project/main.go", null],
    ["main.go:999999999999999999999", "/srv/project/main.go", null],
  ]) assert.equal(linkedLine(target, path, cwd), line, target);
});

test("partial text and the committed turn make one bubble, in first-seen order", () => {
  const items = transcript(events(
    ["message", { id: "tmp", role: "user", text: "hi" }],
    ["message", { id: "a", delta: "Hel", partial: true }],
    ["message", { id: "u1", replaces: "tmp", role: "user", text: "hi" }],
    ["message", { id: "a", delta: "lo", partial: true }],
    ["message", { id: "a", role: "assistant", text: "Hello." }],
    ["message", { id: "a", text: "Hel", partial: true }],
  ));
  assert.deepEqual(items.map((m) => [m.role, m.parts[0].text, m.partial]), [["user", "hi", false], ["assistant", "Hello.", false]]);
});

test("parallel and out-of-order tool results pair by id and cluster", () => {
  const items = transcript(events(
    ["tool_call", { id: "1", name: "Bash", input: { command: "ls" } }],
    ["tool_call", { id: "2", name: "custom__thing", input: { a: 1 } }],
    ["tool_result", { id: "3", output: "early" }],
    ["tool_result", { id: "2", output: [{ type: "image" }, { type: "text", text: "two" }] }],
    ["tool_result", { id: "1", output: "boom", error: true }],
    ["tool_call", { id: "3", name: "Read" }],
    ["message", { id: "m", text: "done" }],
  ));
  const [cluster, message] = blocks(items);
  assert.equal(message.type, "message");
  assert.deepEqual(cluster.tools.map((t) => [t.name, t.done, t.error]), [["Bash", true, true], ["custom__thing", true, false], ["Read", true, false]]);
  assert.equal(cluster.tools[1].output[0].type, "image");
});

test("a recorded briefing is left out, and only that", () => {
  const briefing = "You were started from Lunar on card x-1, in the Draft column.";
  const items = transcript(events(
    ["notice", { text: `${briefing}\n\nLunar run: r` }],
    ["message", { id: "u", role: "user", text: `${briefing} Why?` }],
    ["notice", { text: "The earlier conversation was sent along with this message." }],
    ["notice", { text: "Interrupted" }],
    ["notice", { text: `Quoted: ${briefing}` }],
    ["status", { state: "idle", error: "model overloaded" }],
  ));
  assert.deepEqual(items.map((i) => [i.type, i.text ?? i.parts[0].text]), [
    ["message", `${briefing} Why?`],
    ["notice", "The earlier conversation was sent along with this message."],
    ["notice", "Interrupted"],
    ["notice", `Quoted: ${briefing}`],
    ["notice", "model overloaded"],
  ]);
});

test("the instructions before a bug report are left out, and only those", () => {
  const template = readFileSync(new URL("../../cmd/lunar/bug_report.md", import.meta.url), "utf8");
  const sent = (report) => template.replace("{{.Description}}", () => report).trimEnd();
  const report = "The board is blank\n\n  after a reload\nEvery time";
  assert.equal(withoutInstructions(sent(report)), report);
  // A report that quotes them stays whole.
  assert.equal(withoutInstructions(sent(sent(report))), sent(report));
  for (const text of [
    "", "The board is blank\n\nafter a reload",
    `Why was this sent?\n\n${sent(report)}`,
    ` ${sent(report)}`,
    "help me debug lunar. Investigate only.",
    "help me debug lunar. Investigate only.\nThe board is blank\n\nafter a reload",
    "That is the only change you may make.\n\nThe board is blank",
  ]) assert.equal(withoutInstructions(text), text);
});

test("answers, plans, notices and model errors are recorded", () => {
  const items = transcript(events(
    ["request", { id: "tmp", type: "question", questions: [{ question: "Q" }] }],
    ["request", { id: "q", replaces: "tmp" }],
    ["resolved", { id: "q", answers: [{ selected: ["B"] }] }],
    ["plan", { id: "p", text: "1. Go" }],
    ["plan", { id: "p", status: "approved" }],
    ["notice", { text: "Task done" }],
    ["status", { state: "idle", error: "model overloaded" }],
    ["status", { state: "working" }],
  ));
  assert.deepEqual(items.map((i) => i.type), ["request", "plan", "notice", "notice"]);
  assert.deepEqual(items[0].resolved.answers[0].selected, ["B"]);
  assert.deepEqual([items[1].text, items[1].status, items[3].failed], ["1. Go", "approved", true]);
});

test("patches and edits keep their paths and diff lines", () => {
  const patch = toolInput({ patch: "*** Begin Patch\n*** Update File: src/a.js\n@@\n-old\n+new\n*** End Patch" });
  assert.equal(patch.subject, "src/a.js");
  assert.deepEqual(patch.diff.map((l) => l.kind), ["file", "file", "hunk", "del", "add", "file"]);
  assert.equal(toolInput({ patchText: "*** Begin Patch\n*** Add File: c.js\n+x\n*** End Patch" }).subject, "c.js"); // OpenCode
  const edit = toolInput({ file_path: "b.txt", old_string: "x", new_string: "y" });
  assert.deepEqual([edit.subject, ...edit.diff.map((l) => l.text)], ["b.txt", "-x", "+y"]);
});

test("only http, https and mailto become links, and HTML stays text", () => {
  for (const url of ["javascript:alert(1)", "JAVASCRIPT:alert(1)", "data:text/html,x", "//evil", "/api/session", "vbscript:x"]) {
    assert.equal(safeHref(url), null, url);
    assert.ok(!JSON.stringify(markdown(`[go](${url})`)).includes('"link"'), url);
  }
  assert.deepEqual(markdown("<img src=x onerror=alert(1)>"), [{ type: "p", children: ["<img src=x onerror=alert(1)>"] }]);
  assert.equal(markdown("see https://example.com/a.")[0].children[1].href, "https://example.com/a");
});

test("links to local paths become files", () => {
  const only = (text) => {
    const [{ children }, ...rest] = markdown(text);
    assert.deepEqual([children.length, rest.length], [1, 0], text);
    return children[0];
  };
  for (const target of ["/a/README.md", "/a/b.go:12", "/a/b.go:12:3", "/a/b.go#L12", "/a/b.go#L12C3", "/a/my%20repo/a.md", "/a/b(1).md", "/api/session",
    "a.md", "./a.md", "../a.md", "docs/a.md", "main.go:12", "main.go:12:3", "a.md#L12", "a.md#L12C3", "my%20file.md", "docs/"]) {
    const file = { type: "file", target, children: ["b"] };
    assert.deepEqual(only(`[b](${target})`), file);
    assert.deepEqual(only(`[b](<${target}>)`), file);
    assert.deepEqual(only(`[b](${target} "title")`), file);
  }
  assert.deepEqual(only("[b](</a/my repo/a (1.md:12>)"), { type: "file", target: "/a/my repo/a (1.md:12", children: ["b"] });
  for (const target of ["./my file.md", "a b.md", "a b.go:12"]) {
    assert.deepEqual(only(`[b](<${target}>)`), { type: "file", target, children: ["b"] });
  }
  const [file, ...prose] = markdown("[View board](./Board.md), including details.")[0].children;
  assert.deepEqual(file, { type: "file", target: "./Board.md", children: ["View board"] });
  assert.deepEqual(prose, [", including details."]);
  assert.deepEqual(only("[`a.md` **x**](/a.md)").children, [{ type: "code", text: "a.md" }, " ", { type: "strong", children: ["x"] }]);
  // A button holds no link.
  assert.deepEqual(only("[see **https://example.com**](/a.md)").children, ["see ", { type: "strong", children: ["https://example.com"] }]);
  assert.deepEqual(only("[b](https://example.com/README.md)"), { type: "link", href: "https://example.com/README.md", children: ["b"] });
  assert.deepEqual(only("[b](<https://example.com>)"), { type: "link", href: "https://example.com", children: ["b"] });
  // Everything else stays as written.
  for (const text of ["[b](//host/a.md)", "[b](<//host/a b.md>)", "[b](file:///a.md)", "[b](<file:///a b.md>)", "[b](#a)", "[b](#L12)", "[b](?a)", "[b](<>)", "[b](< >)",
    "[b](/a b.md)", "[b](javascript:/a)", "[b](data:/a)", "[b]()", "[](/a.md)", "[](a.md)", "[b](vscode://file/a.md:12)", "[b](<javascript:alert(1)>)", "[b](a b.md)", "a.md", "/a/README.md", "`[b](/a.md)`"]) {
    assert.ok(!/"(file|link)"/.test(JSON.stringify(markdown(text))), text);
  }
  assert.deepEqual(markdown("![b](/a.png)")[0].children, ["[image: b]"]);
});

test("markdown blocks", () => {
  const nodes = markdown("# T\n\n- a\n  - b\n- `c`\n\n```js\n<x>\n```\n\n|h|i|\n|-|-|\n|1|2|\n\n```\nopen");
  assert.deepEqual(nodes.map((n) => n.type), ["heading", "list", "pre", "table", "pre"]);
  assert.equal(nodes[1].items.length, 2);
  assert.equal(nodes[1].items[0][1].type, "list");
  assert.equal(nodes[2].text, "<x>");
  assert.equal(elapsed(64000), "1m 04s");
});

test("a late link between two ids merges their items", () => {
  const temporary = ["message", { id: "tmp", role: "user", text: "hi" }];
  const canonical = ["message", { id: "u", role: "user", text: "hi!" }];
  const link = ["message", { id: "u", replaces: "tmp" }];
  for (const order of [[temporary, canonical], [canonical, temporary]]) {
    const items = transcript(events(...order, ["notice", { text: "n" }], link));
    assert.deepEqual(items.map((i) => i.type), ["message", "notice"]);
    assert.deepEqual([items[0].seq, items[0].parts[0].text], [1, "hi!"]);
  }

  const call = ["tool_call", { id: "tmp", name: "Bash", input: { command: "ls" } }];
  const result = ["tool_result", { id: "c", output: "done" }];
  for (const order of [[call, result], [result, call]]) {
    const items = transcript(events(...order, ["tool_call", { id: "c", replaces: "tmp" }]));
    assert.deepEqual(items.map((t) => [t.name, t.done, t.output[0].text]), [["Bash", true, "done"]]);
  }

  const [only, ...rest] = transcript(events(
    ["message", { id: "tmp", text: "Whole." }],
    ["message", { id: "a", delta: "Who", partial: true }],
    ["message", { id: "a", replaces: "tmp", delta: "le", partial: true }],
  ));
  assert.deepEqual([only.parts[0].text, only.partial, rest.length], ["Whole.", false, 0]);
});

test("linking two streams keeps the text of both in order", () => {
  const say = (id, delta, more) => ["message", { id, delta, partial: true, ...more }];
  const text = (...list) => transcript(events(...list)).map((m) => m.parts[0].text);
  assert.deepEqual(text(say("tmp", "Opening "), say("u", "middle "), say("u", "end", { replaces: "tmp" })), ["Opening middle end"]);
  assert.deepEqual(text(say("u", "a"), say("tmp", "b"), say("u", "c"), say("tmp", "d"), say("u", "e", { replaces: "tmp" })), ["abcde"]);
  // A partial that gives the whole text so far supersedes what came before it.
  const whole = ["message", { id: "u", text: "ab", partial: true }];
  assert.deepEqual(text(say("tmp", "a"), whole, say("u", "c", { replaces: "tmp" })), ["abc"]);
});

test("a text delta keeps the other blocks of its message", () => {
  const opening = ["message", { id: "tmp", content: [{ type: "image" }, { type: "text", text: "Opening " }], partial: true }];
  const more = (id, extra) => ["message", { id, delta: "continuation", partial: true, ...extra }];
  const whole = [{ type: "image" }, { type: "text", text: "Opening continuation" }];
  assert.deepEqual(transcript(events(opening, more("tmp")))[0].parts, whole);
  assert.deepEqual(transcript(events(opening, more("m"), ["message", { id: "m", replaces: "tmp", partial: true }]))[0].parts, whole);
  const after = transcript(events(["message", { id: "a", content: [{ type: "image" }], partial: true }], more("a")))[0].parts;
  assert.deepEqual(after, [{ type: "image" }, { type: "text", text: "continuation" }]);
});

test("an answer finds its request under any id, in any order", () => {
  const ask = (id, extra) => ["request", { id, type: "question", ...extra }];
  const answer = (id) => ["resolved", { id, answers: [{ selected: ["B"] }] }];
  for (const order of [
    [ask("tmp"), answer("q"), ask("q", { replaces: "tmp" })],
    [ask("tmp"), answer("tmp"), ask("q", { replaces: "tmp" })],
    [answer("q"), ask("tmp"), ask("q", { replaces: "tmp" })],
    [ask("q", { replaces: "tmp" }), answer("tmp")],
  ]) {
    const items = transcript(events(...order));
    assert.equal(items.length, 1);
    assert.deepEqual(items[0].resolved?.answers[0].selected, ["B"]);
  }
});

test("card dates are local, 24-hour, and name only another year", () => {
  const now = new Date(2026, 11, 8);
  assert.equal(shortDate(new Date(2026, 11, 6, 16, 4), now), "Dec 6 · 16:04");
  assert.equal(shortDate(new Date(2026, 0, 1, 0, 5).toISOString(), now), "Jan 1 · 00:05");
  assert.equal(shortDate(new Date(2025, 11, 31, 9, 30), now), "Dec 31, 2025 · 09:30");
});

test("a run's times give its start, end and duration", () => {
  const now = new Date(2026, 11, 8);
  const at = (day, hour, minute) => new Date(2026, 11, day, hour, minute).toISOString();
  assert.equal(runTimes(at(7, 16, 5), undefined, now), "Dec 7 · 16:05");
  assert.equal(runTimes(at(7, 16, 5), at(7, 16, 43), now), "Dec 7 · 16:05–16:43 · 38m");
  assert.equal(runTimes(at(7, 23, 50), at(8, 1, 55), now), "Dec 7 · 23:50 – Dec 8 · 01:55 · 2h 05m");
  assert.equal(runTimes(at(7, 9, 0), at(7, 9, 0), now), "Dec 7 · 09:00–09:00 · <1m");
});

test("a closed group shows the call started last that still runs, or else its last", () => {
  const calls = (...done) => done.map((d, i) => ({ key: i, done: d }));
  const shown = (tools, ended = false) => previewCall(tools, ended).key;
  assert.equal(shown(calls(true, false, true)), 1);
  assert.equal(shown(calls(false, false, true)), 1);
  assert.equal(shown(calls(true, true, true)), 2);
  assert.equal(shown(calls(false, true, true), true), 2); // nothing runs any more
});

test("an edit counts only the lines it changed", () => {
  const edit = (old_string, new_string) => {
    const { diff } = toolInput({ file_path: "f", old_string, new_string });
    return [diff.map((l) => l.text), countChanges(diff)];
  };
  assert.deepEqual(edit("a\nb\nc\nd", "a\nB\nc\nD"), [[" a", "-b", "+B", " c", "-d", "+D"], { added: 2, removed: 2 }]);
  assert.deepEqual(edit("", "a\nb\n"), [["+a", "+b"], { added: 2, removed: 0 }]);
  assert.deepEqual(edit("a\nb\n", "b\n"), [["-a", " b"], { added: 0, removed: 1 }]);
  assert.deepEqual(edit("a", "a\n\nb"), [[" a", "+", "+b"], { added: 2, removed: 0 }]);
  const long = (c) => Array.from({ length: 600 }, (_, i) => `${c}${i}`).join("\n");
  assert.deepEqual(edit(long("a"), long("b"))[1], { added: 600, removed: 600 });
  // However long the edit, what its sides share is not a change.
  const inner = long("line ");
  const [text, count] = edit(`a\n${inner}\nb`, `A\n${inner}\nB`);
  assert.deepEqual([text.length, text.slice(0, 3), text.slice(-2), count], [604, ["-a", "+A", " line 0"], ["-b", "+B"], { added: 2, removed: 2 }]);
});

test("a final line break is not a line of its own", () => {
  const edit = (old_string, new_string) => toolInput({ file_path: "f", old_string, new_string }).diff.map((l) => l.text);
  assert.deepEqual(edit("one\n", "one\nextra"), [" one", "+extra", "\\ No line break at the end"]);
  assert.deepEqual(edit("one\nextra", "one\n"), [" one", "-extra", "\\ No line break at the end"]);
  assert.deepEqual(edit("one\n", "one\n\n"), [" one", "+"]); // a blank line is
  assert.deepEqual(edit("\n", ""), ["-"]);
  // A break that is all that changed changes the line it ends.
  assert.deepEqual(edit("a\none\n", "a\none"), [" a", "-one", "+one", "\\ No line break at the end"]);
  assert.deepEqual(edit("one", "one\n"), ["-one", "\\ No line break at the end", "+one"]);
  assert.deepEqual(edit("old\ntail\n", "new\ntail"), ["-old", "-tail", "+new", "+tail", "\\ No line break at the end"]);
  // Without one on either side, the last lines end alike.
  assert.deepEqual(edit("one", "one"), [" one"]);
  assert.deepEqual(edit("old\ntail", "new\ntail\nmore"), ["-old", "+new", " tail", "+more"]);
});

test("a long repetitive edit takes little time", () => {
  const count = (old_string, new_string) => countChanges(toolInput({ file_path: "f", old_string, new_string }).diff);
  const repeated = "    pass\n".repeat(10000);
  const start = performance.now();
  assert.deepEqual(count(`a\n${repeated}a\n`, `b\n${repeated}b\n`), { added: 2, removed: 2 });
  const mixed = (seed) => Array.from({ length: 10000 }, (_, i) => `${(i * i * seed + (i >> 3)) % 7}\n`).join("");
  const { added, removed } = count(mixed(3), mixed(5));
  assert.ok(added === removed && added < 10000);
  // Generous for a slow machine; comparing every equal pair takes far longer.
  assert.ok(performance.now() - start < 2000);
});

test("an edit that moves many lines keeps the longer part, in either direction", () => {
  const lines = (name, n) => Array.from({ length: n }, (_, i) => `${name} ${i}\n`).join("");
  const [moved, kept] = [lines("moved", 1001), lines("kept", 2000)];
  for (const [old_string, new_string] of [[moved + kept, kept + moved], [kept + moved, moved + kept]]) {
    const { diff } = toolInput({ file_path: "f", old_string, new_string });
    assert.deepEqual(countChanges(diff), { added: 1001, removed: 1001 });
    assert.equal(diff.filter((l) => !l.kind).map((l) => `${l.text.slice(1)}\n`).join(""), kept);
  }
});

test("an edit shows as few changes as there can be", () => {
  let seed = 1;
  const random = (n) => (seed = (seed * 48271) % 2147483647) % n;
  const lines = (kinds) => Array.from({ length: random(80) }, () => String(random(kinds)));
  for (let round = 0; round < 300; round++) {
    const kinds = 1 + random(12);
    const [a, b] = [lines(kinds), lines(kinds)];
    let shared = Array(b.length + 1).fill(0);
    for (const line of a) {
      const next = [0];
      b.forEach((other, j) => next.push(line === other ? shared[j] + 1 : Math.max(shared[j + 1], next[j])));
      shared = next;
    }
    const text = (side) => side.map((line) => `${line}\n`).join("");
    const { diff } = toolInput({ file_path: "f", old_string: text(a), new_string: text(b) });
    const side = (without) => diff.filter((l) => l.kind !== without).map((l) => l.text.slice(1));
    assert.deepEqual([side("add"), side("del")], [a, b]);
    assert.deepEqual(countChanges(diff), { added: b.length - shared.at(-1), removed: a.length - shared.at(-1) });
  }
});

test("the subject of an edit does not need its diff", () => {
  const input = toolInput({ file_path: "f", old_string: "a", new_string: "b" });
  assert.equal(typeof Object.getOwnPropertyDescriptor(input, "diff").get, "function");
  assert.equal(input.subject, "f");
});

test("a patch is named by the files it changes, deleted ones included", () => {
  const subject = (patch) => toolInput({ patch }).subject;
  const gone = "--- a/deleted.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-x";
  assert.equal(subject(gone), "deleted.txt");
  assert.equal(subject(`diff --git a/deleted.txt b/deleted.txt\n${gone}\n--- a/kept.txt\n+++ b/kept.txt\n@@ -1 +1 @@\n-x\n+y`), "deleted.txt, kept.txt");
  assert.equal(subject("--- /dev/null\n+++ b/new.txt\n@@ -0,0 +1 @@\n+x"), "new.txt");
  assert.equal(subject("*** Begin Patch\n*** Delete File: old.txt\n*** End Patch"), "old.txt");
});

test("a changed line that looks like a file header is still counted", () => {
  const kinds = (text) => diffLines(text).map((l) => l.kind);
  assert.deepEqual(kinds("--- a/q.sql\n+++ b/q.sql\n@@ -1,2 +1,2 @@\n--- old\n+++ new\n same\n--- a/r\n+++ b/r\n@@ -1 +1 @@\n-x\n+y"),
    ["file", "file", "hunk", "del", "add", "", "file", "file", "hunk", "del", "add"]);
  assert.deepEqual(kinds("*** Update File: q.sql\n@@\n--- old\n+new\n*** End Patch"), ["file", "hunk", "del", "add", "file"]);
});

test("an input is given in full unless the subject already says it all", () => {
  assert.deepEqual(toolInput({ command: "make test" }), { subject: "make test", text: "" });
  assert.deepEqual(toolInput({ command: "a\nb" }), { subject: "a", text: "a\nb" });
  assert.deepEqual(toolInput({ command: "a\nb", timeout: 5 }), { subject: "a", text: "command:\na\nb\ntimeout: 5" });
  assert.deepEqual(toolInput(undefined), { subject: "", text: "" });
  assert.deepEqual(toolInput({}), { subject: "", text: "" });
});

test("a text input is named by its first line that says something", () => {
  const line = 'text(await tools.exec_command({cmd:"git status --short"}))';
  for (const input of [line, `${line}\n`, `${line}\r\n`, `\n\n${line}\n`]) assert.deepEqual(toolInput(input), { subject: line, text: "" });
  const full = (input, subject) => assert.deepEqual(toolInput(input), { subject, text: input });
  full("const a = 1;\ntext(a);\n", "const a = 1;");
  full("\n  \nconst a = 1;\r\ntext(a);\n", "const a = 1;");
  const settings = '// @exec: {"yield_time_ms": 1000}';
  full(`${settings}\nconst a = 1;\ntext(a);\n`, "const a = 1;");
  full(`\n${settings}\n\n${line}\n`, line); // the subject leaves the settings out
  full("// List the files\ntext(1);", "// List the files");
  full(`${settings}\n`, "");
  for (const end of ["\n", "\r\n", "\r", "\u2028", "\u2029"]) {
    full(`text(1);${end}text(2);`, "text(1);");
    full(`${settings}${end}${line}${end}`, line);
    assert.deepEqual(toolInput(`${line}${end}`), { subject: line, text: "" });
  }
  for (const blank of ["", "\n", " \n\t\n"]) assert.deepEqual(toolInput(blank), { subject: "", text: "" });
});

test("a text patch is named by its files, or else by its first line", () => {
  const named = toolInput("*** Begin Patch\n*** Update File: a.js\n+x\n*** End Patch\n");
  assert.deepEqual([named.subject, named.diff.map((l) => l.kind)], ["a.js", ["file", "file", "add", "file"]]);
  const unnamed = toolInput("\n@@ -1 +1 @@\n-x\n+y\n");
  assert.deepEqual([unnamed.subject, unnamed.diff.map((l) => l.kind)], ["@@ -1 +1 @@", ["", "hunk", "del", "add"]]);
  assert.equal(toolInput({ patch: "@@ -1 +1 @@\n-x\n+y" }).subject, "");
});

test("async resolution recaps the original request and leaves other requests independent", () => {
  const question = (id) => ({ id, type: "question", async: true, questions: [{ question: "Format?" }, { question: "Detail?" }] });
  const partial = { id: "q1", outcome: "withdrawn", answers: [{ selected: [], text: "PDF" }, null] };
  const log = events(
    ["request", question("q1")],
    ["request", question("q2")],
    ["request", { id: "tool", type: "permission" }],
    ["resolved", partial],
  );
  const requests = blocks(transcript(log));
  assert.deepEqual(requests.map(({ request }) => request.id), ["q1", "q2", "tool"]);
  assert.deepEqual(requests.map(({ resolved }) => resolved), [partial, undefined, undefined]);
  const answered = { ...partial, outcome: "answered", answers: [partial.answers[0], { selected: [], text: "Brief" }] };
  assert.deepEqual(transcript([...log, { seq: 5, kind: "resolved", payload: answered }])[0].resolved, answered);
});
