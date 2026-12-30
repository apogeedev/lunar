package claude

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Screens are recognized from the bottom up, so that nothing further up, such
// as a numbered list in a reply or an old dialog, can pass for the live one.
// Only text counts: a selection is the row marked with cursorMark.

const cursorMark = "❯"

type screenKind int

const (
	otherScreen screenKind = iota
	composerScreen
	trustScreen
	bypassScreen
	fullscreenOfferScreen
	questionScreen
	reviewScreen
	// choiceScreen is a numbered selector: a tool permission or plan review.
	choiceScreen
	// pendingScreen is a composer a dialog is about to replace.
	pendingScreen
)

// row of a selector. Number is 0 for the unnumbered rows of a question form.
type row struct {
	number int
	label  string
	marked bool
	// box is set on a multiple choice row, checked when it is ticked.
	box, checked bool
}

type screen struct {
	kind screenKind
	// text is the composer's content, or all the text of a dialog.
	text string
	// working means a composer offers to interrupt a turn.
	working bool
	// rows are the options of a dialog, in order.
	rows []row
	// head is what a question page or selector says above its options.
	head string
	// dir, highlighted and body describe a trust dialog.
	dir, highlighted, body string
}

var (
	optionRow = regexp.MustCompile(`^\s*(❯)?\s*(\d{1,2})\.\s+(?:\[([^\]]?)\]\s*)?(.*)$`)
	boxChars  = "┌│└╭╰"
	preview   = regexp.MustCompile(`\s{2,}[┌│└╭╰].*$|\s{2,}Notes:.*$`)
)

