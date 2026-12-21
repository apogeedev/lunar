package journal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/apogeedev/lunar/internal/remote"
)

// Operation states.
const (
	pending = "pending"
	replied = "replied"
	failed  = "failed"
)

// request identifies what an operation asked for, to tell a retry from another
// request under the same ID.
func request(call remote.Call) (string, error) {
	args := call.Args
	if len(args) > 0 {
		// The same arguments, however they were spaced or ordered. Numbers stay
		// as written: as float64, different ones could become the same.
		if !json.Valid(args) {
			return "", fmt.Errorf("%w: operation args are not JSON", ErrInvalid)
		}
		d := json.NewDecoder(bytes.NewReader(args))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			return "", fmt.Errorf("%w: operation args: %v", ErrInvalid, err)
		}
		var err error
		if args, err = json.Marshal(v); err != nil {
			return "", fmt.Errorf("%w: operation args: %v", ErrInvalid, err)
		}
	}
	raw, err := json.Marshal(remote.Call{Op: call.Op, Run: call.Run, Args: args})
	if err != nil {
		return "", fmt.Errorf("%w: operation: %v", ErrInvalid, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// Begin records that call.Operation is about to be performed, before it is. It
// returns begun true to the one caller that must perform it and then Finish it.
// Any other gets what the operation's caller is to be told: its reply, pending
// while it is not finished, or its *remote.Error. An operation that finished as
// NotApplied had no effect and is begun again. An ID used before for another
// request is ErrReused.
//
// An operation still pending when the relay died stays pending: only whoever
// performs it can find out what became of it (see Pending).
func (j *Journal) Begin(ctx context.Context, call remote.Call) (reply remote.Reply, begun bool, err error) {
	if remote.ValidID(call.Operation) != nil {
		return remote.Reply{}, false, fmt.Errorf("%w: operation ID", ErrInvalid)
	}
	req, err := request(call)
	if err != nil {
		return remote.Reply{}, false, err
	}
	var state, answer string
	err = j.add(ctx, "begin operation", func(tx *sql.Tx) (bool, error) {
		var was string
		err := tx.QueryRowContext(ctx, `SELECT request, state, answer FROM operations WHERE id = ?`, call.Operation).Scan(&was, &state, &answer)
		if errors.Is(err, sql.ErrNoRows) {
			begun = true
			if _, err = tx.ExecContext(ctx, `INSERT INTO operations (id, request, state) VALUES (?, ?, ?)`, call.Operation, req, pending); err != nil {
				return true, err
			}
			var ref remote.RunRef
			if call.Run != nil {
				ref = *call.Run
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO operation_targets (id, op, run, generation) VALUES (?, ?, ?, ?)`,
				call.Operation, call.Op, ref.Run, int64(ref.Generation))
			return true, err
		}
		if err != nil {
			return false, err
		}
		if was != req {
			return false, ErrReused
		}
		var e *remote.Error
		if _, err := outcome(state, answer); errors.As(err, &e) && e.Outcome == remote.NotApplied {
			begun = true
			_, err = tx.ExecContext(ctx, `UPDATE operations SET state = ?, answer = '' WHERE id = ?`, pending, call.Operation)
			return true, err
		}
		return false, nil
	})
	if err != nil || begun {
		return remote.Reply{}, err == nil && begun, err
	}
	reply, err = outcome(state, answer)
	return reply, false, err
}

// Finish records the outcome of a pending operation: reply, or failure when not
// nil. Only an outcome that is certain can be recorded, so failure must be
// NotApplied or Failed; leave the operation pending until that is known.
func (j *Journal) Finish(ctx context.Context, operation string, reply remote.Reply, failure *remote.Error) error {
	state := replied
	var answer any = reply
	if failure != nil {
		if failure.Outcome != remote.NotApplied && failure.Outcome != remote.Failed {
			return fmt.Errorf("%w: an operation cannot finish as %q", ErrInvalid, failure.Outcome)
		}
		state, answer = failed, failure
	} else if reply.Pending {
		return fmt.Errorf("%w: an operation cannot finish as pending", ErrInvalid)
	}
	raw, err := json.Marshal(answer)
	if err != nil {
		return fmt.Errorf("%w: operation answer: %v", ErrInvalid, err)
	}
	// Finishing uses the reserve: the command has been performed, and its
	// outcome matters most when the disk is nearly full.
	return j.write(ctx, "finish operation", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE operations SET state = ?, answer = ? WHERE id = ? AND state = ?`,
			state, string(raw), operation, pending)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return fmt.Errorf("pending operation %s: %w", operation, ErrNotFound)
		}
		return nil
	})
}

// Operation returns what an operation's caller is to be told, as Begin does, or
// ErrNotFound for one that never arrived.
func (j *Journal) Operation(ctx context.Context, operation string) (remote.Reply, error) {
	var state, answer string
	err := j.db.QueryRowContext(ctx, `SELECT state, answer FROM operations WHERE id = ?`, operation).Scan(&state, &answer)
	if errors.Is(err, sql.ErrNoRows) {
		return remote.Reply{}, fmt.Errorf("operation %s: %w", operation, ErrNotFound)
	}
	if err != nil {
		return remote.Reply{}, storage("read operation", err)
	}
	return outcome(state, answer)
}

// Withdraw is Operation, except that an operation that never arrived is recorded
// as remote.CodeWithdrawn, so that a call of that ID that is still on its way is
// not performed.
func (j *Journal) Withdraw(ctx context.Context, operation string) (remote.Reply, error) {
	if remote.ValidID(operation) != nil {
		return remote.Reply{}, fmt.Errorf("%w: operation ID", ErrInvalid)
	}
	raw, err := json.Marshal(remote.Errorf(remote.CodeWithdrawn, remote.Failed, "the operation was withdrawn before it arrived"))
	if err != nil {
		return remote.Reply{}, err
	}
	// No request is identified by the empty text, so Begin refuses them all.
	err = j.write(ctx, "withdraw operation", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO operations (id, request, state, answer) VALUES (?, '', ?, ?)
			ON CONFLICT DO NOTHING`, operation, failed, string(raw))
		return err
	})
	if err != nil {
		return remote.Reply{}, err
	}
	return j.Operation(ctx, operation)
}

// Answer returns what the caller of call is to be told of its operation, as Begin
// does, without beginning it: ErrNotFound if it never arrived, and ErrReused if
// its ID was used for another request.
func (j *Journal) Answer(ctx context.Context, call remote.Call) (remote.Reply, error) {
	var was, state, answer string
	err := j.db.QueryRowContext(ctx, `SELECT request, state, answer FROM operations WHERE id = ?`, call.Operation).Scan(&was, &state, &answer)
	if errors.Is(err, sql.ErrNoRows) {
		return remote.Reply{}, fmt.Errorf("operation %s: %w", call.Operation, ErrNotFound)
	}
	if err != nil {
		return remote.Reply{}, storage("read operation", err)
	}
	// A request that cannot be identified is not the one recorded.
	if req, err := request(call); err != nil || req != was {
		return remote.Reply{}, ErrReused
	}
	return outcome(state, answer)
}

// Pending returns the operations begun and not finished, oldest first, which a
// relay that has just started must settle. Their Args are not kept.
func (j *Journal) Pending(ctx context.Context) ([]remote.Call, error) {
	rows, err := j.db.QueryContext(ctx, `SELECT o.id, t.op, t.run, t.generation FROM operations o
		JOIN operation_targets t ON t.id = o.id WHERE o.state = ? ORDER BY o.rowid`, pending)
	if err != nil {
		return nil, storage("read operations", err)
	}
	defer rows.Close()
	var calls []remote.Call
	for rows.Next() {
		var call remote.Call
		var ref remote.RunRef
		if err := rows.Scan(&call.Operation, &call.Op, &ref.Run, &ref.Generation); err != nil {
			return nil, storage("read operations", err)
		}
		if ref.Run != "" {
			call.Run = &ref
		}
		calls = append(calls, call)
	}
	if err := rows.Err(); err != nil {
		return nil, storage("read operations", err)
	}
	return calls, nil
}

func outcome(state, answer string) (remote.Reply, error) {
	switch state {
	case pending:
		return remote.Reply{Pending: true}, nil
	case replied:
		var r remote.Reply
		if err := json.Unmarshal([]byte(answer), &r); err != nil {
			return remote.Reply{}, storage("read operation", err)
		}
		return r, nil
	case failed:
		e := new(remote.Error)
		if err := json.Unmarshal([]byte(answer), e); err != nil {
			return remote.Reply{}, storage("read operation", err)
		}
		return remote.Reply{}, e
	}
	return remote.Reply{}, storage("read operation", fmt.Errorf("unknown state %q", state))
}
