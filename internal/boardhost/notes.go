package boardhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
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
func (h *Host) context(ctx context.Context, id remote.Identity, call remote.Call) (remote.Reply, error) {
	if call.Run == nil {
		return remote.Reply{}, refuse(remote.CodeInvalidArgs, "a run is needed")
	}
	ctx, leave, err := h.enter(ctx, id)
	if err != nil {
		return remote.Reply{}, err
	}
	defer leave()
	run, err := h.authorize(ctx, id, *call.Run)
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
func (h *Host) note(ctx context.Context, id remote.Identity, call remote.Call) (remote.Reply, error) {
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
	ctx, leave, err := h.enter(ctx, id)
	if err != nil {
		return remote.Reply{}, err
	}
	defer leave()
	// Not refused in the transcript: that of another relay's run is not to be
	// written to.
	run, err := h.find(ctx, id, *call.Run)
	if err != nil {
		return remote.Reply{}, err
	}
	n := delivery{h: h, run: run, in: in, rec: runs.RemoteNote{Operation: call.Operation, Digest: digest(in)}}

	was, err := h.cfg.Notes.RemoteNote(ctx, run.ID, call.Operation)
	switch {
	case errors.Is(err, runs.ErrNotFound):
	case err != nil:
		return remote.Reply{}, errNotes
	case was.Digest != n.rec.Digest:
		return remote.Reply{}, remote.Errorf(remote.CodeOperationReused, remote.Unknown, "this operation was another note")
	case was.State == runs.NoteAdded:
		return replyOf(remote.BoardResult{})
	case was.State == runs.NoteRefused:
		return remote.Reply{}, refuse(was.Code, "%s", was.Reason)
	default:
		// Begun, and its outcome lost. Also of a run that may write no more: this
		// is to say what happened.
		if added, err := n.settle(ctx, was.After); err != nil {
			return remote.Reply{}, errNotes
		} else if added {
			return replyOf(remote.BoardResult{})
		}
	}

	if err := h.allow(ctx, id, run); err != nil {
		return remote.Reply{}, n.refuse(ctx, err)
	}
	if in.Card != run.CardID {
		return remote.Reply{}, n.refuse(ctx, refuse(remote.CodeInvalidArgs, "it is not this session's card"))
	}
	notes, err := n.notes(ctx)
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
	added, err := n.settle(after, n.rec.After)
	switch {
	case result.Exit == cli.ExitSuccess:
		// Without its record the note is found again as above.
		return replyOf(result)
	case err != nil:
		return remote.Reply{}, remote.Errorf(remote.CodeStorage, remote.Unknown, "Lunar cannot read the board")
	case added:
		return replyOf(remote.BoardResult{})
	case in.Queued == nil:
		return replyOf(result)
	case result.Exit == cli.ExitOther:
		return remote.Reply{}, errBusy
	}
	return remote.Reply{}, n.refuse(after, refuse(remote.CodeInvalidArgs, "%s", clip(strings.TrimSpace(string(result.Stderr)), 500)))
}

var errNotes = refuse(remote.CodeStorage, "Lunar cannot read the board or its record of notes")

func digest(in remote.BoardNote) string {
	h := sha256.New()
	h.Write([]byte(in.Card + "\x00"))
	h.Write(in.Body)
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
func (n *delivery) notes(ctx context.Context) ([]bdd.Note, error) {
	db, err := bdd.Open(ctx, bdd.OpenOptions{Path: filepath.Join(n.h.cfg.Workspace, ".bdd", "bdd.sqlite"), ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if _, err := db.GetCard(ctx, n.run.CardID); err != nil {
		return nil, err
	}
	return db.Notes(ctx, n.run.CardID)
}

// settle looks for the note on the board, where it was begun after the card's note
// after, and records it if it is there. The run is the only author under its name.
// It may have written the same text more than once, so a note that is known to be
// of another operation is passed over.
func (n *delivery) settle(ctx context.Context, after int64) (bool, error) {
	notes, err := n.notes(ctx)
	if errors.Is(err, bdd.ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	taken, err := n.h.cfg.Notes.AddedRemoteNotes(ctx, n.run.ID)
	if err != nil {
		return false, err
	}
	for _, note := range notes {
		if note.ID > after && !taken[note.ID] && note.Author == Actor(n.run) && note.Body == string(n.in.Body) {
			return true, n.h.cfg.Notes.AddedRemoteNote(ctx, n.run.ID, n.rec.Operation, note.ID)
		}
	}
	return false, nil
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
