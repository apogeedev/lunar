// Package board stores Lunar's product data and builds the board read model.
//
// A data root holds two SQLite files: the bdd workspace at .bdd/bdd.sqlite
// for cards, and the project catalog, launch settings, local folders and remote
// targets at board/db.sqlite. Neither is related to the bdd workspace used to
// develop Lunar.
package board

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apogeedev/bdd"
	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

const (
	cardPrefix = "lunar"
	actor      = "lunar"
	// cardsSchema is the bdd schema version Retitle writes to directly.
	cardsSchema = 8
)

const catalogSchema = `CREATE TABLE IF NOT EXISTS projects(
	slug TEXT PRIMARY KEY,
	label TEXT NOT NULL,
	hint TEXT NOT NULL DEFAULT '',
	color TEXT NOT NULL,
	ordering INTEGER NOT NULL DEFAULT 0,
	hidden INTEGER NOT NULL DEFAULT 0,
	created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS folders(id INTEGER PRIMARY KEY AUTOINCREMENT, path TEXT NOT NULL UNIQUE);
CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY, value TEXT NOT NULL);
INSERT OR IGNORE INTO settings(key, value) VALUES ('instance', lower(hex(randomblob(16))))`

var (
	ErrInvalid         = errors.New("invalid input")
	ErrCardNotFound    = errors.New("card not found")
	ErrProjectNotFound = errors.New("project not found")
	ErrProjectExists   = errors.New("project already exists")
	ErrCardNotDone     = errors.New("card is not done")
)

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Project is a catalog row. Cards belong to it by their project:<slug> label. A
// hidden project is off the board, and so are its cards.
type Project struct {
	Slug     string
	Label    string
	Hint     string
	Color    string
	Ordering int
	Hidden   bool
}

// Store is the product data under one data root. It is safe for concurrent use.
type Store struct {
	root    string
	catalog *sql.DB
	cards   *bdd.DB
}

// Open opens the store under root, creating it if needed. root must be an
// absolute path, so the current directory never selects the data, and must not
// contain '?', which bdd rejects in a database path.
func Open(ctx context.Context, root string) (*Store, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("data root %q must be an absolute path: %w", root, ErrInvalid)
	}
	// Checked here so that a refused root is left untouched.
	if strings.ContainsRune(root, '?') {
		return nil, fmt.Errorf("data root %q must not contain '?': %w", root, ErrInvalid)
	}
	catalogPath := filepath.Join(root, "board", "db.sqlite")
	cardsPath := filepath.Join(root, ".bdd", "bdd.sqlite")
	for _, path := range []string{catalogPath, cardsPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create data directory: %w", err)
		}
	}

	// Immediate transactions take the write lock up front, which serializes
	// board operations across processes sharing a data root.
	dsn := url.URL{Scheme: "file", Path: catalogPath, RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open project catalog: %w", err)
	}
	// One connection also serializes operations within this process.
	db.SetMaxOpenConns(1)
	s := &Store{root: root, catalog: db}

	err = s.locked(ctx, func(c catalog) error {
		if _, err := c.tx.ExecContext(ctx, catalogSchema); err != nil {
			return fmt.Errorf("create project catalog: %w", err)
		}
		if _, err := c.tx.ExecContext(ctx, remoteSchema); err != nil {
			return fmt.Errorf("create remote targets: %w", err)
		}
		s.cards, err = openCards(ctx, cardsPath)
		return err
	})
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// openCards opens the bdd workspace at path. The caller holds the store lock.
func openCards(ctx context.Context, path string) (*bdd.DB, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		// Initialize aside and rename, so an interrupted first start
		// cannot leave a half-built database behind.
		partial := path + ".partial"
		for _, stale := range []string{partial, partial + "-wal", partial + "-shm"} {
			if err := os.Remove(stale); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("create card store: %w", err)
			}
		}
		db, err := bdd.Init(ctx, bdd.InitOptions{DBPath: partial, Prefix: cardPrefix})
		if err != nil {
			return nil, fmt.Errorf("create card store: %w", err)
		}
		if err := db.Close(); err != nil {
			return nil, fmt.Errorf("create card store: %w", err)
		}
		if err := os.Rename(partial, path); err != nil {
			return nil, fmt.Errorf("create card store: %w", err)
		}
	}
	db, err := bdd.Open(ctx, bdd.OpenOptions{Path: path})
	if err != nil {
		return nil, fmt.Errorf("open card store: %w", err)
	}
	if err := db.Upgrade(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("upgrade card store: %w", err)
	}
	return db, nil
}

// Close releases both databases.
func (s *Store) Close() error {
	var err error
	if s.cards != nil {
		err = s.cards.Close()
	}
	return errors.Join(err, s.catalog.Close())
}

