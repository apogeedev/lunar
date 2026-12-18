package profiletransfer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"modernc.org/sqlite"
)

// openSQLite opens path. A read-only connection can never write, so it cannot
// change a database that a coordinator is still holding open.
func openSQLite(path string, readOnly bool) (*sql.DB, error) {
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(1000)")
	if readOnly {
		query.Set("mode", "ro")
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// classify turns a SQLite failure into one of this package's errors.
func classify(ctx context.Context, what string, err error) error {
	if err == nil {
		return nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("transfer cancelled: %w", cerr)
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case 5, 6: // BUSY, LOCKED
			return fmt.Errorf("%s: %w: %w", what, ErrInUse, err)
		case 11, 26: // CORRUPT, NOTADB
			return fmt.Errorf("%s: %w: %w", what, ErrCorrupt, err)
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// integrity fails unless SQLite finds the database sound.
func integrity(ctx context.Context, db *sql.DB, what string) error {
	rows, err := db.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return classify(ctx, what, err)
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return classify(ctx, what, err)
		}
		if line != "ok" {
			if len(problems) < 3 {
				problems = append(problems, line)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return classify(ctx, what, err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s: %w: %s", what, ErrCorrupt, strings.Join(problems, "; "))
	}
	return nil
}

// snapshot writes a consistent copy of the database at src to dst, which must
// not exist, after checking that src is sound. VACUUM INTO reads in one
// transaction, so the copy is of one moment, WAL included.
func snapshot(ctx context.Context, src string, readOnly bool, dst, what string) error {
	db, err := openSQLite(src, readOnly)
	if err != nil {
		return classify(ctx, what, err)
	}
	defer db.Close()
	if err := integrity(ctx, db, what); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		return classify(ctx, what, err)
	}
	return nil
}
