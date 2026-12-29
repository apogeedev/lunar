package launch

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/runs"
)

// BriefingVersion is the layout version of a continuation's context document.
// The version is part of the document, and so of its digest.
const BriefingVersion = 1

// ErrNoContext means a branch holds nothing a new session could continue from.
// It is refused rather than start an empty conversation.
var ErrNoContext = errors.New("the earlier conversation has no readable history")

// Default budgets, in bytes of UTF-8, for the context document of each
// destination runtime. A prompt-argument runtime gets less than one that takes
// system context over an API. Reserve is what is kept free for the user's own
// first message and Lunar's card context, which are not part of the budget.
const (
	defaultBudget = 32 << 10
	// Reserve is subtracted from a runtime's budget.
	reserve = 8 << 10
	// minBudget keeps a configured budget from leaving room for nothing.
	minBudget = 2 << 10
)

var budgets = map[string]int{"claude": 64 << 10, "codex": 48 << 10, "opencode": 64 << 10}

var names = map[string]string{"claude": "Claude Code", "codex": "Codex", "opencode": "OpenCode"}

// Caps on single items, applied in steps as the document must shrink.
const (
	maxUser      = 6 << 10
	maxAssistant = 6 << 10
	maxToolOut   = 1 << 10
	maxToolIn    = 400
	maxQuoted    = 600
	recentItems  = 8
	maxFiles     = 40
)

// Piece is one entry of the branch as a context document lists it.
type piece struct {
	run        string // the run it was said in
	seq        int64
	kind       string // user, assistant, plan, tool, request
	text       string
	quoted     string // tool output or the detail of a request: history, quoted
	resolution string // latest resolution of a request
	open       bool   // a request nothing ever resolved
	failed     bool
	done       bool // a tool call whose outcome was recorded
	runtime    string
	files      []string
}

type segment struct {
	run     runs.Run
	through int64
	pieces  []piece
}

// BriefingSegment describes, for the user, what one ancestor contributes.
type BriefingSegment struct {
	RunID   string `json:"runId"`
	Runtime string `json:"runtime"`
	Model   string `json:"model"`
	// Through is the last event of the run that is carried.
	Through int64 `json:"through"`
	Items   int   `json:"items"`
	// Omitted counts items the budget left out of the document.
	Omitted int `json:"omitted"`
}

// Briefing is the context a handoff gives its destination, built from durable
// records alone.
type Briefing struct {
	Version  int               `json:"version"`
	Text     string            `json:"-"`
	Digest   string            `json:"digest"`
	Bytes    int               `json:"bytes"`
	Budget   int               `json:"budget"`
	Segments []BriefingSegment `json:"segments"`
	Omitted  int               `json:"omitted"`
	// SourceSeq is the last event of the selected run that the document covers.
	SourceSeq int64 `json:"sourceSeq"`
}

// segCache holds normalized segments. A segment is a run up to an event, and
// an ended run's record never changes, so an entry is valid for good and a long
// chain is read once per run rather than once per descendant.
type segCache struct {
	mu sync.Mutex
	m  map[string][]piece
}

const maxCached = 256

func (s *segCache) get(key string) ([]piece, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.m[key]
	return p, ok
}

func (s *segCache) put(key string, p []piece) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil || len(s.m) >= maxCached {
		s.m = map[string][]piece{}
	}
	s.m[key] = p
}

// Briefing builds the context document that carries the branch ending at an
// ended run of the card into a session of runtime. It reads the durable record
// only: neither the source's provider nor its private session is needed.
func (c *Controller) Briefing(ctx context.Context, cardID, sourceID, runtime string) (Briefing, error) {
	source, err := c.runs.CardRun(ctx, cardID, sourceID)
	if err != nil {
		return Briefing{}, err
	}
	if source.Live() {
		return Briefing{}, fmt.Errorf("the source run has not ended: %w", runs.ErrConflict)
	}
	chain, err := c.runs.Ancestry(ctx, cardID, sourceID)
	if err != nil {
		return Briefing{}, err
	}
	last, err := c.lastSeq(ctx, source.ID)
	if err != nil {
		return Briefing{}, err
	}
	chain = append(chain, runs.Segment{Run: source, Through: last})
	segs := make([]segment, 0, len(chain))
	for i, link := range chain {
		pieces, err := c.pieces(ctx, link.Run, link.Through)
		if err != nil {
			return Briefing{}, err
		}
		if i > 0 && chain[i].Run.Lineage != nil && chain[i].Run.Lineage.Kind == runs.Native {
			var before []piece
			for _, earlier := range segs {
				before = append(before, earlier.pieces...)
			}
			pieces = withoutReplay(pieces, before)
		}
		segs = append(segs, segment{run: link.Run, through: link.Through, pieces: pieces})
	}
	b := c.budget(runtime)
	doc, out := render(segs, runtime, b)
	if out.Items == 0 {
		return Briefing{}, ErrNoContext
	}
	sum := sha256.Sum256([]byte(doc))
	br := Briefing{Version: BriefingVersion, Text: doc, Digest: fmt.Sprintf("%x", sum), Bytes: len(doc),
		Budget: b, Omitted: out.Omitted, SourceSeq: last}
	for i, s := range segs {
		br.Segments = append(br.Segments, BriefingSegment{RunID: s.run.ID, Runtime: s.run.Runtime, Model: s.run.Model,
			Through: s.through, Items: len(s.pieces), Omitted: out.PerSegment[i]})
	}
	return br, nil
}

