// Package board stores Lunar's product data and builds the board read model.
//
// A data root holds two SQLite files: the bdd workspace at .bdd/bdd.sqlite
// for cards, and the project catalog and launch settings at board/db.sqlite. Neither is related
// to the bdd workspace used to develop Lunar.
package board

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/viq111/bdd"
	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

const (
	cardPrefix = "lunar"
	actor      = "lunar"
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
CREATE TABLE IF NOT EXISTS removed_projects(slug TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS folders(id INTEGER PRIMARY KEY AUTOINCREMENT, path TEXT NOT NULL UNIQUE);
CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY, value TEXT NOT NULL);
INSERT OR IGNORE INTO settings(key, value) VALUES ('instance', lower(hex(randomblob(16))))`

var (
	ErrInvalid         = errors.New("invalid input")
	ErrCardNotFound    = errors.New("card not found")
	ErrProjectNotFound = errors.New("project not found")
	ErrProjectExists   = errors.New("project already exists")
	ErrProjectOccupied = errors.New("project still has cards")
	ErrCardNotDone     = errors.New("card is not done")
)

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Project is a catalog row.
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
	s := &Store{catalog: db}

	err = s.locked(ctx, func(c catalog) error {
		if _, err := c.tx.ExecContext(ctx, catalogSchema); err != nil {
			return fmt.Errorf("create project catalog: %w", err)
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

// require checks that slug names a project; empty means Unassigned.
func (c catalog) require(ctx context.Context, slug string) error {
	if slug == "" {
		return nil
	}
	var found int
	err := c.tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE slug = ?`, slug).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("project %q: %w", slug, ErrProjectNotFound)
	}
	return err
}

// removed returns the slugs of removed projects. A slug identifies one project
// for good, so that a request made against a stale board never reaches another.
func (c catalog) removed(ctx context.Context) (map[string]bool, error) {
	rows, err := c.tx.QueryContext(ctx, `SELECT slug FROM removed_projects`)
	if err != nil {
		return nil, fmt.Errorf("read removed projects: %w", err)
	}
	defer rows.Close()
	slugs := map[string]bool{}
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, fmt.Errorf("read removed projects: %w", err)
		}
		slugs[slug] = true
	}
	return slugs, rows.Err()
}

// AddProject adds a catalog row. The slug of a removed project is refused with
// ErrProjectExists.
func (s *Store) AddProject(ctx context.Context, p Project) error {
	if !slugPattern.MatchString(p.Slug) {
		return fmt.Errorf("project slug %q: %w", p.Slug, ErrInvalid)
	}
	if strings.TrimSpace(p.Label) == "" || p.Color == "" {
		return fmt.Errorf("project needs a label and a color: %w", ErrInvalid)
	}
	return s.locked(ctx, func(c catalog) error {
		err := c.require(ctx, p.Slug)
		if err == nil {
			return fmt.Errorf("project %q: %w", p.Slug, ErrProjectExists)
		}
		if !errors.Is(err, ErrProjectNotFound) {
			return err
		}
		removed, err := c.removed(ctx)
		if err != nil {
			return err
		}
		if removed[p.Slug] {
			return fmt.Errorf("project slug %q was used by a removed project: %w", p.Slug, ErrProjectExists)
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

// CreateProject adds a project called name, trimmed, after the existing ones.
// Its slug is derived from the name and is one that no project, past or present,
// or stored card has used.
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
		used, err := c.removed(ctx)
		if err != nil {
			return err
		}
		for _, other := range projects {
			used[other.Slug] = true
			p.Ordering = max(p.Ordering, other.Ordering+1)
		}
		cards, err := s.cards.ListCards(ctx, bdd.ListOptions{All: true})
		if err != nil {
			return err
		}
		for _, card := range cards {
			for _, label := range card.Labels {
				if slug, ok := strings.CutPrefix(label, projectPrefix); ok {
					used[slug] = true
				}
			}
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

// RemoveProject removes a project that has no unarchived cards. Archived cards
// keep their records and labels.
func (s *Store) RemoveProject(ctx context.Context, slug string) error {
	if slug == "" {
		return fmt.Errorf("the %s lane cannot be removed: %w", Unassigned, ErrInvalid)
	}
	return s.locked(ctx, func(c catalog) error {
		if err := c.require(ctx, slug); err != nil {
			return err
		}
		cards, err := s.cards.ListCards(ctx, bdd.ListOptions{All: true, Labels: []string{projectPrefix + slug}})
		if err != nil {
			return err
		}
		for _, card := range cards {
			if !slices.Contains(card.Labels, archivedLabel) {
				return fmt.Errorf("project %q: %w", slug, ErrProjectOccupied)
			}
		}
		if _, err := c.tx.ExecContext(ctx, `INSERT INTO removed_projects (slug) VALUES (?)`, slug); err != nil {
			return err
		}
		_, err = c.tx.ExecContext(ctx, `DELETE FROM projects WHERE slug = ?`, slug)
		return err
	})
}

// CreateCard adds a Draft card to a project, or to Unassigned when project is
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

// Move puts a card in a project (empty for Unassigned) and column. Both change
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
