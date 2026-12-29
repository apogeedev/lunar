package runs

import (
	"context"
	"database/sql"
	"errors"
)

// ErrNotInterrupted means the exact source no longer has a sidebar entry.
var ErrNotInterrupted = errors.New("conversation is no longer interrupted")

// ErrForkRefused is returned by a recovery command builder only when it knows
// a native fork was refused before spawning. The store records it with the end.
var ErrForkRefused = errors.New("native fork refused before spawn")

func retireInterruption(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE runs SET interrupted = NULL
		WHERE interrupted = 1 AND card_id = (SELECT card_id FROM runs WHERE id = ?)`, id)
	return err
}