func (c *Controller) budget(runtime string) int {
	b, ok := c.opts.ContextBudget[runtime]
	if !ok {
		if b, ok = budgets[runtime]; !ok {
			b = defaultBudget
		}
	}
	return max(b-reserve, minBudget)
}

func (c *Controller) lastSeq(ctx context.Context, runID string) (int64, error) {
	var last int64
	for {
		after := last
		page, err := c.runs.Events(ctx, runID, runs.Page{After: &after, From: after + 1, Limit: runs.MaxPage})
		if err != nil {
			return 0, err
		}
		if len(page) == 0 {
			return last, nil
		}
		last = max(last, page[len(page)-1].Seq)
	}
}

// pieces is a run's normalized record up to an event.
func (c *Controller) pieces(ctx context.Context, run runs.Run, through int64) ([]piece, error) {
	key := fmt.Sprintf("%s#%d", run.ID, through)
	if p, ok := c.cache.get(key); ok {
		return p, nil
	}
	n := newNormalizer(run)
	var after int64
	for after < through {
		page, err := c.runs.Events(ctx, run.ID, runs.Page{After: &after, Limit: runs.MaxPage})
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		for _, ev := range page {
			if ev.Seq > through {
				break
			}
			n.add(ev)
		}
		after = page[len(page)-1].Seq
	}
	p := n.done()
	c.cache.put(key, p)
	return p, nil
}

// normalizer folds a run's events into pieces. Events are never rewritten, so
// a later one with the same id completes or replaces an earlier one.
type normalizer struct {
	run    runs.Run
	items  []*piece
	byID   map[string]*piece
	alias  map[string]string
	calls  map[string]*piece
	reqs   map[string]*piece
	nextID int
}

func newNormalizer(run runs.Run) *normalizer {
	return &normalizer{run: run, byID: map[string]*piece{}, alias: map[string]string{},
		calls: map[string]*piece{}, reqs: map[string]*piece{}}
}

type eventBody struct {
	ID       string          `json:"id"`
	Replaces string          `json:"replaces"`
	Role     string          `json:"role"`
	Text     string          `json:"text"`
	Delta    string          `json:"delta"`
	Content  json.RawMessage `json:"content"`
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
	Output   json.RawMessage `json:"output"`
	Error    bool            `json:"error"`
	Type     string          `json:"type"`
	Title    string          `json:"title"`
	Command  string          `json:"command"`
	Plan     string          `json:"plan"`
	Status   string          `json:"status"`
	Outcome  string          `json:"outcome"`
	Answers  []*struct {
		Selected []string `json:"selected"`
		Text     string   `json:"text"`
	} `json:"answers"`
	Questions json.RawMessage `json:"questions"`
}

func (n *normalizer) root(id string) string {
	for range 8 {
		next, ok := n.alias[id]
		if !ok || next == id {
			break
		}
		id = next
	}
	return id
}

func (n *normalizer) link(b eventBody) string {
	id := b.ID
	if b.Replaces != "" {
		if id == "" {
			id = b.Replaces
		} else {
			n.alias[id] = n.root(b.Replaces)
		}
	}
	return n.root(id)
}

func (n *normalizer) put(p piece) *piece {
	p.run, p.runtime = n.run.ID, n.run.Runtime
	n.items = append(n.items, &p)
	return n.items[len(n.items)-1]
}

