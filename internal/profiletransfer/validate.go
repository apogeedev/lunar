package profiletransfer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/apogeedev/bdd"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/desktopstate"
	"github.com/apogeedev/lunar/internal/runs"
)

// cardPrefix is the ID prefix of the card store that Lunar creates.
const cardPrefix = "lunar"

// schema is the tables and columns of a store, as the current build creates it.
type schema map[string][]string

// reference builds every store as this build creates it, in dir, and reads what
// they hold. The tables and columns a source may have are then exactly these:
// there is no second description that could drift from the stores.
func reference(ctx context.Context, dir string) (board, runs, desktop schema, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, nil, err
	}
	if err := openRealStores(ctx, dir, true); err != nil {
		return nil, nil, nil, err
	}
	read := func(rel []string) (schema, error) {
		db, err := openSQLite(filepath.Join(append([]string{dir}, rel...)...), true)
		if err != nil {
			return nil, err
		}
		defer db.Close()
		return readSchema(ctx, db)
	}
	if board, err = read(boardDB.rel); err != nil {
		return
	}
	if runs, err = read(runsDB.rel); err != nil {
		return
	}
	desktop, err = read(desktopDB.rel)
	return
}

// readSchema lists the tables of db and their columns.
func readSchema(ctx context.Context, db *sql.DB) (schema, error) {
	rows, err := db.QueryContext(ctx, `SELECT m.name, p.name FROM sqlite_master m, pragma_table_info(m.name) p
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY m.name, p.cid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := schema{}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return nil, err
		}
		out[table] = append(out[table], column)
	}
	return out, rows.Err()
}

// optionalColumns are those that older run stores lack, which the run store
// adds when it opens.
var optionalColumns = map[string]bool{
	"parent_run_id": true, "source_seq": true, "resume_kind": true,
	"summary_text": true, "summary_model": true, "summary_seq": true,
	"summary_stage": true, "summary_status": true, "summary_tries": true, "summary_retry_at": true,
}

// requiredTables are those without which a database is not that of Lunar.
var requiredTables = map[string][]string{
	boardDB.name:   {"projects"},
	runsDB.name:    {"runs", "events"},
	desktopDB.name: {"records"},
}

// checkSchema verifies that db holds nothing but what a store of this build
// creates, allowing the tables and columns that opening it would add.
func checkSchema(ctx context.Context, db *sql.DB, d database, ref schema) error {
	var odd int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type IN ('trigger', 'view')`).Scan(&odd); err != nil {
		return classify(ctx, d.name, err)
	}
	if odd > 0 {
		return fmt.Errorf("%s has triggers or views: %w", d.name, ErrUnsupported)
	}
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return classify(ctx, d.name, err)
	}
	if version != 0 {
		return fmt.Errorf("%s has schema version %d, which this build does not use: %w", d.name, version, ErrUnsupported)
	}
	have, err := readSchema(ctx, db)
	if err != nil {
		return classify(ctx, d.name, err)
	}
	for _, table := range requiredTables[d.name] {
		if _, ok := have[table]; !ok {
			return fmt.Errorf("%s has no %q table: %w", d.name, table, ErrNotLunar)
		}
	}
	for table, columns := range have {
		allowed, ok := ref[table]
		if !ok {
			return fmt.Errorf("%s has an unknown table %q: %w", d.name, table, ErrUnsupported)
		}
		for _, c := range columns {
			if !slices.Contains(allowed, c) {
				return fmt.Errorf("%s: %q has an unknown column %q: %w", d.name, table, c, ErrUnsupported)
			}
		}
		for _, c := range allowed {
			if !slices.Contains(columns, c) && !(d.name == runsDB.name && table == "runs" && optionalColumns[c]) {
				return fmt.Errorf("%s: %q lacks the column %q: %w", d.name, table, c, ErrUnsupported)
			}
		}
	}
	return nil
}

// checkCards verifies that path is the card store of a Lunar board and not
// another workspace, and that this build can read it. It never upgrades it.
func checkCards(ctx context.Context, path string) error {
	db, err := bdd.Open(ctx, bdd.OpenOptions{Path: path, ReadOnly: true})
	if err != nil {
		if errors.Is(err, bdd.ErrSchemaTooNew) {
			return fmt.Errorf("card store: %w: %w", ErrUnsupported, err)
		}
		return classify(ctx, "card store", err)
	}
	db.Close()
	raw, err := openSQLite(path, true)
	if err != nil {
		return classify(ctx, "card store", err)
	}
	defer raw.Close()
	var prefix string
	err = raw.QueryRowContext(ctx, `SELECT prefix FROM workspace WHERE singleton = 1`).Scan(&prefix)
	if err != nil {
		return fmt.Errorf("card store has no workspace: %w: %w", ErrNotLunar, err)
	}
	if prefix != cardPrefix {
		return fmt.Errorf("card store belongs to workspace %q: %w", prefix, ErrNotLunar)
	}
	// Lunar keeps neither runes nor memories; a workspace with them is another tool's.
	for _, table := range []string{"runes", "memories"} {
		var n int
		err := raw.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n)
		if err != nil && !strings.Contains(err.Error(), "no such table") {
			return classify(ctx, "card store", err)
		}
		if n > 0 {
			return fmt.Errorf("card store holds %s of a project workspace: %w", table, ErrNotLunar)
		}
	}
	return nil
}

// checkIdle fails unless every run has ended and none is marked disconnected.
// It reads only, and never ends, adopts or replays anything.
func checkIdle(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT id, state, disconnected FROM runs
		WHERE state <> 'ended' OR disconnected <> 0 ORDER BY created_at, rowid`)
	if err != nil {
		return classify(ctx, "run store", err)
	}
	defer rows.Close()
	var live []string
	n := 0
	for rows.Next() {
		var id, state string
		var disconnected int
		if err := rows.Scan(&id, &state, &disconnected); err != nil {
			return classify(ctx, "run store", err)
		}
		if n++; len(live) < 3 {
			live = append(live, fmt.Sprintf("%s (%s)", id, state))
		}
	}
	if err := rows.Err(); err != nil {
		return classify(ctx, "run store", err)
	}
	if n > 0 {
		return fmt.Errorf("%d runs are not ended, such as %s: %w", n, strings.Join(live, ", "), ErrLiveRuns)
	}
	return nil
}

// openRealStores opens and closes the stores of root as the app would, which
// proves that they work and brings older ones up to date. Only a copy or a
// reference is ever given to it. The desktop store is opened if asked.
func openRealStores(ctx context.Context, root string, desktop bool) error {
	b, err := board.Open(ctx, root)
	if err != nil {
		return fmt.Errorf("open the board: %w", err)
	}
	if err := b.Close(); err != nil {
		return err
	}
	m, err := runs.Open(ctx, root, runs.Options{})
	if err != nil {
		return fmt.Errorf("open the runs: %w", err)
	}
	if err := m.Close(); err != nil {
		return err
	}
	// Opening made the claims directory, which belongs to a supervisor.
	if err := os.Remove(filepath.Join(root, "runs", "claims")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if desktop {
		d, err := desktopstate.Open(ctx, root)
		if err != nil {
			return fmt.Errorf("open the desktop state: %w", err)
		}
		return d.Close()
	}
	return nil
}
