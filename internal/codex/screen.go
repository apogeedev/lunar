package codex

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The screens of the Codex TUI, as measured on 0.174.0. A dialog counts only
// when its footer is the last thing on screen, so text in the conversation or
// left in scrollback never passes for one. Anything else is unrecognized.

type kind int

const (
	unknown kind = iota
	trustScreen
	composerScreen
	questionScreen
	asyncScreen
	approvalScreen
	selectionScreen
	// announcementScreen offers a new model before the session starts.
	announcementScreen
)

// option is one numbered row of a dialog, with the rows it wraps onto.
type option struct {
	text        string
	highlighted bool
	// first is the text of the numbered row itself, starting in column, and
	// rest the rows it wraps onto, as they read.
	first  string
	column int
	rest   []string
}

type screen struct {
	kind kind
	// rows are the frame's lines without trailing space or trailing blank lines.
	rows    []string
	options []option
	// cursor is the index of the highlighted option, and row its line.
	cursor, row int

	dir string // trust

	number, total              int      // question
	questionRows               []string // question: its rows, further indentation kept
	asyncCount                 int      // collapsed question count
	openKey, nextKey, closeKey string
	asyncInput, asyncSubmit    bool
	asyncBody                  []string
	inputRows                  []string
	notes                      bool   // question: the notes box is open
	input                      string // composer and notes: what has been typed

	title, reason, command string   // approval and selection
	shell                  bool     // approval: command is a shell command, all of it as shown
	commandRows            []string // approval: the rows of a shell command, indentation kept
	destinations           []string // approval: the files an edit goes to
	cut                    bool     // approval: a destination is not whole on its row
	dialog                 string   // approval and selection: all it says, without the cursor
}

const (
	asyncOther        = "Other"
	asyncTextHint     = "Type your answer"
	asyncOptionIndent = "       " // text indentation for a single-digit option
	cursorMark        = "›"
	editsTitle        = "Would you like to make the following edits?"
	placeholder       = "Ask Codex to do anything"
	notesHint         = "Add notes"
	// noneOfTheAbove labels the row a form adds to take notes alone.
	noneOfTheAbove = "None of the above"
)

var (
	asyncSummary  = regexp.MustCompile(`^\? (\d+) questions?(?: · .*)?$`)
	asyncPosition = regexp.MustCompile(`^(\d+) of (\d+)$`)
	optionRow     = regexp.MustCompile(`^\s*(›)?\s*(\d{1,2})\. (\S.*)$`)
	questionRow   = regexp.MustCompile(`^\s*Question (\d+)/(\d+)\b`)
	selectKeys    = regexp.MustCompile(`(?i)^(press )?enter (to )?(confirm|select|continue)\b`)
	shortcut      = regexp.MustCompile(`\s+\((y|a|p|n|esc)\)$`)
)

func isRule(row string) bool {
	return len(row) > 30 && strings.Trim(row, "─") == ""
}

func composerMark(row string) string {
	switch {
	case strings.HasPrefix(row, cursorMark):
		return cursorMark
	case strings.HasPrefix(row, "»"):
		return "»"
	}
	return ""
}