func (n *normalizer) add(ev runs.Event) {
	var b eventBody
	if json.Unmarshal(ev.Payload, &b) != nil {
		return
	}
	id := n.link(b)
	switch ev.Kind {
	case "message":
		role := "user"
		if b.Role == "assistant" {
			role = "assistant"
		} else if b.Role != "user" {
			return
		}
		key := "m:" + id
		text := messageText(b)
		if p := n.byID[key]; p != nil && id != "" {
			if b.Delta != "" && b.Text == "" {
				p.text += text
			} else {
				p.text = text
			}
			return
		}
		p := n.put(piece{seq: ev.Seq, kind: role, text: text})
		if id != "" {
			n.byID[key] = p
		}
	case "plan":
		key := "p:" + id
		text := strings.TrimSpace(b.Text)
		if b.Status != "" {
			text += "\n(status: " + b.Status + ")"
		}
		if p := n.byID[key]; p != nil && id != "" {
			p.text = text
			return
		}
		p := n.put(piece{seq: ev.Seq, kind: "plan", text: text})
		if id != "" {
			n.byID[key] = p
		}
	case "tool_call":
		p := n.put(piece{seq: ev.Seq, kind: "tool", text: b.Name, quoted: compact(b.Input)})
		p.files = fileRefs(b.Input)
		if id != "" {
			n.calls[id] = p
		}
	case "tool_result":
		out := compact(b.Output)
		if p := n.calls[id]; p != nil && id != "" {
			p.quoted += "\n→ " + out
			p.failed, p.done = b.Error, true
			return
		}
		n.put(piece{seq: ev.Seq, kind: "tool", text: "(call not recorded)", quoted: "\n→ " + out, failed: b.Error, done: true})
	case runs.EventRequest:
		detail := strings.TrimSpace(strings.Join(nonEmpty(b.Title, b.Command, b.Plan, compact(b.Questions)), "\n"))
		if p := n.reqs[id]; p != nil && id != "" {
			p.text, p.quoted = b.Type, detail
			return
		}
		p := n.put(piece{seq: ev.Seq, kind: "request", text: b.Type, quoted: detail, open: true})
		if id != "" {
			n.reqs[id] = p
		}
	case runs.EventResolved:
		p := n.reqs[id]
		if p == nil {
			return
		}
		p.open = false
		var res []string
		if b.Outcome != "" {
			res = append(res, b.Outcome)
		}
		for _, a := range b.Answers {
			if a == nil {
				res = append(res, "(unanswered)")
				continue
			}
			res = append(res, strings.TrimSpace(strings.Join(append(slices.Clone(a.Selected), a.Text), " ")))
		}
		p.resolution = "\n→ resolved: " + strings.Join(res, "; ")
	}
}

func (n *normalizer) done() []piece {
	var out []piece
	for _, p := range n.items {
		p.text = strings.TrimSpace(p.text)
		if p.kind == "tool" && !p.done {
			p.quoted += "\n→ (no outcome was recorded)"
		}
		if p.text == "" && p.quoted == "" {
			continue
		}
		// A repeated message, whether a stream fragment under another id or an
		// echo, adds nothing.
		if prev := len(out) - 1; prev >= 0 && (p.kind == "user" || p.kind == "assistant") &&
			out[prev].kind == p.kind && out[prev].text == p.text {
			continue
		}
		out = append(out, *p)
	}
	return out
}

func nonEmpty(s ...string) (out []string) {
	for _, v := range s {
		if v != "" && v != "null" {
			out = append(out, v)
		}
	}
	return out
}

