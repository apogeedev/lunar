package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// What a run can do with the board while no controller is connected: read its own
// card and what "bdd prime" said, from a copy that is marked as one, and add notes
// to that card. Everything else is refused, as nothing else can be put off or
// answered without the board.
//
// A note has an operation ID from the start. If its answer does not come, or it
// could not be sent, it is queued under that ID and sent again until it is certain
// what became of it: the controller adds it once. A run's notes are sent one at a
// time, in the order they were written, and none passes one that waits.
//
// The copy and the queue are in the journal, by run. The journal is that of one
// profile's relay on one machine, private to the user.

const (
	// syncEvery is how often waiting notes are tried again, and copyAge how old
	// the copy of a live run may get while a controller is connected.
	syncEvery = 2 * time.Second
	copyAge   = time.Minute
	// contextTimeout bounds the reading of a copy for a launch, which goes on
	// without one, and syncTimeout one step of the background work.
	contextTimeout = 5 * time.Second
	syncTimeout    = 75 * time.Second
	// readTimeout is how long a connected controller has to answer what the copy
	// can answer as well.
	readTimeout = 20 * time.Second
)

// offlineWait is how long a command that can do without a controller waits for one.
// It is a variable for tests.
var offlineWait = 2 * time.Second

// ownCommand is a bdd command that may be served without a controller.
type ownCommand struct {
	verb  string // show, prime or note
	card  string
	json  bool
	stdin bool
	body  string
}

// parseOwn reads the plain forms of those commands. It says no to anything it is
// not sure to understand as bdd does.
func parseOwn(args []string) (c ownCommand, ok bool) {
	var words []string
	silent := false
	for _, arg := range args {
		switch {
		case arg == "--json":
			c.json = true
		case arg == "--silent":
			silent = true
		case arg == "--stdin" || arg == "--stdin=true":
			c.stdin = true
		case arg == "--stdin=false":
			c.stdin = false
		case len(arg) > 1 && arg[0] == '-':
			return c, false
		default:
			words = append(words, arg)
		}
	}
	if len(words) == 0 {
		return c, false
	}
	c.verb = words[0]
	switch {
	case c.verb == "prime" && len(words) == 1, c.verb == "show" && len(words) == 2:
		// Those have no --stdin, however it is spelled.
		ok = !silent && !slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--stdin") })
	case c.verb == "note" && len(words) == 2:
		ok = c.stdin
	case c.verb == "note" && len(words) == 3:
		ok, c.body = !c.stdin, words[2]
	}
	if ok && len(words) > 1 {
		c.card = words[1]
	}
	return c, ok
}

// copied is what is kept of the board for a run.
type copied struct {
	remote.BoardContext
	at time.Time
}

func (b *boardServer) copyOf(ctx context.Context, run remote.RunRef) (c copied, ok bool) {
	j, err := b.s.Journal()
	if err != nil {
		return c, false
	}
	data, at, err := j.Copy(ctx, run)
	if err != nil || json.Unmarshal(data, &c.BoardContext) != nil {
		return c, false
	}
	c.at = at
	return c, c.Card != ""
}

// serve answers a command of a run.
func (b *boardServer) serve(ctx context.Context, run remote.RunRef, args remote.BoardArgs) boardAnswer {
	cmd, own := parseOwn(args.Args)
	c, kept := b.copyOf(ctx, run)
	own = own && kept && (cmd.verb == "prime" || cmd.card == c.Card)
	if own && cmd.verb == "note" {
		return b.note(ctx, run, cmd, c, args.Stdin)
	}
	if own {
		// What the run wrote before comes first if it can. If not, the answer says
		// that it is pending.
		turn, cancel := context.WithTimeout(ctx, boardWait)
		if release, err := b.noteTurn(turn, run); err == nil {
			b.deliver(turn, run, boardWait)
			release()
		}
		cancel()
		if a, lost := b.call(ctx, run, args, offlineWait, readTimeout, false); !lost {
			return a
		}
		return b.fromCopy(ctx, run, cmd, c)
	}
	a := b.afterNotes(ctx, run, args)
	switch {
	case a.Result != nil && a.Result.Exit == 0:
		b.outdated(run)
	case kept && !c.Removed && a.Error != "" && b.s.controllerWith(remote.CapabilityBoard) == nil:
		a.Error += fmt.Sprintf(". Without Lunar only \"bdd prime\", \"bdd show %[1]s\" and \"bdd note %[1]s\" work", c.Card)
	}
	return a
}

