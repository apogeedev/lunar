// Package desktopstate keeps what the page of the Mac app must find again after
// Quit: unsent text, launcher choices, the keys of launches in doubt, collapsed
// project lanes, and notification preferences. A browser keeps the same in its
// localStorage, which WebKit writes to disk only some time after a change.
//
// It is one SQLite file in the data root, desktop/db.sqlite, so every profile has
// its own. Only the Mac app opens it, under the lock of package profile.
//
// The page reads its records once, with OpenPage, and then saves each change. The
// store takes only the newest page's changes, in the order that page made them,
// so a save that arrives late never replaces a newer one.
//
// Native code that notifies uses Notifications and SetNotifications:
//
//	prefs, err := app.State.Notifications(ctx) // both off until set
//	err = app.State.SetNotifications(ctx, desktopstate.Notifications{Input: true})
//
// They are on disk when SetNotifications returns, are not among the page's
// records, and cannot be reached by saving one. The page has them at
// /api/desktop/notifications.
package desktopstate

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

var (
	ErrInvalid = errors.New("invalid desktop state")
	// ErrTooLarge is a record over its limit, or one the store has no room for.
	ErrTooLarge = errors.New("desktop state is too large")
	// ErrStale is a change overtaken by a newer one, or by a newer page.
	ErrStale = errors.New("desktop state has newer changes")
)

const (
	// MaxText bounds one text. No card or launch takes more.
	MaxText     = 1 << 20
	maxName     = 256 // of an ID, a key or a revision
	maxChoices  = 64 << 10
	maxPending  = 32
	maxRecords  = 10000
	maxAllBytes = 64 << 20
)

// Kind is a kind of page record.
type Kind string

const (
	Choices   Kind = "launch"     // the launcher's selections; no ID
	Draft     Kind = "draft"      // a launch prompt, by card ID
	CardText  Kind = "card"       // a New card text, by project slug; Unassigned has the empty one
	BugReport Kind = "bug-report" // the bug report text; no ID
	Lane      Kind = "lane"       // a collapsed lane, by project slug; Unassigned has the empty one
)

type choices struct {
	FolderID *int64                    `json:"folderId"`
	Runtime  string                    `json:"runtime"`
	Models   map[string]choice         `json:"models"`
	Remote   *remoteChoice             `json:"remote,omitempty"`
	Machines map[string]*machineChoice `json:"machines,omitempty"`
}

// These are profile-relative preferences. The launcher checks the current
// machine, directory and runtime before using them.
type remoteChoice struct {
	Kind    string `json:"kind"`
	Machine string `json:"machine"`
	Target  string `json:"target"`
}

type machineChoice struct {
	Runtime string            `json:"runtime,omitempty"`
	Models  map[string]choice `json:"models,omitempty"`
}

type choice struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

type text struct {
	Text string `json:"text"`
}

type lane struct {
	Collapsed bool `json:"collapsed"`
}

type draft struct {
	Text    string    `json:"text"`
	Rev     string    `json:"rev,omitempty"`
	Pending []pending `json:"pending,omitempty"`
}

// pending is a launch whose delivery is not known. See launch-model.js.
type pending struct {
	Key string `json:"key"`
	Rev string `json:"rev"`
	Run string `json:"run,omitempty"`
}

// Record is one value kept for the page.
type Record struct {
	Kind  Kind            `json:"kind"`
	ID    string          `json:"id"`
	Value json.RawMessage `json:"value"`
}

// Change replaces a record, or deletes it if its Value is empty or null.
type Change struct {
	Record
	Page int64 `json:"page"` // from OpenPage
	Seq  int64 `json:"seq"`  // above that of every earlier change of the page
}

// Notifications are what the person wants to be notified about.
type Notifications struct {
	Input  bool `json:"input"`  // an agent needs input
	Finish bool `json:"finish"` // an agent finished its turn
}

const schema = `CREATE TABLE IF NOT EXISTS records(
	kind TEXT NOT NULL,
	id TEXT NOT NULL,
	size INTEGER NOT NULL,
	value TEXT NOT NULL,
	PRIMARY KEY(kind, id)
);
CREATE TABLE IF NOT EXISTS preferences(name TEXT PRIMARY KEY, value TEXT NOT NULL)`

const notificationsName = "notifications"

// Store is safe for concurrent use. One process at a time may have it open.
type Store struct {
	db *sql.DB

	mu   sync.Mutex // orders the pages and their changes
	page int64
	seq  int64 // the last change taken from page
}

