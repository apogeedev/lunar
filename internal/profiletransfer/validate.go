package profiletransfer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/apogeedev/bdd"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/desktopstate"
	"github.com/apogeedev/lunar/internal/runs"
)

// cardPrefix is the ID prefix of the card store that Lunar creates.
const cardPrefix = "lunar"

// column is the definition of one column, as SQLite reports it.
type column struct {
	typ     string
	notNull bool
	dflt    string
	hasDflt bool
	pk      int
}

// table is the structure of a table: what its constraints are, not only how
// its columns are named.
type table struct {
	columns map[string]column
	// indexes, uniqueness constraints and primary keys the table has, by what
	// they cover; names are not compared, as SQLite makes up some.
	indexes map[string]bool
	// foreign keys, by what they reference.
	keys    map[string]bool
	autoinc bool
	noRowID bool
}

// schema is the tables of a store, as the current build creates it.
type schema map[string]*table

// reference builds every store as this build creates it, in dir, and reads what
// they hold. The tables a source may have are then exactly these: there is no
// second description that could drift from the stores.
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

// readSchema reads the structure of every table of db.
func readSchema(ctx context.Context, db *sql.DB) (schema, error) {
	rows, err := db.QueryContext(ctx, `SELECT name, coalesce(sql, '') FROM sqlite_master
		WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	out := schema{}
	for rows.Next() {
		var name, ddl string
		if err := rows.Scan(&name, &ddl); err != nil {
			rows.Close()
			return nil, err
		}
		upper := strings.ToUpper(ddl)
		out[name] = &table{columns: map[string]column{}, indexes: map[string]bool{}, keys: map[string]bool{},
			autoinc: strings.Contains(upper, "AUTOINCREMENT"), noRowID: strings.Contains(upper, "WITHOUT ROWID")}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for name, t := range out {
		if err := readTable(ctx, db, name, t); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func readTable(ctx context.Context, db *sql.DB, name string, t *table) error {
	cols, err := db.QueryContext(ctx, `SELECT name, upper(type), "notnull", dflt_value, pk FROM pragma_table_info(?)`, name)
	if err != nil {
		return err
	}
	for cols.Next() {
		var c column
		var cname string
		var dflt sql.NullString
		if err := cols.Scan(&cname, &c.typ, &c.notNull, &dflt, &c.pk); err != nil {
			cols.Close()
			return err
		}
		c.dflt, c.hasDflt = dflt.String, dflt.Valid
		t.columns[cname] = c
	}
	err = cols.Err()
	cols.Close()
	if err != nil {
		return err
	}
	idx, err := db.QueryContext(ctx, `SELECT l.name, l."unique", l.origin, l.partial,
		(SELECT group_concat(coalesce(i.name, 'expr'), ',') FROM (SELECT name FROM pragma_index_info(l.name) ORDER BY seqno) i)
		FROM pragma_index_list(?) l`, name)
	if err != nil {
		return err
	}
	for idx.Next() {
		var iname, origin string
		var unique, partial int
		var cols sql.NullString
		if err := idx.Scan(&iname, &unique, &origin, &partial, &cols); err != nil {
			idx.Close()
			return err
		}
		t.indexes[fmt.Sprintf("%s unique=%d partial=%d (%s)", origin, unique, partial, cols.String)] = true
	}
	err = idx.Err()
	idx.Close()
	if err != nil {
		return err
	}
	fks, err := db.QueryContext(ctx, `SELECT "table", "from", coalesce("to", ''), on_update, on_delete FROM pragma_foreign_key_list(?)`, name)
	if err != nil {
		return err
	}
	defer fks.Close()
	for fks.Next() {
		var ref, from, to, onUpdate, onDelete string
		if err := fks.Scan(&ref, &from, &to, &onUpdate, &onDelete); err != nil {
			return err
		}
		t.keys[fmt.Sprintf("%s -> %s.%s on update %s on delete %s", from, ref, to, onUpdate, onDelete)] = true
	}
	return fks.Err()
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
// creates, allowing the columns that opening it would add and the plain
// indexes it would create. A table must match in structure, not just in the
// names of its columns: types, NOT NULL, defaults, keys, uniqueness,
// AUTOINCREMENT and foreign keys.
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
	for _, name := range requiredTables[d.name] {
		if _, ok := have[name]; !ok {
			return fmt.Errorf("%s has no %q table: %w", d.name, name, ErrNotLunar)
		}
	}
	for name, t := range have {
		want, ok := ref[name]
		if !ok {
			return fmt.Errorf("%s has an unknown table %q: %w", d.name, name, ErrUnsupported)
		}
		bad := func(format string, args ...any) error {
			return fmt.Errorf("%s: table %q "+format+": %w", append(append([]any{d.name, name}, args...), ErrUnsupported)...)
		}
		for cname, c := range t.columns {
			w, ok := want.columns[cname]
			if !ok {
				return bad("has an unknown column %q", cname)
			}
			if c != w {
				return bad("defines column %q as %+v, not %+v", cname, c, w)
			}
		}
		for cname := range want.columns {
			if _, ok := t.columns[cname]; !ok && !(d.name == runsDB.name && name == "runs" && optionalColumns[cname]) {
				return bad("lacks the column %q", cname)
			}
		}
		if t.autoinc != want.autoinc || t.noRowID != want.noRowID {
			return bad("differs in AUTOINCREMENT or WITHOUT ROWID")
		}
		for key := range t.keys {
			if !want.keys[key] {
				return bad("has the foreign key %s", key)
			}
		}
		for key := range want.keys {
			if !t.keys[key] {
				return bad("lacks the foreign key %s", key)
			}
		}
		for idx := range t.indexes {
			if !want.indexes[idx] {
				return bad("has the index %s", idx)
			}
		}
		for idx := range want.indexes {
			// Plain indexes are made when the store opens; constraints are not.
			if !t.indexes[idx] && !strings.HasPrefix(idx, "c unique=0") {
				return bad("lacks the constraint %s", idx)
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

// checkIdle allows explicitly orphaned remote runs, including ones that still
// have source-side cleanup. An uncertain stop without an explicit orphan is live work.
// It reads only, and never ends, adopts or replays anything.
func checkIdle(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT id, state, disconnected FROM runs
		WHERE state <> 'ended' OR (
			(disconnected <> 0 OR id IN (SELECT run_id FROM remote_stops))
			AND NOT (end_reason = 'orphaned' AND id IN (SELECT run_id FROM remote_runs))
		) ORDER BY created_at, rowid`)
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

// Saved destinations are display metadata, but an external database may have
// bypassed the board's validation. Refuse a destination that could carry a secret.
func checkRemoteDestinations(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT destination FROM remote_machines`)
	if err != nil {
		return classify(ctx, boardDB.name, err)
	}
	defer rows.Close()
	for rows.Next() {
		var destination string
		if err := rows.Scan(&destination); err != nil {
			return classify(ctx, boardDB.name, err)
		}
		if canonical, err := board.CanonicalDestination(destination); err != nil || canonical != destination {
			return fmt.Errorf("invalid saved SSH destination: %w", ErrUnsupported)
		}
	}
	return classify(ctx, boardDB.name, rows.Err())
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