// afterNotes has the controller run a command that may write to the board, once
// none of the run's notes waits. The run has its note turn meanwhile. The command is
// refused if a note cannot be settled: any command can write a note, in more forms
// than parseOwn knows, and it would come before the one that waits.
func (b *boardServer) afterNotes(ctx context.Context, run remote.RunRef, args remote.BoardArgs) boardAnswer {
	// Without the turn, as notes can be queued while there is no controller.
	if !b.awaitController(ctx, boardWait) {
		return boardAnswer{Error: errOffline.Error() + nothingDone + ". Try again later"}
	}
	turn, cancel := context.WithTimeout(ctx, boardCallTimeout)
	defer cancel()
	release, err := b.noteTurn(turn, run)
	if err != nil {
		return boardAnswer{Error: "other commands of this session are still under way" + nothingDone}
	}
	defer release()
	left, err := b.deliver(turn, run, boardCallTimeout)
	switch {
	case err != nil:
		return boardAnswer{Error: "the relay cannot read its record of notes" + nothingDone}
	case left > 0:
		return boardAnswer{Error: "notes that this session wrote before are not on the board yet, and no command may pass them" + nothingDone + ". Try again later"}
	}
	a, _ := b.call(ctx, run, args, boardWait, boardCallTimeout, true)
	return a
}

