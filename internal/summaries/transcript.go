package summaries

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/runs"
)

// What is sent of a record, in characters of the encoded JSON lines. The
// objective and the latest items are kept; what is left out is marked.
const (
	maxTranscript = 48_000
	maxMessage    = 6_000
	maxTool       = 800
)

// item is one entry of the conversation, folded from the events that share its
// id, as web/transcript.js does for display. Text a runtime is still streaming
// does not count.
type item struct {
	from      string
	text      string // committed
	output    string // a tool's
	streamed  string
	committed bool
	// before is content() at the mark.
	before string
}

func (i *item) content() string {
	return normalize(i.text + "\n" + i.output)
}

func normalize(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(s, "�"), "\r\n", "\n"))
}

// conversation is what a run's own record says, without Lunar's notices and the
// runtime's status.
type conversation struct {
	items []*item
	// seq is the last event read.
	seq int64
	// fresh counts the characters added after the mark.
	fresh int
}

type payload struct {
	ID        any             `json:"id"`
	Replaces  any             `json:"replaces"`
	Role      string          `json:"role"`
	Text      json.RawMessage `json:"text"`
	Delta     *string         `json:"delta"`
	Content   json.RawMessage `json:"content"`
	Partial   bool            `json:"partial"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
	Error     json.RawMessage `json:"error"`
	Title     json.RawMessage `json:"title"`
	Command   json.RawMessage `json:"command"`
	Plan      json.RawMessage `json:"plan"`
	Status    string          `json:"status"`
	Outcome   string          `json:"outcome"`
	Questions []struct {
		Question string `json:"question"`
	} `json:"questions"`
	Answers []*struct {
		Selected []string `json:"selected"`
		Text     string   `json:"text"`
	} `json:"answers"`
}

// plain is recorded content as text.
func plain(raw json.RawMessage) string {
	var text string
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return string(raw)
	}
	var out []string
	for _, b := range blocks {
		var block struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		}
		switch {
		case json.Unmarshal(b, &text) == nil:
			out = append(out, text)
		case json.Unmarshal(b, &block) != nil:
			out = append(out, string(b))
		case strings.Contains(block.Type, "image"):
			out = append(out, "[image]")
		case block.Text != nil:
			out = append(out, *block.Text)
		default:
			out = append(out, string(b))
		}
	}
	return strings.Join(out, "\n")
}

func join(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n")
}

// folder builds a conversation from events in order.
type folder struct {
	conversation
	mark   int64
	marked bool
	byKey  map[string]*item
}

func newFolder(mark int64) *folder { return &folder{mark: mark, byKey: map[string]*item{}} }

// at returns the item of an id, making it if need be. An item that replaces a
// temporary one takes its place.
func (f *folder) at(kind string, seq int64, p payload) *item {
	key := fmt.Sprintf("%s:#%d", kind, seq)
	if p.ID != nil {
		key = fmt.Sprintf("%s:%v", kind, p.ID)
	}
	found := f.byKey[key]
	if p.Replaces != nil {
		old := fmt.Sprintf("%s:%v", kind, p.Replaces)
		former := f.byKey[old]
		switch {
		case found == nil:
			found = former
		case former != nil && former != found:
			// Both were known apart: one of them goes, and what it said is not new.
			if !found.committed && former.committed {
				found.text, found.committed = former.text, true
			}
			if found.before == "" {
				found.before = former.before
			}
			if found.output == "" {
				found.output = former.output
			}
			*former = item{}
			for k, v := range f.byKey {
				if v == former {
					f.byKey[k] = found
				}
			}
		}
		if found == nil {
			found = &item{from: kind}
			f.items = append(f.items, found)
		}
		f.byKey[old] = found
	}
	if found == nil {
		found = &item{from: kind}
		f.items = append(f.items, found)
	}
	f.byKey[key] = found
	return found
}

func (f *folder) add(ev runs.Event) {
	if !f.marked && ev.Seq > f.mark {
		f.marked = true
		for _, i := range f.items {
			i.before = i.content()
		}
	}
	f.seq = ev.Seq
	var p payload
	var odd *json.UnmarshalTypeError
	// One field of another type leaves the others readable.
	if err := json.Unmarshal(ev.Payload, &p); err != nil && !errors.As(err, &odd) {
		return
	}
	switch ev.Kind {
	case "message":
		i := f.at("message", ev.Seq, p)
		if i.committed && p.Partial {
			return
		}
		if p.Role != "" || i.from == "message" {
			i.from = "assistant"
			if p.Role == "user" {
				i.from = "user"
			}
		}
		switch {
		case p.Delta != nil:
			i.streamed += *p.Delta
		case p.Content != nil:
			i.streamed = plain(p.Content)
		case p.Text != nil:
			i.streamed = plain(p.Text)
		}
		if !p.Partial {
			i.text, i.committed = i.streamed, true
		}
	case "tool_call":
		i := f.at("tool", ev.Seq, p)
		i.text, i.committed = join(p.Name, plain(p.Input)), true
	case "tool_result":
		i := f.at("tool", ev.Seq, p)
		i.output = plain(p.Output)
		if len(p.Error) > 0 && string(p.Error) != "false" && string(p.Error) != "null" {
			i.output = join("[failed]", i.output)
		}
	case "plan":
		i := f.at("plan", ev.Seq, p)
		if p.Text != nil {
			i.text, i.committed = plain(p.Text), true
		}
		if p.Status != "" {
			i.output = p.Status
		}
	case runs.EventRequest:
		i := f.at("request", ev.Seq, p)
		parts := []string{plain(p.Title), plain(p.Command), plain(p.Plan)}
		for _, q := range p.Questions {
			parts = append(parts, q.Question)
		}
		if text := join(parts...); text != "" {
			i.text, i.committed = text, true
		}
	case runs.EventResolved:
		i := f.at("answer", ev.Seq, p)
		parts := []string{p.Outcome}
		for _, a := range p.Answers {
			if a == nil {
				parts = append(parts, "(unanswered)")
				continue
			}
			parts = append(parts, strings.Join(a.Selected, ", "), a.Text)
		}
		i.text, i.committed = join(parts...), true
	case runs.EventStatus:
		// A failed turn is part of what happened; working and idle are not.
		if text := plain(p.Error); text != "" {
			i := f.at("error", ev.Seq, payload{})
			i.text, i.committed = text, true
		}
	}
}

func (f *folder) done() conversation {
	if f.marked {
		for _, i := range f.items {
			now := i.content()
			// An item repeated unchanged adds nothing, and one that grew only its growth.
			f.fresh += utf8.RuneCountInString(strings.TrimPrefix(now, i.before))
		}
	}
	return f.conversation
}

// shorten keeps the start and the end of a text longer than limit characters.
func shorten(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	half := limit / 2
	return fmt.Sprintf("%s\n[%d characters omitted]\n%s", string(r[:half]), len(r)-2*half, string(r[len(r)-half:]))
}

// tail keeps the end of a text longer than limit characters.
func tail(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return fmt.Sprintf("[%d characters omitted]\n%s", len(r)-limit, string(r[len(r)-limit:]))
}

// transcript renders the conversation as bounded JSON lines. JSON keeps recorded
// text from passing for anything around it: "<" and line breaks are escaped.
func (c conversation) transcript() string {
	type line struct {
		From string `json:"from"`
		Text string `json:"text"`
	}
	var lines []line
	first := -1 // the user's opening message
	for _, i := range c.items {
		text, limit := i.content(), maxMessage
		if text == "" {
			continue
		}
		if i.from == "tool" {
			limit = maxTool
		}
		if i.from == "user" && first < 0 {
			first = len(lines)
		}
		lines = append(lines, line{i.from, shorten(text, limit)})
	}
	// The budget is charged on what is sent: the encoded lines with their
	// quoting, escaping and line breaks, and the omission marker.
	encode := func(l line) string {
		raw, _ := json.Marshal(l) // strings always marshal
		return string(raw) + "\n"
	}
	size := func(s string) int { return utf8.RuneCountInString(s) }
	encoded := make([]string, len(lines))
	for n, l := range lines {
		encoded[n] = encode(l)
	}
	marker := func(omitted int) string {
		return encode(line{"lunar", fmt.Sprintf("[%d earlier entries omitted]", omitted)})
	}
	room := maxTranscript - size(marker(len(lines)))
	last := len(lines) - 1
	if last < 0 {
		return ""
	}
	// The objective and the latest entry are always sent. When escaping makes
	// them too long together, each is shortened to its share of the room: the
	// objective keeps its start and end, the latest entry its end.
	fit := func(n, budget int, cut func(string, int) string) {
		if size(encoded[n]) <= budget {
			return
		}
		text := lines[n].Text
		lo, hi := 0, size(text) // the longest kept text that fits is in [lo, hi)
		for lo+1 < hi {
			mid := (lo + hi) / 2
			if size(encode(line{lines[n].From, cut(text, mid)})) <= budget {
				lo = mid
			} else {
				hi = mid
			}
		}
		lines[n].Text = cut(text, lo)
		encoded[n] = encode(lines[n])
	}
	if first >= 0 && first != last {
		share := room / 2
		latest := min(size(encoded[last]), share)
		// What one of them leaves unused goes to the other.
		fit(first, room-latest, shorten)
		fit(last, room-size(encoded[first]), tail)
		room -= size(encoded[first])
	} else {
		fit(last, room, tail)
	}
	room -= size(encoded[last])
	from := last
	for from > 0 {
		if from-1 != first {
			if room -= size(encoded[from-1]); room < 0 {
				break
			}
		}
		from--
	}
	var out strings.Builder
	omitted := from
	if first >= 0 && first < from {
		out.WriteString(encoded[first])
		omitted--
	}
	if omitted > 0 {
		out.WriteString(marker(omitted))
	}
	for _, l := range encoded[from:] {
		out.WriteString(l)
	}
	return out.String()
}