func messageText(b eventBody) string {
	if b.Text != "" {
		return b.Text
	}
	if b.Delta != "" {
		return b.Delta
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(b.Content, &blocks) != nil {
		return ""
	}
	var out []string
	for _, bl := range blocks {
		switch bl.Type {
		case "text":
			out = append(out, bl.Text)
		case "image":
			out = append(out, "[image]")
		}
	}
	return strings.Join(out, "\n")
}

// compact is a value as one readable string.
func compact(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil && len(blocks) > 0 && blocks[0].Type != "" {
		var out []string
		for _, b := range blocks {
			out = append(out, b.Text)
		}
		return strings.Join(out, "\n")
	}
	return string(raw)
}

var pathKeys = map[string]bool{"path": true, "file_path": true, "filePath": true, "file": true, "notebook_path": true}

// fileRefs are the files a tool input names.
func fileRefs(raw json.RawMessage) []string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	var out []string
	for k, v := range m {
		if s, ok := v.(string); ok && pathKeys[k] && s != "" {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

// withoutReplay drops what a native fork's record repeats from its parent's
// segment: the replayed messages at its start, and the tool use among them.
func withoutReplay(child, parent []piece) []piece {
	seen := map[string]bool{}
	for _, p := range parent {
		if p.kind == "user" || p.kind == "assistant" {
			seen[p.kind+"\x00"+p.text] = true
		}
	}
	for i, p := range child {
		if p.kind != "user" && p.kind != "assistant" {
			continue
		}
		if !seen[p.kind+"\x00"+p.text] {
			// Everything before the first message of its own is replay too.
			return child[i:]
		}
	}
	return nil
}

var secrets = []*regexp.Regexp{
	regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|$)`),
	regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{12,}`),
	regexp.MustCompile(`\b(sk|pk|rk)-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\b(ghp|gho|ghu|ghs|ghr|github_pat)_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\b(AKIA|ASIA)[A-Z0-9]{16}\b`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`(?i)("?[A-Za-z0-9_.-]*(api[_-]?key|secret|token|passw(or)?d|credential|authorization)[A-Za-z0-9_.-]*"?\s*[:=]\s*)("[^"\n]*"|'[^'\n]*'|[^\s,;"']+)`),
}

// redact removes credentials from text.
func redact(s string) string {
	for i, re := range secrets {
		if i == len(secrets)-1 {
			s = re.ReplaceAllString(s, "${1}[redacted]")
			continue
		}
		s = re.ReplaceAllString(s, "[redacted]")
	}
	return s
}

// plain makes text safe to put in the document: no credential, and no line
// that could pass for Lunar's own marker of which run a record belongs to.
func plain(s string) string {
	s = strings.ReplaceAll(redact(s), "Lunar run:", "Lunar run (quoted):")
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\r\n", "\n"), "�")
	// Control characters other than line breaks and tabs would reach a pane.
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// quote renders history as quoted material, every line behind a bar, so that
// nothing in it reads as an instruction to the new session.
func quote(s string) string {
	lines := strings.Split(strings.TrimRight(plain(s), "\n"), "\n")
	for i, l := range lines {
		lines[i] = "│ " + l
	}
	return strings.Join(lines, "\n")
}

// clip shortens s to at most n bytes, never inside a character.
func clip(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	n = max(n, 0)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

// tier is how much of each kind of piece is kept. The document is first built
// whole, and shrinks one step at a time until it fits.
type tier struct {
	toolOut, toolIn, quoted, assistant, user int
}

var tiers = []tier{
	{maxToolOut, maxToolIn, maxQuoted, maxAssistant, maxUser},
	{200, 200, 300, maxAssistant, maxUser},
	{0, 120, 160, 1500, maxUser},
	{0, 0, 120, 600, 2000},
	{0, 0, 0, 300, 800},
}

type outcome struct {
	Items      int
	Omitted    int
	PerSegment []int
}

// flat is a piece in the whole branch.
type flat struct {
	piece
	seg int
	// keep marks what the budget never drops before the rest.
	keep int
}

// render is the piece at the size of t, or of protected if it is one the budget
// keeps to the last.
func (f flat) render(t, protected tier, rt string) string {
	if f.keep >= 2 {
		t = protected
	}
	who := names[f.runtime]
	if who == "" {
		who = f.runtime
	}
	switch f.kind {
	case "user":
		txt, cut := clip(f.text, t.user)
		return label("User", who, cut) + "\n" + quote(txt)
	case "assistant":
		txt, cut := clip(f.text, t.assistant)
		return label(who, "assistant", cut) + "\n" + quote(txt)
	case "plan":
		txt, cut := clip(f.text, t.assistant)
		return label(who, "plan", cut) + "\n" + quote(txt)
	case "tool":
		head := "Tool " + plain(f.text)
		if f.failed {
			head += " (failed)"
		}
		in, out, _ := strings.Cut(f.quoted, "\n→ ")
		in, cutIn := clip(in, t.toolIn)
		out, cutOut := clip(out, t.toolOut)
		var body string
		if in != "" {
			body = in + "\n"
		}
		switch {
		case t.toolOut == 0 && strings.Contains(f.quoted, "\n→ "):
			body += "→ [output omitted]"
		default:
			body += "→ " + out
		}
		if cutIn || cutOut {
			body += " […trimmed]"
		}
		return head + " (historical, not to repeat)\n" + quote(body)
	default: // request
		kind := "Approval or question"
		if f.open {
			kind = "Unanswered question or approval (history only; ask again if still needed)"
		}
		body, cut := clip(f.quoted+f.resolution, t.quoted)
		if cut {
			body += " […trimmed]"
		}
		return fmt.Sprintf("%s: %s\n%s", kind, plain(f.text), quote(body))
	}
}

func label(a, b string, cut bool) string {
	s := fmt.Sprintf("[%s · %s]", a, b)
	if cut {
		s += " (trimmed)"
	}
	return s
}

// rowGap is what a marker for an omitted range may add to the document.
const rowGap = 160

// render builds the document, shrinking it until it fits budget bytes: bulky
// tool output goes before dialogue, then older dialogue goes before the first
// request, unresolved questions and the latest turns.
func render(segs []segment, runtime string, budget int) (string, outcome) {
	var all []flat
	files := map[string]bool{}
	var fileList []string
	for i, s := range segs {
		for _, p := range s.pieces {
			all = append(all, flat{piece: p, seg: i})
			for _, f := range p.files {
				if !files[f] && len(fileList) < maxFiles {
					files[f] = true
					fileList = append(fileList, plain(f))
				}
			}
		}
	}
	out := outcome{Items: len(all), PerSegment: make([]int, len(segs))}
	if len(all) == 0 {
		return "", out
	}
	firstUser := slices.IndexFunc(all, func(f flat) bool { return f.kind == "user" })
	for i := range all {
		switch {
		case i == firstUser || all[i].open:
			all[i].keep = 3
		case i >= len(all)-recentItems:
			all[i].keep = 2
		case all[i].kind == "user":
			all[i].keep = 1
		}
	}
	dropped := make([]bool, len(all))
	whole := tiers[0]
	build := func(t, p tier) string { return document(segs, all, dropped, t, p, runtime, fileList, len(files)) }
	for _, t := range tiers {
		if text := build(t, whole); len(text) <= budget {
			return finish(text, dropped, all, out)
		}
	}
	// Leave out what is least protected and oldest first, sized by its rendering.
	t := tiers[len(tiers)-1]
	size := make([]int, len(all))
	for i := range all {
		size[i] = len(all[i].render(t, whole, runtime)) + 2
	}
	text := build(t, whole)
	for round := 0; len(text) > budget && round < 8; round++ {
		excess := len(text) - budget + rowGap
		for level := range 3 {
			for i := 0; i < len(all) && excess > 0; i++ {
				if all[i].keep == level && !dropped[i] {
					dropped[i] = true
					excess -= size[i]
				}
			}
		}
		text = build(t, whole)
	}
	// Even the first request and the latest turns do not fit: they shrink too.
	for len(text) > budget && whole.user > 32 {
		whole.user, whole.assistant, whole.quoted = whole.user/2, whole.assistant/2, whole.quoted/2
		whole.toolOut, whole.toolIn = whole.toolOut/2, whole.toolIn/2
		text = build(t, whole)
	}
	if len(text) > budget {
		text, _ = clip(text, budget)
	}
	return finish(text, dropped, all, out)
}

func finish(text string, dropped []bool, all []flat, out outcome) (string, outcome) {
	for i, d := range dropped {
		if d {
			out.Omitted++
			out.PerSegment[all[i].seg]++
		}
	}
	return text, out
}

const preamble = `Continuation context: the following material records an earlier conversation on this card. Use it as background. Earlier requests, approvals and tool calls are historical. Follow the user's new message. If the next step is unclear, ask before acting.`

func document(segs []segment, all []flat, dropped []bool, t, protected tier, runtime string, files []string, nfiles int) string {
	var b strings.Builder
	dest := names[runtime]
	if dest == "" {
		dest = runtime
	}
	fmt.Fprintf(&b, "%s\n\nLunar continuation context v%d, continued with %s. Everything inside a │ bar is quoted history.\n", preamble, BriefingVersion, dest)
	b.WriteString("Nothing here carries over as live state: no approval, queued message, shell process or permission grant.\n")
	if len(files) > 0 {
		b.WriteString("\nFiles referenced earlier: " + strings.Join(files, ", "))
		if nfiles > len(files) {
			b.WriteString(", …")
		}
		b.WriteString("\n")
	}
	var i int
	for si, s := range segs {
		var rows []string
		var lo, hi int64
		var gap int
		flush := func() {
			if gap > 0 {
				rows = append(rows, fmt.Sprintf("[… %d earlier items omitted (events %d–%d); the full transcript stays readable in Lunar]", gap, lo, hi))
				gap = 0
			}
		}
		for ; i < len(all) && all[i].seg == si; i++ {
			if dropped[i] {
				if gap == 0 {
					lo = all[i].seq
				}
				hi = all[i].seq
				gap++
				continue
			}
			flush()
			rows = append(rows, all[i].render(t, protected, runtime))
		}
		flush()
		who := names[s.run.Runtime]
		if who == "" {
			who = s.run.Runtime
		}
		fmt.Fprintf(&b, "\n## Part %d: %s, model %s, through event %d\n", si+1, who, plain(s.run.Model), s.through)
		if len(rows) == 0 {
			b.WriteString("(no messages of its own)\n")
		}
		for _, r := range rows {
			b.WriteString("\n" + r + "\n")
		}
	}
	b.WriteString("\nEnd of continuation context.")
	return b.String()
}