// awaitController waits a while for a controller that serves the board.
func (b *boardServer) awaitController(ctx context.Context, wait time.Duration) bool {
	for deadline := time.Now().Add(wait); b.s.controllerWith(remote.CapabilityBoard) == nil; {
		if !time.Now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return true
}

// fromCopy answers show or prime without a controller. The answer says that it is
// old: on stderr, and within JSON as one more field.
func (b *boardServer) fromCopy(ctx context.Context, run remote.RunRef, cmd ownCommand, c copied) boardAnswer {
	if c.Removed && cmd.verb == "show" {
		return boardAnswer{Error: "Lunar is not connected now, and when it last was, card " + c.Card + " had been removed from the board"}
	}
	want := []string{cmd.verb}
	if cmd.verb == "show" {
		want = append(want, c.Card)
	}
	if cmd.json {
		want = append(want, "--json")
	}
	i := slices.IndexFunc(c.Outputs, func(o remote.BoardOutput) bool { return slices.Equal(o.Args, want) })
	if i < 0 {
		return boardAnswer{Error: "Lunar is not connected to this machine now, and there is no copy of this here" + nothingDone + ". Try again later"}
	}
	var waiting []remote.BoardNote
	var operations []string
	if cmd.verb == "show" {
		if j, err := b.s.Journal(); err == nil {
			notes, err := j.Notes(ctx, run, false)
			if err != nil {
				b.s.opts.Logf("read the notes of run %s: %v", run.Run, err)
			}
			left := remote.MaxBoardOutput - len(c.Outputs[i].Stdout) - 4096
			for _, n := range notes {
				var in remote.BoardNote
				// Twice, for what JSON adds to most text.
				if left -= 2*len(n.Data) + 256; left < 0 || json.Unmarshal(n.Data, &in) != nil || in.Queued == nil {
					break
				}
				waiting, operations = append(waiting, in), append(operations, n.Operation)
			}
		}
	}
	result := remote.BoardResult{Stdout: c.Outputs[i].Stdout,
		Stderr: fmt.Appendf(nil, "bdd: Lunar is not connected now. This is a copy from %s and may be out of date\n", c.at.Format(time.RFC3339))}
	if cmd.json {
		result.Stdout = markJSON(result.Stdout, c.at, waiting, operations)
	} else if len(waiting) > 0 {
		var out bytes.Buffer
		out.Write(result.Stdout)
		out.WriteString("pending notes, not on the board yet:\n")
		for _, n := range waiting {
			fmt.Fprintf(&out, "  [pending] %s\n      %s\n", n.Queued.Format(time.RFC3339), strings.ReplaceAll(strings.TrimRight(string(n.Body), "\n"), "\n", "\n      "))
		}
		result.Stdout = out.Bytes()
	}
	return boardAnswer{Result: &result}
}

// markJSON adds the field "lunar" to an object, and leaves its other bytes alone.
func markJSON(object []byte, at time.Time, notes []remote.BoardNote, operations []string) []byte {
	type pending struct {
		Operation string    `json:"operation"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
	}
	mark := struct {
		Stale   bool      `json:"stale"`
		AsOf    time.Time `json:"as_of"`
		Pending []pending `json:"pending_notes,omitempty"`
	}{Stale: true, AsOf: at}
	for i, n := range notes {
		mark.Pending = append(mark.Pending, pending{operations[i], string(n.Body), *n.Queued})
	}
	raw, err := json.Marshal(mark)
	text := bytes.TrimRight(object, " \t\r\n")
	if err != nil || len(text) < 3 || text[0] != '{' || text[len(text)-1] != '}' {
		return object
	}
	return slices.Concat(text[:len(text)-1], []byte(`,"lunar":`), raw, []byte("}\n"))
}

// noteTurn waits until no note of the run is on its way, and no command that could
// write one.
func (b *boardServer) noteTurn(ctx context.Context, run remote.RunRef) (release func(), err error) {
	turn := b.channel(b.noting, run.Run, 1)
	select {
	case turn <- struct{}{}:
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// note adds a note to the run's card, or queues it.
func (b *boardServer) note(ctx context.Context, run remote.RunRef, cmd ownCommand, c copied, stdin []byte) boardAnswer {
	body := []byte(cmd.body)
	if cmd.stdin {
		if stdin == nil {
			return boardAnswer{Input: true}
		}
		body = stdin
	}
	release, err := b.noteTurn(ctx, run)
	if err != nil {
		return boardAnswer{Error: "the relay is stopping" + nothingDone}
	}
	defer release()
	in, operation, now := remote.BoardNote{Card: c.Card, Body: body, JSON: cmd.json}, "note-"+rand.Text(), time.Now().UTC()
	sent, kept := false, false
	defer func() {
		if sent && !kept {
			b.s.unconfirmedBoardWrite()
		}
	}()
	if left, err := b.deliver(ctx, run, boardWait); err != nil {
		return boardAnswer{Error: "the relay cannot read its record of notes" + nothingDone}
	} else if left == 0 {
		if b.s.controllerWith(remote.CapabilityBoardSync) == nil && b.s.controllerWith(remote.CapabilityBoard) != nil {
			// A Lunar from before notes could be sent again.
			args := remote.BoardArgs{Args: []string{"note", c.Card, "--stdin"}, Stdin: append([]byte{}, body...)}
			if cmd.json {
				args.Args = append(args.Args, "--json")
			}
			a, _ := b.call(ctx, run, args, 0, boardCallTimeout, true)
			return a
		}
		raw, err := json.Marshal(in)
		if err != nil {
			return boardAnswer{Error: err.Error() + nothingDone}
		}
		reply, err := b.ask(ctx, remote.CapabilityBoardSync,
			remote.Call{Op: remote.OpBoardNote, Operation: operation, Run: &run, Args: raw}, offlineWait, boardCallTimeout)
		if err == nil {
			if result := readBoardResult(reply); result != nil {
				b.outdated(run)
				return boardAnswer{Result: result}
			}
		}
		if why := b.refusal(run, err); why != "" {
			return boardAnswer{Error: clip(why) + nothingDone}
		}
		var outcome *remote.Error
		sent = err == nil || errors.Is(err, remote.ErrOutcomeUnknown) ||
			errors.As(err, &outcome) && outcome.Outcome != remote.NotApplied
	}
	end := nothingDone
	if sent {
		end = outcomeUnknown
	}
	switch {
	case ctx.Err() != nil:
		// Nobody waits for the answer, and so nobody would know of the note.
		return boardAnswer{Error: "the command was interrupted" + end}
	case c.Removed && !sent:
		return boardAnswer{Error: "Lunar is not connected now, and when it last was, card " + c.Card + " had been removed from the board" + end}
	case len(body) == 0 || !utf8.Valid(body):
		return boardAnswer{Result: &remote.BoardResult{Exit: bddUsage, Stderr: []byte("bdd: note: a note needs text, in valid UTF-8\n")}}
	}
	in.Queued = &now
	raw, err := json.Marshal(in)
	if err == nil {
		var j *journal.Journal
		if j, err = b.s.Journal(); err == nil {
			err = j.QueueNote(ctx, run, journal.Note{Operation: operation, Data: raw})
		}
	}
	if err != nil {
		b.s.opts.Logf("queue a note of run %s: %v", run.Run, err)
		why := "the disk here is full or failing"
		if errors.Is(err, journal.ErrFull) {
			why = "too many notes are waiting"
		}
		return boardAnswer{Error: "Lunar did not answer, and the note cannot be kept here: " + why + end}
	}
	kept = true
	b.syncNow()
	result := remote.BoardResult{Stdout: []byte(c.Card + "\n"),
		Stderr: fmt.Appendf(nil, "bdd: Lunar is not connected now. The note is pending: it is kept here and added to card %s once Lunar is back. Do not write it again\n", c.Card)}
	if cmd.json {
		result.Stdout, _ = json.Marshal(map[string]any{"id": nil, "card_id": c.Card, "body": string(body), "created_at": now,
			"pending": true, "operation": operation})
		result.Stdout = append(result.Stdout, '\n')
	}
	return boardAnswer{Result: &result}
}

// refusal says why a note that was answered with err will never be added, or
// nothing if it may be.
func (b *boardServer) refusal(run remote.RunRef, err error) string {
	var e *remote.Error
	switch {
	case errors.Is(err, remote.ErrFrameTooLarge):
		return "the note is too large for the connection"
	case !errors.As(err, &e):
		return ""
	case e.Code == remote.CodeNotAuthorized:
		b.revoked(run)
	case e.Code != remote.CodeNotFound && e.Code != remote.CodeInvalidArgs && e.Code != remote.CodeOperationReused:
		return ""
	}
	if e.Message == "" {
		return e.Code
	}
	return e.Message
}

// deliver sends the run's notes that wait, in order, and returns how many still do.
// The caller has the run's note turn.
func (b *boardServer) deliver(ctx context.Context, run remote.RunRef, within time.Duration) (left int, err error) {
	j, err := b.s.Journal()
	if err != nil {
		return 0, err
	}
	notes, err := j.Notes(ctx, run, false)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	for i, n := range notes {
		reply, err := b.ask(ctx, remote.CapabilityBoardSync,
			remote.Call{Op: remote.OpBoardNote, Operation: n.Operation, Run: &run, Args: n.Data}, 0, within)
		why := ""
		if err != nil {
			if why = b.refusal(run, err); why == "" {
				return len(notes) - i, nil
			}
		} else if readBoardResult(reply) == nil {
			return len(notes) - i, nil
		}
		// Recorded although ctx may have ended. If it fails, the note is sent again
		// and gets the same answer.
		settled := context.WithoutCancel(ctx)
		if why == "" {
			err = j.DropNotes(settled, n.Operation)
			b.outdated(run)
		} else {
			b.s.opts.Logf("a note of run %s was not added: %s", run.Run, why)
			err = j.RefuseNote(settled, n.Operation, clip(why))
		}
		if err != nil {
			return len(notes) - i, err
		}
	}
	return 0, nil
}

// notice is what a run is told beside any answer: which of its notes were refused,
// and how many wait. told are the refused ones.
func (b *boardServer) notice(ctx context.Context, run remote.RunRef) (text string, told []string) {
	j, err := b.s.Journal()
	if err != nil {
		return "", nil
	}
	refused, err := j.Notes(ctx, run, true)
	if err != nil {
		return "", nil
	}
	var out strings.Builder
	for _, n := range refused {
		var in remote.BoardNote
		when := ""
		if json.Unmarshal(n.Data, &in) == nil && in.Queued != nil {
			when = " written at " + in.Queued.Format(time.RFC3339)
		}
		start := string(in.Body)
		if len(start) > 200 {
			start = strings.ToValidUTF8(start[:200], "") + "…"
		}
		fmt.Fprintf(&out, "bdd: a pending note%s was not added to card %s: %s. It was %q\n", when, in.Card, n.Refused, start)
		told = append(told, n.Operation)
	}
	if waiting, err := j.Notes(ctx, run, false); err == nil && len(waiting) > 0 {
		fmt.Fprintf(&out, "bdd: %d of this session's notes pending, not on the board yet\n", len(waiting))
	}
	return out.String(), told
}

func (b *boardServer) forget(notes []string) {
	if j, err := b.s.Journal(); err == nil && len(notes) > 0 {
		if err := j.DropNotes(context.Background(), notes...); err != nil {
			b.s.opts.Logf("drop refused notes: %v", err)
		}
	}
}

// revoked drops the copy of a run that a controller refuses.
func (b *boardServer) revoked(run remote.RunRef) {
	if j, err := b.s.Journal(); err != nil {
		b.s.opts.Logf("drop the card of run %s: %v", run.Run, err)
	} else if err := j.DropCopy(context.Background(), run); err != nil {
		b.s.opts.Logf("drop the card of run %s: %v", run.Run, err)
	}
}

// outdated asks for a new copy of a run's card.
func (b *boardServer) outdated(run remote.RunRef) {
	b.mu.Lock()
	b.stale[run.Run] = true
	b.mu.Unlock()
	b.syncNow()
}

func (b *boardServer) syncNow() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// read asks for what may be kept for a run, for a launch.
func (b *boardServer) read(ctx context.Context, run remote.RunRef) []byte {
	data, err := b.fetch(ctx, run, contextTimeout)
	if err != nil && !errors.Is(err, errOffline) {
		b.s.opts.Logf("read the card of run %s: %v", run.Run, err)
	}
	return data
}

func (b *boardServer) fetch(ctx context.Context, run remote.RunRef, timeout time.Duration) ([]byte, error) {
	reply, err := b.ask(ctx, remote.CapabilityBoardSync, remote.Call{Op: remote.OpBoardContext, Run: &run}, 0, timeout)
	if err != nil {
		return nil, err
	}
	var c remote.BoardContext
	if json.Unmarshal(reply.Result, &c) != nil || c.Card == "" {
		return nil, errors.New("Lunar gave no readable answer")
	}
	return reply.Result, nil
}

// sync delivers notes and renews copies while the supervisor runs.
func (b *boardServer) sync() {
	type reading struct {
		from *remote.Conn
		at   time.Time
	}
	last := map[string]reading{}
	failed := ""
	tick := time.NewTicker(syncEvery)
	defer tick.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-tick.C:
		case <-b.wake:
		}
		if !b.s.admitLiveWork() {
			continue
		}
		func() {
			defer b.s.leaveLiveWork()
			live, err := b.sweep()
			if err != nil && b.ctx.Err() == nil && err.Error() != failed {
				b.s.opts.Logf("deliver notes: %v", err) // a lasting failure once
			}
			failed = ""
			if err != nil {
				failed = err.Error()
			}
			for id := range last {
				if !live[id] {
					delete(last, id)
				}
			}
			conn := b.s.controllerWith(remote.CapabilityBoardSync)
			if conn == nil {
				return
			}
			for id := range live {
				if b.ctx.Err() != nil {
					return
				}
				b.mu.Lock()
				stale := b.stale[id]
				b.mu.Unlock()
				r := last[id]
				since := time.Since(r.at)
				if r.from == conn && since < copyAge && !(stale && since >= syncEvery) {
					continue
				}
				b.mu.Lock()
				delete(b.stale, id)
				b.mu.Unlock()
				last[id] = reading{conn, time.Now()}
				b.renew(refOf(id))
			}
		}()
	}
}

// sweep delivers what waits, also of runs that have ended, whose notes the
// controller then refuses or not. It drops all else that is kept for those, and
// returns the live runs.
func (b *boardServer) sweep() (live map[string]bool, err error) {
	a := b.s.agents
	if err := a.ready(); err != nil {
		return nil, err
	}
	j, err := b.s.Journal()
	if err != nil {
		return nil, err
	}
	kept, err := j.BoardRuns(b.ctx)
	if err != nil {
		return nil, err
	}
	live = map[string]bool{}
	a.mu.Lock()
	for id := range a.unsealed {
		live[id] = true
	}
	a.mu.Unlock()
	for id := range live {
		if run, err := a.runs.Run(b.ctx, id); err != nil || !run.Live() {
			delete(live, id)
		}
	}
	var errs []error
	for _, ref := range kept {
		if b.s.controllerWith(remote.CapabilityBoardSync) != nil {
			turn := b.channel(b.noting, ref.Run, 1)
			select {
			case turn <- struct{}{}:
				_, err := b.deliver(b.ctx, ref, syncTimeout)
				<-turn
				errs = append(errs, err)
			default: // whoever has the turn delivers, and other runs do not wait
			}
		}
		run, err := a.runs.Run(b.ctx, ref.Run)
		if err != nil && !errors.Is(err, runs.ErrNotFound) || err == nil && run.Live() {
			continue
		}
		b.revoked(ref)
		if refused, err := j.Notes(b.ctx, ref, true); err == nil {
			for _, n := range refused {
				b.forget([]string{n.Operation})
			}
		}
	}
	return live, errors.Join(errs...)
}

// renew reads the copy of a run again. What it has stays if that fails, unless the
// run may not have it any more.
func (b *boardServer) renew(run remote.RunRef) {
	data, err := b.fetch(b.ctx, run, syncTimeout)
	var refused *remote.Error
	switch {
	case errors.As(err, &refused) && refused.Code == remote.CodeNotAuthorized:
		b.revoked(run)
		return
	case err != nil:
		return
	}
	j, err := b.s.Journal()
	if err == nil {
		err = j.KeepCopy(b.ctx, run, data, time.Now())
	}
	if err != nil && b.ctx.Err() == nil {
		b.s.opts.Logf("keep the card of run %s: %v", run.Run, err)
	}
}
