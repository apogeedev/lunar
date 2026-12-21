package boardhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/apogeedev/bdd"
	"github.com/apogeedev/bdd/cli"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// maxNoticeNote is how much of a note that was not added its notice quotes.
const maxNoticeNote = 256 << 10

// context serves remote.OpBoardContext: the run's own card and what "bdd prime"
// says, which lists no card.
func (h *Host) context(ctx context.Context, from runs.Source, call remote.Call) (remote.Reply, error) {
	if call.Run == nil {
		return remote.Reply{}, refuse(remote.CodeInvalidArgs, "a run is needed")
	}
	ctx, leave, err := h.enter(ctx, from)
	if err != nil {
		return remote.Reply{}, err
	}
	defer leave()
	run, err := h.authorize(ctx, from, *call.Run)
	if err != nil {
		return remote.Reply{}, err
	}
	out, left := remote.BoardContext{Card: run.CardID}, remote.MaxBoardContext
	for _, args := range [][]string{{"show", run.CardID}, {"show", run.CardID, "--json"}, {"prime"}, {"prime", "--json"}} {
		r, err := h.run(ctx, run, remote.BoardArgs{Args: args, Stdin: []byte{}})
		show := args[0] == "show"
		switch {
		case err != nil || ctx.Err() != nil:
			return remote.Reply{}, refuse(remote.CodeBusy, "the board could not be read")
		case show && r.Exit == cli.ExitNotFound:
			return replyOf(remote.BoardContext{Card: run.CardID, Removed: true})
		case show && r.Exit != cli.ExitSuccess:
			// The relay then keeps what it has.
			return remote.Reply{}, refuse(remote.CodeFailed, "the card could not be read")
		case r.Exit != cli.ExitSuccess || len(r.Stdout) > left:
			continue
		}
		left -= len(r.Stdout)
		out.Outputs = append(out.Outputs, remote.BoardOutput{Args: args, Stdout: r.Stdout})
	}
	return replyOf(out)
}

// note serves remote.OpBoardNote. h.turn is held throughout, so that no other
// command of a run comes between what is read of the board and what is written.
func (h *Host) note(ctx context.Context, from runs.Source, call remote.Call) (remote.Reply, error) {
	var in remote.BoardNote
	switch {
	case call.Run == nil || remote.ValidID(call.Operation) != nil:
		return remote.Reply{}, refuse(remote.CodeInvalidArgs, "a run and an operation are needed")
	case json.Unmarshal(call.Args, &in) != nil:
		return remote.Reply{}, refuse(remote.CodeInvalidArgs, "the note cannot be read")
	}
	if err := in.Validate(); err != nil {
		return remote.Reply{}, refuse(remote.CodeInvalidArgs, "%v", err)
	}
	ctx, leave, err := h.enter(ctx, from)
	if err != nil {
		return remote.Reply{}, err
	}
	defer leave()
	// Not refused in the transcript: that of another relay's run is not to be
	// written to.
	run, err := h.find(ctx, from, *call.Run)
	if err != nil {
		return remote.Reply{}, err
	}
	n := delivery{h: h, run: run, in: in, rec: runs.RemoteNote{Operation: call.Operation, Digest: digest(in.Card, in.Body)}}

	// What is known of the note is said also to a run that may write no more.
	if err := h.settle(ctx, run); err != nil {
		return remote.Reply{}, errNotes
	}
	was, err := h.cfg.Notes.RemoteNote(ctx, run.ID, call.Operation)
	switch {
	case errors.Is(err, runs.ErrNotFound):
	case err != nil:
		return remote.Reply{}, errNotes
	case was.Digest != n.rec.Digest:
		return remote.Reply{}, remote.Errorf(remote.CodeOperationReused, remote.Unknown, "this operation was another note")
	case was.State == runs.NoteAdded:
		return replyOf(remote.BoardResult{})
	default:
		return remote.Reply{}, refuse(was.Code, "%s", was.Reason)
	}

	if err := h.allow(ctx, from, run); err != nil {
		return remote.Reply{}, n.refuse(ctx, err)
	}
	if in.Card != run.CardID {
		return remote.Reply{}, n.refuse(ctx, refuse(remote.CodeInvalidArgs, "it is not this session's card"))
	}
	notes, err := h.notes(ctx, run)
	if errors.Is(err, bdd.ErrNotFound) && in.Queued != nil {
		return remote.Reply{}, n.refuse(ctx, refuse(remote.CodeNotFound, "the card was removed from the board"))
	} else if err != nil && !errors.Is(err, bdd.ErrNotFound) {
		return remote.Reply{}, errNotes
	}
	for _, note := range notes {
		n.rec.After = max(n.rec.After, note.ID)
	}
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return remote.Reply{}, errClosing
	}
	if err := h.cfg.Notes.BeginRemoteNote(ctx, run.ID, n.rec); err != nil {
		return remote.Reply{}, errNotes
	}
	args := []string{"note", run.CardID, "--stdin"}
	if in.JSON {
		args = append(args, "--json")
	}
	body := in.Body
	if body == nil {
		body = []byte{}
	}
	result, err := h.run(ctx, run, remote.BoardArgs{Args: args, Stdin: body})
	if err != nil {
		return remote.Reply{}, err // to be sent again, and found out then
	}
	// Recorded also when the command was just cancelled.
	after := context.WithoutCancel(ctx)
	err = h.settle(after, run)
	if result.Exit == cli.ExitSuccess {
		// Without its record the note is found before the run's next command.
		return replyOf(result)
	}
	if err == nil {
		was, err = h.cfg.Notes.RemoteNote(after, run.ID, call.Operation)
	}
	switch {
	case err != nil && !errors.Is(err, runs.ErrNotFound):
		return remote.Reply{}, remote.Errorf(remote.CodeStorage, remote.Unknown, "Lunar cannot read the board")
	case err == nil && was.State == runs.NoteAdded:
		return replyOf(remote.BoardResult{})
	case in.Queued == nil:
		return replyOf(result)
	case result.Exit == cli.ExitOther:
		return remote.Reply{}, errBusy
	}
	return remote.Reply{}, n.refuse(after, refuse(remote.CodeInvalidArgs, "%s", clip(strings.TrimSpace(string(result.Stderr)), 500)))
}