// squash drops all white space, which wrapping and tab expansion change.
func squash(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

func parse(frame string) screen {
	rows := strings.Split(frame, "\n")
	for i := range rows {
		rows[i] = strings.TrimRight(rows[i], " \r")
	}
	for len(rows) > 0 && rows[len(rows)-1] == "" {
		rows = rows[:len(rows)-1]
	}
	s := screen{rows: rows}
	if len(rows) == 0 {
		return s
	}
	footer := strings.TrimSpace(rows[len(rows)-1])
	switch {
	case strings.HasPrefix(footer, "enter continue"):
		if s.trust() {
			return s
		}
	case strings.HasPrefix(footer, "enter/esc confirm"):
		if s.numbered(len(rows)-1) >= 0 && len(s.options) == 2 &&
			s.options[0].text == "Try new model" && s.options[1].text == "Use existing model" {
			s.kind = announcementScreen
		}
		return s
	case strings.HasPrefix(footer, "tab or esc to clear notes"), strings.Contains(footer, "enter to submit"):
		if s.form(strings.HasPrefix(footer, "tab or esc")) {
			return s
		}
		return screen{rows: rows}
	}
	if s.asyncForm() {
		return s
	}
	if selectKeys.MatchString(footer) {
		s.selector()
		return s
	}
	s.composer()
	return s
}

// numbered reads the options that end just above the row end: numbered from 1,
// with one cursor. It returns the row of the first one, or -1.
func (s *screen) numbered(end int) int {
	i := end - 1
	for i >= 0 && s.rows[i] == "" {
		i--
	}
	var found []option
	var wrapped, raw []string
	marked, last := 0, 0
	for ; i >= 0 && s.rows[i] != ""; i-- {
		m := optionRow.FindStringSubmatch(s.rows[i])
		column := 0
		if m != nil {
			column = utf8.RuneCountInString(s.rows[i][:len(s.rows[i])-len(m[3])])
		}
		// Wrapped async answer text can start with its own numbered list.
		if m == nil || (s.kind == asyncScreen && column != len(asyncOptionIndent)+len(m[2])-1) {
			wrapped = append([]string{strings.TrimSpace(s.rows[i])}, wrapped...)
			raw = append([]string{s.rows[i]}, raw...)
			continue
		}
		n, _ := strconv.Atoi(m[2])
		if last != 0 && n != last-1 {
			return -1
		}
		last = n
		o := option{text: strings.Join(append([]string{m[3]}, wrapped...), " "), highlighted: m[1] != "",
			first: m[3], column: column, rest: raw}
		if o.highlighted {
			marked, s.row = marked+1, i
		}
		found, wrapped, raw = append([]option{o}, found...), nil, nil
		if n == 1 {
			break
		}
	}
	if last != 1 || marked != 1 {
		return -1
	}
	s.options = found
	s.cursor = slices.IndexFunc(found, func(o option) bool { return o.highlighted })
	return i
}

func (s *screen) trust() bool {
	head := slices.IndexFunc(s.rows, func(r string) bool { return strings.TrimSpace(r) == "Folder access" })
	if head < 0 || !strings.Contains(strings.Join(s.rows[head:], " "), "Trust this folder?") {
		return false
	}
	var dir strings.Builder
	for i := head + 1; i < len(s.rows) && s.rows[i] != ""; i++ {
		dir.WriteString(strings.TrimSpace(s.rows[i]))
	}
	if s.numbered(len(s.rows)-1) < head {
		return false
	}
	s.kind, s.dir = trustScreen, dir.String()
	s.dialog = s.unmarked(head)
	return true
}

// unmarked is the dialog from the row head, with the cursor blanked out.
func (s *screen) unmarked(head int) string {
	rows := slices.Clone(s.rows[head:])
	if i := s.row - head; i >= 0 && i < len(rows) {
		rows[i] = strings.Replace(rows[i], cursorMark, " ", 1)
	}
	return strings.Join(rows, "\n")
}

// form reads a question of request_user_input.
func (s *screen) form(notes bool) bool {
	head := -1
	for i := len(s.rows) - 1; i >= 0; i-- {
		if questionRow.MatchString(s.rows[i]) {
			head = i
			break
		}
	}
	if head < 0 {
		return false
	}
	end := len(s.rows) - 1
	// The footer may wrap, and a blank row sets it apart from the options.
	if notes {
		var rules []int
		for i := head; i < len(s.rows); i++ {
			if isRule(strings.TrimSpace(s.rows[i])) {
				rules = append(rules, i)
			}
		}
		if len(rules) != 2 {
			return false
		}
		s.input = typed(s.rows[rules[0]+1 : rules[1]])
		end = rules[0]
	}
	first := s.numbered(end)
	if first <= head {
		return false
	}
	var question []string
	for _, r := range s.rows[head+1 : first] {
		question = append(question, strings.TrimPrefix(r, "  "))
	}
	for len(question) > 0 && question[0] == "" {
		question = question[1:]
	}
	for len(question) > 0 && question[len(question)-1] == "" {
		question = question[:len(question)-1]
	}
	m := questionRow.FindStringSubmatch(s.rows[head])
	s.number, _ = strconv.Atoi(m[1])
	s.total, _ = strconv.Atoi(m[2])
	s.questionRows = question
	s.kind, s.notes = questionScreen, notes
	return true
}

// selector reads a tool approval or any other numbered selection.
func (s *screen) selector() {
	first := s.numbered(len(s.rows) - 1)
	if first < 0 {
		return
	}
	head := -1
	for i := first - 1; i >= 0; i-- {
		if t := strings.TrimSpace(s.rows[i]); strings.HasPrefix(t, "Would you like to ") {
			head = i
			break
		}
	}
	if head >= 0 {
		s.kind, s.title = approvalScreen, strings.TrimSpace(s.rows[head])
		var reason, command []string
		inReason := false
		gutter := ""
		destination := false
		for _, r := range s.rows[head+1 : first] {
			t := strings.TrimSpace(r)
			// A path too long for its row goes on below it, or starts there.
			if !s.shell {
				if destination && t != "" && !strings.HasPrefix(t, "Destination: ") || t == "Destination:" {
					s.cut = true
				}
				destination = strings.HasPrefix(t, "Destination: ")
			}
			switch {
			case s.shell:
				// Everything down to the options is the command, blank rows too.
				command = append(command, t)
				row, ok := strings.CutPrefix(r, gutter)
				if !ok && t != "" {
					row = t
					s.commandRows = nil
					gutter = "\x00"
				}
				s.commandRows = append(s.commandRows, row)
			case strings.HasPrefix(t, "$ "):
				gutter = r[:len(r)-len(strings.TrimLeft(r, " "))]
				s.commandRows = []string{strings.TrimPrefix(t, "$ ")}
				command, s.shell, inReason = append(command, strings.TrimPrefix(t, "$ ")), true, false
			case strings.HasPrefix(t, "Reason: "):
				reason, inReason = append(reason, strings.TrimPrefix(t, "Reason: ")), true
			case strings.HasPrefix(t, "Destination: "):
				d := strings.TrimPrefix(t, "Destination: ")
				s.destinations, command = append(s.destinations, d), append(command, d)
			case t == "":
				inReason = false
			case inReason:
				reason = append(reason, t)
			}
		}
		for n := len(s.commandRows); n > 0 && strings.TrimSpace(s.commandRows[n-1]) == ""; n-- {
			s.commandRows = s.commandRows[:n-1]
		}
		s.reason = strings.Join(reason, " ")
		s.command = strings.TrimSpace(strings.Join(command, "\n"))
	} else {
		// The title is the block of text above the options.
		head = first - 1
		for head >= 0 && s.rows[head] == "" {
			head--
		}
		for head > 0 && s.rows[head-1] != "" {
			head--
		}
		head = max(head, 0)
		// An approval whose heading has scrolled away cannot be tied to a call.
		if slices.ContainsFunc(s.options, func(o option) bool { return label(o) == "Yes, proceed" }) {
			return
		}
		s.kind, s.title = selectionScreen, strings.TrimSpace(s.rows[head])
	}
	s.dialog = s.unmarked(head)
}

// composer recognizes the input box: text between two rules above the status
// line, at the bottom of the screen. While it starts, Codex can draw a box with
// no status line before asking to trust the folder; that one is not ready.
func (s *screen) composer() {
	var rules []int
	below := 0
	for i := len(s.rows) - 1; i >= 0 && len(rules) < 2; i-- {
		switch {
		case isRule(s.rows[i]):
			rules = append(rules, i)
		case len(rules) == 0 && s.rows[i] != "":
			below++
		}
	}
	if len(rules) != 2 || below > 4 || rules[0]-rules[1] < 2 || composerMark(s.rows[rules[1]+1]) == "" {
		return
	}
	if below == 1 && strings.TrimSpace(s.rows[len(s.rows)-1]) == "? for shortcuts" {
		return
	}
	s.kind, s.input = composerScreen, typed(s.rows[rules[1]+1:rules[0]])
	s.inputRows = s.rows[rules[1]+1 : rules[0]]
	end := rules[1] - 1
	for end >= 0 && s.rows[end] == "" {
		end--
	}
	if end > 0 {
		key, hasHint := strings.CutSuffix(strings.TrimSpace(s.rows[end]), " to answer")
		if count := asyncSummary.FindStringSubmatch(strings.TrimSpace(s.rows[end-1])); hasHint && count != nil {
			s.asyncCount, _ = strconv.Atoi(count[1])
			if key := asyncKey(key); key == "S-Left" || key == "M-Up" {
				s.openKey = key
			}
		}
	}
}

func asyncKey(label string) string {
	switch label {
	case "⇧←", "shift+←":
		return "S-Left"
	case "⌥↑":
		return "M-Up"
	case "⇧→", "shift+→":
		return "S-Right"
	case "⌥↓":
		return "M-Down"
	}
	return ""
}

// asyncForm recognizes the question footer even when the visible body is
// clipped. Only a fully parsed body can be used to enter an answer.
func (s *screen) asyncForm() bool {
	end := len(s.rows) - 1
	start := end
	for start >= 0 && s.rows[start] != "" {
		start--
	}
	footer := strings.Fields(strings.Join(s.rows[start+1:], " "))
	if len(footer) < 4 || footer[1] != "submit" ||
		!slices.Contains(footer, "skip") {
		return false
	}
	s.kind, s.asyncSubmit = asyncScreen, footer[0] == "enter"
	for i, part := range footer {
		switch {
		case (part == "main" || part == "prev") && i > 0:
			if key := asyncKey(footer[i-1]); key == "S-Right" || key == "M-Down" {
				s.closeKey = key
			}
		case part == "next" && i > 0:
			if key := asyncKey(footer[i-1]); key == "S-Left" || key == "M-Up" {
				s.nextKey = key
			}
		}
	}
	body := start
	for body > 0 && s.rows[body-1] == "" {
		body--
	}
	end = body
	if end <= 0 {
		return true
	}
	s.asyncBody = s.rows[:end]
	// Other uses an inline editor in its numbered row. A pasted blank line
	// can sit inside that option, so the option parser must see through it.
	s.rows = slices.Clone(s.rows)
	for i := end - 1; i > 0; i-- {
		if s.rows[i] == "" && strings.HasPrefix(s.rows[i+1], asyncOptionIndent) {
			s.rows[i] = asyncOptionIndent
		}
	}
	first := s.numbered(end)
	if first < 0 {
		// Free text is inline, with no rule or leading cursor glyph.
		return true
	}
	end = first
	if s.cursor == len(s.options)-1 {
		s.asyncInput = true
		s.input = s.options[s.cursor].text
	}
	for end > 0 && s.rows[end-1] == "" {
		end--
	}
	// The panel is separated from conversation rows by padding. Read its
	// position marker before the title, which can span several paragraphs.
	head := end
	for head > 0 {
		prev := head - 1
		if m := asyncPosition.FindStringSubmatch(strings.TrimSpace(s.rows[prev])); m != nil {
			s.number, _ = strconv.Atoi(m[1])
			s.total, _ = strconv.Atoi(m[2])
			break
		}
		if s.rows[prev] == "" && (prev == 0 || s.rows[prev-1] == "") {
			break
		}
		head--
	}
	for head < end && s.rows[head] == "" {
		head++
	}
	if s.number == 0 {
		s.number, s.total = 1, 1
	}
	s.questionRows = s.rows[head:end]
	return true
}

// typed is the text of an input box.
func typed(rows []string) string {
	var out []string
	for i, r := range rows {
		r = strings.TrimSpace(r)
		if i == 0 {
			r = strings.TrimPrefix(r, composerMark(r))
		}
		out = append(out, strings.TrimSpace(r))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// heads are the rows above the dialog, or on all of a screen without one, that
// open a message or a notice. Codex only adds to these, while the rows of tools
// change as they run.
func heads(s screen) []string {
	rows := s.rows
	if s.dialog != "" {
		rows = rows[:len(rows)-1-strings.Count(s.dialog, "\n")]
	}
	out := []string{}
	for _, r := range rows {
		if strings.HasPrefix(r, cursorMark+" ") || strings.HasPrefix(r, "• ") || receipt(r) != "" {
			out = append(out, r)
		}
	}
	return out
}

// receipt is how the user answered the approval of a command, if the row is
// where Codex says so: "allowed", "denied", or "". Patches get no such row.
func receipt(row string) string {
	switch {
	case strings.HasPrefix(row, "✔ You approved "):
		return "allowed"
	case strings.HasPrefix(row, "✗ You "):
		return "denied"
	}
	return ""
}

// label is an option without its keyboard shortcut.
func label(o option) string { return shortcut.ReplaceAllString(o.text, "") }