// locked runs fn holding the store lock. Catalog changes made through c commit
// only if fn succeeds. Card writes commit on their own, so fn must make them
// last.
func (s *Store) locked(ctx context.Context, fn func(c catalog) error) error {
	conn, err := s.catalog.Conn(ctx)
	if err != nil {
		return fmt.Errorf("lock board: %w", err)
	}
	defer conn.Close()
	// Cancelling ctx must not roll back the lock while fn is still writing,
	// nor turn a completed card write into a reported failure.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return fmt.Errorf("lock board: %w", err)
	}
	defer tx.Rollback()
	if err := fn(catalog{tx}); err != nil {
		return err
	}
	return tx.Commit()
}

type catalog struct{ tx *sql.Tx }

// projects returns every project, hidden ones included, in display order.
func (c catalog) projects(ctx context.Context) ([]Project, error) {
	rows, err := c.tx.QueryContext(ctx,
		`SELECT slug, label, hint, color, ordering, hidden FROM projects ORDER BY ordering, created_at, slug`)
	if err != nil {
		return nil, fmt.Errorf("read project catalog: %w", err)
	}
	defer rows.Close()
	var projects []Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.Slug, &p.Label, &p.Hint, &p.Color, &p.Ordering, &p.Hidden); err != nil {
			return nil, fmt.Errorf("read project catalog: %w", err)
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

// require checks that slug names a visible project; empty means Unassigned.
func (c catalog) require(ctx context.Context, slug string) error {
	if slug == "" {
		return nil
	}
	var found int
	err := c.tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE slug = ? AND NOT hidden`, slug).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("project %q: %w", slug, ErrProjectNotFound)
	}
	return err
}

// AddProject adds a catalog row. The slug of another project, hidden or visible,
// is refused with ErrProjectExists.
func (s *Store) AddProject(ctx context.Context, p Project) error {
	if !slugPattern.MatchString(p.Slug) {
		return fmt.Errorf("project slug %q: %w", p.Slug, ErrInvalid)
	}
	if strings.TrimSpace(p.Label) == "" || p.Color == "" {
		return fmt.Errorf("project needs a label and a color: %w", ErrInvalid)
	}
	return s.locked(ctx, func(c catalog) error {
		projects, err := c.projects(ctx)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(projects, func(other Project) bool { return other.Slug == p.Slug }) {
			return fmt.Errorf("project %q: %w", p.Slug, ErrProjectExists)
		}
		_, err = c.tx.ExecContext(ctx,
			`INSERT INTO projects (slug, label, hint, color, ordering, hidden) VALUES (?, ?, ?, ?, ?, ?)`,
			p.Slug, p.Label, p.Hint, p.Color, p.Ordering, p.Hidden)
		return err
	})
}

// MaxProjectName is the longest project name CreateProject accepts, in runes.
const MaxProjectName = 80

// newProjectColor is the catalog color of projects created by name.
const newProjectColor = "#52745C"

// CreateProject puts a project called name, trimmed, on the board. Names match
// regardless of case. A hidden project of that name returns as it was; failing
// that, a visible one is refused with ErrProjectExists. A new project goes last,
// and shows the cards that already carry its label.
func (s *Store) CreateProject(ctx context.Context, name string) (Project, error) {
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > MaxProjectName {
		return Project{}, fmt.Errorf("project name must have 1 to %d characters: %w", MaxProjectName, ErrInvalid)
	}
	p := Project{Label: name, Color: newProjectColor}
	err := s.locked(ctx, func(c catalog) error {
		projects, err := c.projects(ctx)
		if err != nil {
			return err
		}
		used := map[string]bool{}
		exists := false
		for _, other := range projects {
			if strings.EqualFold(strings.TrimSpace(other.Label), name) {
				// Older boards can have several projects of one name, so a
				// visible one does not keep a hidden one from returning.
				if other.Hidden {
					p = other
					p.Hidden = false
					_, err := c.tx.ExecContext(ctx, `UPDATE projects SET hidden = 0 WHERE slug = ?`, p.Slug)
					return err
				}
				exists = true
			}
			used[other.Slug] = true
			p.Ordering = max(p.Ordering, other.Ordering+1)
		}
		if exists {
			return fmt.Errorf("project %q: %w", name, ErrProjectExists)
		}
		base := slugify(name)
		p.Slug = base
		for n := 2; used[p.Slug]; n++ {
			p.Slug = fmt.Sprintf("%s-%d", base, n)
		}
		_, err = c.tx.ExecContext(ctx,
			`INSERT INTO projects (slug, label, color, ordering) VALUES (?, ?, ?, ?)`,
			p.Slug, p.Label, p.Color, p.Ordering)
		return err
	})
	if err != nil {
		return Project{}, err
	}
	return p, nil
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// slugify reduces name to at most 48 slug characters, leaving room within
// slugPattern for a numeric suffix.
func slugify(name string) string {
	slug := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	slug = strings.TrimRight(slug[:min(len(slug), 48)], "-")
	if slug == "" {
		return "project"
	}
	return slug
}

// RemoveProject hides a project and with it its cards, which are not written.
// CreateProject with the same name brings both back.
func (s *Store) RemoveProject(ctx context.Context, slug string) error {
	if slug == "" {
		return fmt.Errorf("the %s lane cannot be removed: %w", Unassigned, ErrInvalid)
	}
	return s.locked(ctx, func(c catalog) error {
		if err := c.require(ctx, slug); err != nil {
			return err
		}
		_, err := c.tx.ExecContext(ctx, `UPDATE projects SET hidden = 1 WHERE slug = ?`, slug)
		return err
	})
}

// MoveProject puts a visible project directly before the visible project
// before, or last when before is empty. Every project, hidden ones included, is
// renumbered from 0, so hidden projects keep their place in the list and older
// rows that share an ordering value end up distinct. Moving a project before
// itself changes nothing.
func (s *Store) MoveProject(ctx context.Context, slug, before string) error {
	if slug == "" {
		return fmt.Errorf("the %s lane cannot be moved: %w", Unassigned, ErrInvalid)
	}
	return s.locked(ctx, func(c catalog) error {
		if err := c.require(ctx, slug); err != nil {
			return err
		}
		if err := c.require(ctx, before); err != nil {
			return err
		}
		if slug == before {
			return nil
		}
		projects, err := c.projects(ctx)
		if err != nil {
			return err
		}
		from := slices.IndexFunc(projects, func(p Project) bool { return p.Slug == slug })
		moved := projects[from]
		projects = slices.Delete(projects, from, from+1)
		to := len(projects)
		if before != "" {
			to = slices.IndexFunc(projects, func(p Project) bool { return p.Slug == before })
		}
		projects = slices.Insert(projects, to, moved)
		for i, p := range projects {
			if p.Ordering == i {
				continue
			}
			if _, err := c.tx.ExecContext(ctx, `UPDATE projects SET ordering = ? WHERE slug = ?`, i, p.Slug); err != nil {
				return fmt.Errorf("reorder projects: %w", err)
			}
		}
		return nil
	})
}

// CreateCard adds a Draft card to a visible project, or to Unassigned when project is
// empty. The title and description are stored exactly as given.
func (s *Store) CreateCard(ctx context.Context, project, title, description string) (Card, error) {
	if strings.TrimSpace(title) == "" {
		return Card{}, fmt.Errorf("card needs a title: %w", ErrInvalid)
	}
	in := bdd.CreateCard{Title: title, Type: bdd.CardTypeTask, Description: &description, CreatedBy: actor}
	if project != "" {
		in.Labels = []string{projectPrefix + project}
	}
	var card Card
	err := s.locked(ctx, func(c catalog) error {
		if err := c.require(ctx, project); err != nil {
			return err
		}
		stored, err := s.cards.CreateCard(ctx, in)
		if err != nil {
			return err
		}
		card = Card{ID: stored.ID, Project: project, Column: Draft, Title: stored.Title, Description: stored.Description}
		return nil
	})
	return card, err
}

// Move puts a card in a visible project (empty for Unassigned) and column. Both change
// in one write, and a failed move leaves the card unchanged.
//
// A move out of Done is the accepted exception. bdd has no atomic
// reopen-with-update, so ReopenCard and UpdateCard are separate transactions,
// preceded by one that adds reopeningLabel. If the move fails or the process
// stops after ReopenCard, the stored card stays open, with closed_at cleared,
// its revision bumped and the marker present. The board still shows it in Done,
// in its old lane, and moving it again completes the transition.
func (s *Store) Move(ctx context.Context, id, project string, column Column) error {
	status, ok := columnStatus[column]
	if !ok {
		return fmt.Errorf("column %q: %w", column, ErrInvalid)
	}
	return s.locked(ctx, func(c catalog) error {
		if err := c.require(ctx, project); err != nil {
			return err
		}
		card, err := s.cards.GetCard(ctx, id)
		if errors.Is(err, bdd.ErrNotFound) || err == nil && slices.Contains(card.Labels, archivedLabel) {
			return fmt.Errorf("card %q: %w", id, ErrCardNotFound)
		}
		if err != nil {
			return err
		}

		update := bdd.UpdateCard{Actor: actor}
		target := projectPrefix + project
		for _, label := range card.Labels {
			stale := strings.HasPrefix(label, projectPrefix) && label != target
			if stale || strings.HasPrefix(label, columnPrefix) || label == reopeningLabel {
				update.RemoveLabels = append(update.RemoveLabels, label)
			}
		}
		if project != "" {
			update.AddLabels = []string{target}
		}

		// Reject what UpdateCard would refuse before the path out of Done has
		// written anything.
		for _, label := range slices.Concat(update.AddLabels, update.RemoveLabels) {
			if label == "" || len(label) > bdd.MaxLabelBytes || !utf8.ValidString(label) {
				return fmt.Errorf("label %q: %w", label, ErrInvalid)
			}
		}

		switch {
		case card.Status == status:
		case card.Status == bdd.StatusClosed:
			// bdd leaves a closed status only through ReopenCard. The marker
			// keeps the card in Done until the update below commits.
			if _, err := s.cards.AddLabel(ctx, id, reopeningLabel, actor); err != nil {
				return err
			}
			if _, err := s.cards.ReopenCard(ctx, id, actor); err != nil {
				return err
			}
			update.RemoveLabels = append(update.RemoveLabels, reopeningLabel)
			update.Status = &status
		default:
			update.Status = &status
		}
		_, err = s.cards.UpdateCard(ctx, id, update)
		return err
	})
}

// Retitle changes a card's title to `to` if it is still `from`. A card titled
// otherwise since is left alone, without an error.
//
// bdd has no conditional update, and a GetCard then UpdateCard would let a bdd
// client's edit committed in between be overwritten. So the comparison and the
// write are one immediate transaction on the bdd database, which makes the same
// change as bdd's own title update: the title, updated_at, the revision, and an
// "update" event. It is written for bdd schema version cardsSchema only, and
// refuses a database that is on another one.
func (s *Store) Retitle(ctx context.Context, id, from, to string) error {
	if strings.TrimSpace(to) == "" || !utf8.ValidString(to) {
		return fmt.Errorf("card needs a title: %w", ErrInvalid)
	}
	return s.locked(ctx, func(catalog) error {
		dsn := url.URL{Scheme: "file", Path: s.cards.Path(), RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)"}
		db, err := sql.Open("sqlite", dsn.String())
		if err != nil {
			return err
		}
		defer db.Close()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// Read here, as a newer bdd may have migrated the file since it was opened.
		var version int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version != cardsSchema {
			return fmt.Errorf("retitle: card store schema %d, written for %d", version, cardsSchema)
		}
		var title string
		err = tx.QueryRowContext(ctx, `SELECT title FROM cards WHERE id = ?`, id).Scan(&title)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("card %q: %w", id, ErrCardNotFound)
		}
		if err != nil || title != from {
			return err
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		var revision int64
		if err := tx.QueryRowContext(ctx,
			`UPDATE cards SET updated_at = ?, revision = revision + 1, title = ? WHERE id = ? RETURNING revision`,
			now, to, id).Scan(&revision); err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]string{"title": to})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO events (subject_kind, subject_key, revision, action, actor, payload_json, created_at) VALUES ('card', ?, ?, 'update', ?, ?, ?)`,
			id, revision, actor, string(payload), now); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// Archive takes a Done card off the board. The stored record is kept whole, and
// archiving an archived card changes nothing. A card in another column is
// refused with ErrCardNotDone.
func (s *Store) Archive(ctx context.Context, id string) error {
	return s.locked(ctx, func(catalog) error {
		card, err := s.cards.GetCard(ctx, id)
		if errors.Is(err, bdd.ErrNotFound) {
			return fmt.Errorf("card %q: %w", id, ErrCardNotFound)
		}
		if err != nil {
			return err
		}
		if slices.Contains(card.Labels, archivedLabel) {
			return nil
		}
		if columnOf(*card) != Done {
			return fmt.Errorf("card %q: %w", id, ErrCardNotDone)
		}
		_, err = s.cards.AddLabel(ctx, id, archivedLabel, actor)
		return err
	})
}

// Unarchive restores an archived card to the board. A card that is already
// unarchived is left untouched.
func (s *Store) Unarchive(ctx context.Context, id string) error {
	return s.locked(ctx, func(catalog) error {
		card, err := s.cards.GetCard(ctx, id)
		if err == nil && slices.Contains(card.Labels, archivedLabel) {
			_, err = s.cards.RemoveLabel(ctx, id, archivedLabel, actor)
		}
		if errors.Is(err, bdd.ErrNotFound) {
			return fmt.Errorf("card %q: %w", id, ErrCardNotFound)
		}
		return err
	})
}