var errNotes = refuse(remote.CodeStorage, "Lunar cannot read the board or its record of notes")

func digest(card string, body []byte) string {
	h := sha256.New()
	h.Write([]byte(card + "\x00"))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

func clip(s string, most int) string {
	if len(s) > most {
		s = strings.ToValidUTF8(s[:most], "") + "…"
	}
	return s
}

// delivery is a note on its way to the board.
type delivery struct {
	h   *Host
	run runs.Run
	in  remote.BoardNote
	rec runs.RemoteNote
}

// notes are those of the run's card, or bdd.ErrNotFound.
func (h *Host) notes(ctx context.Context, run runs.Run) ([]bdd.Note, error) {
	db, err := bdd.Open(ctx, bdd.OpenOptions{Path: filepath.Join(h.cfg.Workspace, ".bdd", "bdd.sqlite"), ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if _, err := db.GetCard(ctx, run.CardID); err != nil {
		return nil, err
	}
	return db.Notes(ctx, run.CardID)
}

// settle finds out whether a note that was begun, and whose outcome was not
// recorded, reached the board. It comes before anything else is written for the run,
// whichever command it is, in the same turn and under the same lock as that. So
// since the note was begun the run can have added no other: one of the run's with
// its text, after those the card had then, is that very note, and if there is none
// it was not added.
func (h *Host) settle(ctx context.Context, run runs.Run) error {
	begun, err := h.cfg.Notes.BegunRemoteNotes(ctx, run.ID)
	if err != nil || len(begun) == 0 {
		return err
	}
	notes, err := h.notes(ctx, run)
	if err != nil && !errors.Is(err, bdd.ErrNotFound) {
		return err
	}
	taken, err := h.cfg.Notes.AddedRemoteNotes(ctx, run.ID)
	if err != nil {
		return err
	}
	for _, b := range begun {
		i := slices.IndexFunc(notes, func(n bdd.Note) bool {
			return n.ID > b.After && !taken[n.ID] && n.Author == Actor(run) && digest(run.CardID, []byte(n.Body)) == b.Digest
		})
		if i < 0 {
			err = h.cfg.Notes.ForgetRemoteNote(ctx, run.ID, b.Operation)
		} else {
			taken[notes[i].ID] = true
			err = h.cfg.Notes.AddedRemoteNote(ctx, run.ID, b.Operation, notes[i].ID)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// refuse returns err. If that is for good and nobody waits for the answer, it first
// records it and tells the user, with the note, in the run's transcript.
func (n *delivery) refuse(ctx context.Context, err error) error {
	var e *remote.Error
	if n.in.Queued == nil || !errors.As(err, &e) ||
		e.Code != remote.CodeNotAuthorized && e.Code != remote.CodeNotFound && e.Code != remote.CodeInvalidArgs {
		return err
	}
	n.rec.Code, n.rec.Reason = e.Code, e.Message
	text := "A note that the agent wrote at " + n.in.Queued.UTC().Format(time.RFC3339) + ", while Lunar was not connected, was not added to card " +
		n.run.CardID + ": " + e.Message + ". The note:\n\n" + clip(strings.ToValidUTF8(string(n.in.Body), "\uFFFD"), maxNoticeNote)
	if n.h.cfg.Notes.RefuseRemoteNote(ctx, n.run.ID, n.rec, text) != nil {
		return errNotes
	}
	return err
}