// Open opens the store under root, an absolute path, creating it if needed.
func Open(ctx context.Context, root string) (*Store, error) {
	path := filepath.Join(root, "desktop", "db.sqlite")
	if !filepath.IsAbs(path) || strings.ContainsRune(path, '?') {
		return nil, fmt.Errorf("data root %q: %w", root, ErrInvalid)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create desktop state: %w", err)
	}
	// A commit is on disk when it returns.
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open desktop state: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("open desktop state: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// OpenPage returns all records and the number of a new page, which the changes
// must name. From then on those of earlier pages are refused as stale.
func (s *Store) OpenPage(ctx context.Context) (page int64, records []Record, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT kind, id, value FROM records ORDER BY kind, id`)
	if err != nil {
		return 0, nil, fmt.Errorf("read desktop state: %w", err)
	}
	defer rows.Close()
	records = []Record{}
	for rows.Next() {
		var r Record
		var value string
		if err := rows.Scan(&r.Kind, &r.ID, &value); err != nil {
			return 0, nil, fmt.Errorf("read desktop state: %w", err)
		}
		r.Value = json.RawMessage(value)
		// A damaged record must not take the others with it.
		if _, err := normalize(r); err == nil {
			records = append(records, r)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, nil, fmt.Errorf("read desktop state: %w", err)
	}
	s.page++
	s.seq = 0
	return s.page, records, nil
}

// Save applies a change, which is on disk when Save returns.
func (s *Store) Save(ctx context.Context, c Change) error {
	value, err := normalize(c.Record)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Page == 0 || c.Page != s.page || c.Seq <= s.seq {
		return ErrStale
	}
	// Also if it fails: the page repeats it as a later change.
	s.seq = c.Seq
	if value == nil {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM records WHERE kind = ? AND id = ?`, c.Kind, c.ID); err != nil {
			return fmt.Errorf("delete desktop state: %w", err)
		}
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("save desktop state: %w", err)
	}
	defer tx.Rollback()
	var count, size int64
	err = tx.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(size), 0) FROM records WHERE NOT (kind = ? AND id = ?)`,
		c.Kind, c.ID).Scan(&count, &size)
	if err != nil {
		return fmt.Errorf("save desktop state: %w", err)
	}
	if count >= maxRecords || size+int64(len(value)) > maxAllBytes {
		return fmt.Errorf("no room for another record: %w", ErrTooLarge)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO records(kind, id, size, value) VALUES (?, ?, ?, ?)
		ON CONFLICT(kind, id) DO UPDATE SET size = excluded.size, value = excluded.value`,
		c.Kind, c.ID, len(value), string(value)); err != nil {
		return fmt.Errorf("save desktop state: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("save desktop state: %w", err)
	}
	return nil
}

// Notifications reads the preferences. What was never set is off.
func (s *Store) Notifications(ctx context.Context) (Notifications, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM preferences WHERE name = ?`, notificationsName).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return Notifications{}, nil
	}
	if err != nil {
		return Notifications{}, fmt.Errorf("read notification preferences: %w", err)
	}
	var prefs Notifications
	if err := json.Unmarshal([]byte(value), &prefs); err != nil {
		return Notifications{}, fmt.Errorf("read notification preferences: %w", err)
	}
	return prefs, nil
}

// SetNotifications stores the preferences.
func (s *Store) SetNotifications(ctx context.Context, prefs Notifications) error {
	value, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO preferences(name, value) VALUES (?, ?)
		ON CONFLICT(name) DO UPDATE SET value = excluded.value`, notificationsName, string(value)); err != nil {
		return fmt.Errorf("save notification preferences: %w", err)
	}
	return nil
}

// normalize checks a record against its kind and returns the value to store, or
// nil for a deletion.
func normalize(r Record) ([]byte, error) {
	var value any
	named := false // whether the kind has a record for each ID
	switch r.Kind {
	case Choices:
		value = &choices{}
	case Draft:
		value, named = &draft{}, true
	case CardText:
		value, named = &text{}, true
	case BugReport:
		value = &text{}
	case Lane:
		value, named = &lane{}, true
	default:
		return nil, fmt.Errorf("kind %q: %w", r.Kind, ErrInvalid)
	}
	if !validName(r.ID) || (!named && r.ID != "") || (r.Kind == Draft && r.ID == "") {
		return nil, fmt.Errorf("ID of a %s: %w", r.Kind, ErrInvalid)
	}
	if raw := bytes.TrimSpace(r.Value); len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(r.Value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return nil, fmt.Errorf("value of a %s: %w", r.Kind, ErrInvalid)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("value of a %s: %w", r.Kind, ErrInvalid)
	}
	var written string
	switch v := value.(type) {
	case *choices:
		if at := v.Remote; at != nil && (at.Kind != "remote" || !validPreferenceID(at.Machine) || !validPreferenceID(at.Target)) {
			return nil, fmt.Errorf("remote launcher choice: %w", ErrInvalid)
		}
		for id, prefs := range v.Machines {
			if !validPreferenceID(id) || prefs == nil {
				return nil, fmt.Errorf("machine launcher choices: %w", ErrInvalid)
			}
		}
	case *text:
		written = v.Text
	case *lane:
		if !v.Collapsed {
			return nil, fmt.Errorf("value of a %s: %w", r.Kind, ErrInvalid)
		}
	case *draft:
		written = v.Text
		if len(v.Pending) > maxPending || !validName(v.Rev) {
			return nil, fmt.Errorf("launches of a draft: %w", ErrInvalid)
		}
		for _, p := range v.Pending {
			if p.Key == "" || !validName(p.Key) || !validName(p.Rev) || !validName(p.Run) {
				return nil, fmt.Errorf("launches of a draft: %w", ErrInvalid)
			}
		}
	}
	if len(written) > MaxText {
		return nil, fmt.Errorf("text of a %s: %w", r.Kind, ErrTooLarge)
	}
	out, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if r.Kind == Choices && len(out) > maxChoices {
		return nil, fmt.Errorf("launcher choices: %w", ErrTooLarge)
	}
	return out, nil
}

func validPreferenceID(id string) bool {
	return id != "" && validName(id)
}

func validName(name string) bool {
	return len(name) <= maxName && utf8.ValidString(name) && !strings.ContainsFunc(name, unicode.IsControl)
}
