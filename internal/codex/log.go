package codex

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"lunar/internal/runs"
)

// Codex's own log says when an approval was answered, at once and whatever the
// screen has room for: a dialog as tall as the pane covers all else, and one just
// like it that takes its place changes nothing on screen. The session database
// has the same lines, but seconds later.

const logName = "codex-tui.log"

// logDir is where the Codex of a run keeps its log, "" if Lunar has no place for
// it.
func (a *Adapter) logDir(run runs.Run) string {
	if a.opts.Dir == "" {
		return ""
	}
	return filepath.Join(a.opts.Dir, run.ID, "log")
}

// answers is how far a run's log was read.
type answers struct {
	Offset int64 `json:"offset,omitempty"`
	// Works means that the log names what the user does. It may not, as under
	// another RUST_LOG, and then its silence means nothing.
	Works bool `json:"works,omitempty"`
	// Last is the last answer to an approval. While it stays, so does the dialog.
	// Count is how many answers there were.
	Last  string `json:"last,omitempty"`
	Count int    `json:"count,omitempty"`
	// times are when the answers that the last read found were given, in Unix
	// milliseconds, or 0 for one that does not tell.
	times []int64
	// Recent are the times of the last answer and of those up to startup before
	// it: what they let through may not have begun yet.
	Recent []int64 `json:"recent,omitempty"`
}

// submission is a row about something the user did. Only its start is read, as
// the rest can quote anything.
var submission = regexp.MustCompile(`^(\S+) +[A-Z]+ session_loop\{thread_id=[0-9a-f-]+\}:submission_dispatch\{` +
	`otel\.name="[a-z_.]+" submission\.id="([0-9a-f-]+)" codex\.op="([a-z_]+)"\}`)

// read carries on to the end of the log at path. One that cannot be read says
// nothing from then on.
func (l *answers) read(path string) {
	l.times = nil
	f, err := os.Open(path)
	if err != nil {
		l.Works = false
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		l.Works = false
		return
	}
	if info.Size() < l.Offset {
		l.Offset = 0
	}
	raw, err := io.ReadAll(io.NewSectionReader(f, l.Offset, info.Size()-l.Offset))
	if err != nil {
		l.Works = false
		return
	}
	for {
		row, rest, whole := bytes.Cut(raw, []byte("\n"))
		if !whole {
			return
		}
		l.Offset += int64(len(row)) + 1
		raw = rest
		m := submission.FindSubmatch(row)
		if m == nil {
			continue
		}
		l.Works = true
		switch string(m[3]) {
		case "exec_approval", "patch_approval", "resolve_elicitation", "request_permissions_response":
			// Each has several rows, which can come after those of a later one. The
			// IDs are in the order they were made.
			if id := string(m[2]); id > l.Last {
				l.Last = id
				l.Count++
				var ms int64
				if at, err := time.Parse(time.RFC3339, string(m[1])); err == nil {
					ms = at.UnixMilli()
				}
				l.times = append(l.times, ms)
				l.Recent = slices.DeleteFunc(l.Recent, func(at int64) bool { return at != 0 && ms != 0 && at < ms-startup })
				l.Recent = append(l.Recent, ms)
			}
		}
	}
}