// squash removes all whitespace, which wrapping and indentation change.
func squash(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

func isRule(line string, of rune) bool {
	line = strings.TrimSpace(line)
	return len([]rune(line)) >= 20 && strings.Trim(line, string(of)) == ""
}

// hints reports whether a line offers a key, such as "esc to cancel", which must
// be given in lower case: Claude Code 2.1.346 stopped capitalizing key names.
func hints(line, key string) bool {
	return strings.Contains(strings.ToLower(line), key)
}

func lines(frame string) []string {
	out := strings.Split(frame, "\n")
	for i := range out {
		out[i] = strings.TrimRight(out[i], " \r")
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

func parseScreen(frame string) screen {
	all := lines(frame)
	if len(all) == 0 {
		return screen{}
	}
	if s, ok := parseTrust(all); ok {
		return s
	}
	if s, ok := parseComposer(all); ok {
		return s
	}
	if s, ok := parseQuestion(all); ok {
		return s
	}
	if s, ok := parseChoice(all); ok {
		return s
	}
	return screen{}
}

const confirmFooter = "enter to confirm · esc to cancel" // in any case
const compactTrustTitle = " Trust this folder?"

// parseTrust reads the folder trust dialog and the bypass permissions warning,
// which must be the bottom of the screen.
func parseTrust(all []string) (screen, bool) {
	if !strings.EqualFold(strings.TrimSpace(all[len(all)-1]), confirmFooter) {
		return screen{}, false
	}
	start := -1
	for i := len(all) - 1; i >= 0; i-- {
		if isRule(all[i], '─') {
			start = i
			break
		}
	}
	block := all[start+1:]
	text := strings.Join(block, "\n")
	if strings.Contains(text, "Bypass Permissions mode") {
		return screen{kind: bypassScreen, text: text}, true
	}
	// The compact dialog is a startup screen. Require its top rule to be
	// the first visible line so a dialog quoted in a transcript cannot match.
	if block[0] == compactTrustTitle {
		if start < 0 || strings.TrimSpace(strings.Join(all[:start], "\n")) != "" {
			return screen{}, false
		}
		dir, ok := compactTrustDir(text)
		if !ok {
			return screen{}, false
		}
		return trustRows(block, dir)
	}
	at := slices.IndexFunc(block, func(l string) bool { return strings.TrimSpace(l) == "Accessing workspace:" })
	if at < 0 {
		return screen{}, false
	}
	var dir string
	for _, line := range block[at+1:] {
		if line = strings.TrimSpace(line); line != "" {
			dir += line
		} else if dir != "" {
			break
		}
	}
	return trustRows(block, dir)
}

func compactTrustDir(text string) (string, bool) {
	parts := strings.Split(text, "\n\n")
	if len(parts) != 5 || parts[0] != compactTrustTitle {
		return "", false
	}
	warning := strings.Join(strings.Fields(parts[2]), " ")
	warning = strings.TrimSuffix(warning, ": https://code.claude.com/docs/en/permissions")
	if warning != "Files here can run code without asking. Learn more" {
		return "", false
	}
	switch parts[3] {
	case " ❯ No, exit\n   Yes, I trust this folder",
		"   No, exit\n ❯ Yes, I trust this folder":
	default:
		return "", false
	}
	// Claude's multiline path display can discard spaces at a wrap. The
	// exact directory is required for consent, so only take a single row.
	dir, indented := strings.CutPrefix(parts[1], " ")
	return dir, indented && filepath.IsAbs(dir) && !strings.ContainsAny(dir, "\r\n\t")
}

func trustRows(block []string, dir string) (screen, bool) {
	s := screen{kind: trustScreen, text: strings.Join(block, "\n"), dir: dir}
	body := slices.Clone(block)
	marked := 0
	for i, line := range block {
		trimmed := strings.TrimSpace(line)
		label, isMarked := strings.CutPrefix(trimmed, cursorMark+" ")
		if label != "No, exit" && label != "Yes, I trust this folder" {
			continue
		}
		s.rows = append(s.rows, row{label: label, marked: isMarked})
		if isMarked {
			marked++
			s.highlighted = line
			body[i] = strings.Replace(line, cursorMark, " ", 1)
		}
	}
	if marked != 1 || len(s.rows) != 2 || s.dir == "" {
		return screen{}, false
	}
	s.body = strings.Join(body, "\n")
	return s, true
}

var labelledComposerRule = regexp.MustCompile(`^─{20,} (.+) ─+$`)

// parseComposer finds the input box: an opening rule, the prompt, and a plain closing rule.
func parseComposer(all []string) (screen, bool) {
	end := -1
	for i := len(all) - 1; i >= 0; i-- {
		if isRule(all[i], '─') {
			end = i
			break
		}
	}
	if end < 2 {
		return screen{}, false
	}
	start := -1
	for i := end - 1; i >= 0; i-- {
		if isRule(all[i], '─') {
			start = i
			break
		}
		// A labelled line can also occur in the draft. Require the prompt below it.
		if i+1 < end && strings.HasPrefix(all[i+1], cursorMark) {
			if match := labelledComposerRule.FindStringSubmatch(strings.TrimSpace(all[i])); match != nil && strings.TrimSpace(match[1]) != "" {
				start = i
				break
			}
		}
	}
	if start < 0 || start+1 >= end {
		return screen{}, false
	}
	first, ok := strings.CutPrefix(all[start+1], cursorMark)
	if !ok {
		return screen{}, false
	}
	// Anything selectable below means this is not where typing goes.
	footer := all[end+1:]
	for _, line := range footer {
		if strings.HasPrefix(strings.TrimSpace(line), cursorMark) || hints(line, "esc to cancel") ||
			hints(line, "enter to select") {
			return screen{}, false
		}
	}
	// A dialog is about to replace this composer.
	for i := start - 1; i >= 0 && i >= start-4; i-- {
		if strings.TrimSpace(all[i]) == "Waiting for permission…" {
			return screen{kind: pendingScreen}, true
		}
	}
	content := append([]string{first}, all[start+2:end]...)
	return screen{kind: composerScreen, text: strings.TrimSpace(strings.Join(content, "\n")),
		working: hints(strings.Join(footer, "\n"), "esc to interrupt")}, true
}

// parseQuestion reads a page of an AskUserQuestion form or its review.
func parseQuestion(all []string) (screen, bool) {
	// The tab bar, or the newer Ask header, is the first row of the form.
	start := -1
	for i := len(all) - 1; i > 0; i-- {
		if isRule(all[i-1], '─') && (strings.ContainsAny(all[i], "☐☒") ||
			strings.HasPrefix(strings.TrimSpace(all[i]), "Ask ")) {
			start = i
			break
		}
	}
	if start < 0 {
		return screen{}, false
	}
	block := all[start+1:]
	s := screen{kind: questionScreen, text: strings.Join(block, "\n")}
	last := strings.TrimSpace(all[len(all)-1])
	if strings.Contains(s.text, "Submit answers") && strings.Contains(s.text, "2. Cancel") &&
		(strings.Contains(s.text, "Review your answers") || strings.HasPrefix(strings.TrimSpace(all[start]), "Ask ")) {
		s.kind = reviewScreen
		for _, line := range block {
			if m := optionRow.FindStringSubmatch(line); m != nil && (m[4] == "Submit answers" || m[4] == "Cancel") {
				n, _ := strconv.Atoi(m[2])
				s.rows = append(s.rows, row{number: n, label: m[4], marked: m[1] != ""})
			}
		}
		return s, len(s.rows) == 2 && s.marked() >= 0 &&
			(last == "2. Cancel" || last == cursorMark+" 2. Cancel" ||
				hints(last, "esc to cancel"))
	}
	if !hints(last, "esc to cancel") || !hints(last, "to navigate") {
		return screen{}, false
	}
	var head []string
	for _, line := range block {
		if strings.ContainsAny(line, boxChars) || strings.Contains(line, "Notes:") {
			line = preview.ReplaceAllString(line, "")
		}
		trimmed := strings.TrimSpace(line)
		unmarked, marked := strings.CutPrefix(trimmed, cursorMark)
		unmarked = strings.TrimSpace(unmarked)
		if m := optionRow.FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[2])
			// Only the next number starts a row: a typed answer may hold others.
			if n == len(s.rows)+1 || unmarked == strconv.Itoa(n)+". Chat about this" {
				box := strings.Contains(line, ". [")
				s.rows = append(s.rows, row{number: n, label: m[4], marked: m[1] != "", box: box, checked: m[3] != "" && m[3] != " "})
				continue
			}
		}
		switch {
		case unmarked == "Next" || unmarked == "Submit" || unmarked == "Chat about this":
			s.rows = append(s.rows, row{label: unmarked, marked: marked})
		case len(s.rows) == 0:
			head = append(head, line)
		}
	}
	s.head = strings.Join(head, "\n")
	return s, len(s.rows) > 0 && s.marked() >= 0
}

func looksLikeQuestionForm(all []string) bool {
	if len(all) == 0 || !hints(all[len(all)-1], "esc to cancel") {
		return false
	}
	for i := len(all) - 1; i > 0; i-- {
		if isRule(all[i-1], '─') && (strings.HasPrefix(strings.TrimSpace(all[i]), "Ask ") || strings.ContainsAny(all[i], "☐☒")) {
			return true
		}
	}
	return false
}

// parseChoice reads a numbered selector at the bottom of the screen.
func parseChoice(all []string) (screen, bool) {
	// Below the options come only their descriptions and the dialog's footer.
	first := -1
	for i := len(all) - 1; i >= 0 && i >= len(all)-40; i-- {
		if m := optionRow.FindStringSubmatch(all[i]); m != nil && m[2] == "1" {
			first = i
			break
		}
	}
	if first < 0 {
		return screen{}, false
	}
	top := -1
	for i := first - 1; i >= 0; i-- {
		if isRule(all[i], '─') || isRule(all[i], '▔') {
			top = i
			break
		}
	}
	if top < 0 {
		return screen{}, false
	}
	s := screen{kind: choiceScreen, text: strings.Join(all[top+1:], "\n"), head: strings.Join(all[top+1:first], "\n")}
	marked, indent := 0, 0
	for _, line := range all[first:] {
		m := optionRow.FindStringSubmatch(line)
		trimmed := strings.TrimSpace(line)
		if m != nil && m[2] == strconv.Itoa(len(s.rows)+1) {
			s.rows = append(s.rows, row{number: len(s.rows) + 1, label: strings.TrimSpace(m[4]), marked: m[1] != ""})
			indent = strings.Index(line, m[2]+".")
			if m[1] != "" {
				marked++
				indent = len([]rune(line[:indent]))
			}
			continue
		}
		key := strings.ToLower(trimmed)
		if trimmed == "" || strings.HasPrefix(key, "esc to ") || strings.HasPrefix(key, "tab to amend") || strings.HasPrefix(key, "ctrl+") ||
			strings.HasPrefix(key, "enter to ") || len(line)-len(strings.TrimLeft(line, " ")) > indent {
			continue
		}
		return screen{}, false
	}
	// A list without a cursor is not asking for anything.
	if marked != 1 || len(s.rows) < 2 {
		return s, false
	}
	if strings.EqualFold(strings.TrimSpace(all[len(all)-1]), confirmFooter) &&
		len(s.rows) == 2 && strings.EqualFold(s.rows[0].label, "Yes, try it") &&
		strings.EqualFold(s.rows[1].label, "Not now") {
		header := all[top+1 : first]
		title := slices.IndexFunc(header, func(line string) bool { return strings.TrimSpace(line) != "" })
		if title >= 0 && strings.EqualFold(strings.TrimSpace(header[title]), "Try the new fullscreen renderer?") {
			// Only the two option rows and footer may follow the header.
			rows := 0
			for _, line := range all[first : len(all)-1] {
				if strings.TrimSpace(line) != "" {
					rows++
				}
			}
			if rows == 2 {
				s.kind = fullscreenOfferScreen
			}
		}
	}
	return s, true
}

// marked is the index of the row the cursor is on, or -1.
func (s screen) marked() int {
	return slices.IndexFunc(s.rows, func(r row) bool { return r.marked })
}

var folded = regexp.MustCompile(`^\[Pasted text #\d+(?: \+(\d+) lines)?\]$`)

// visible is s without white space and what tmux may leave out: invisible
// characters, and a skin tone past the 32 bytes it keeps for one cell.
func visible(s string) string {
	return strings.Map(func(r rune) rune {
		if ignorable(r) || r >= 0x1F3FB && r <= 0x1F3FF {
			return -1
		}
		return r
	}, squash(s))
}

// holds reports whether a composer shows text alone, as typed or folded.
func holds(content, text string) bool {
	if visible(content) == visible(text) {
		return true
	}
	m := folded.FindStringSubmatch(strings.TrimSpace(content))
	if m == nil {
		return false
	}
	n, _ := strconv.Atoi(m[1])
	return n == strings.Count(text, "\n") || n == strings.Count(strings.TrimRight(text, "\n"), "\n")
}
