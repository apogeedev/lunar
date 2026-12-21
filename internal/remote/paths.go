package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Caller is the part of a Conn that path requests need.
type Caller interface {
	Call(ctx context.Context, call Call) (Reply, error)
}

// Inspect asks the relay for the verdict on one directory over an existing
// connection. It does not depend on suggestions: registration and every
// launch call it (or ValidateDir) themselves.
func Inspect(ctx context.Context, c Caller, a PathArgs) (PathInfo, error) {
	args, err := json.Marshal(a)
	if err != nil {
		return PathInfo{}, err
	}
	r, err := c.Call(ctx, Call{Op: OpPathInspect, Args: args})
	if err != nil {
		return PathInfo{}, err
	}
	var info PathInfo
	if err := json.Unmarshal(r.Result, &info); err != nil {
		return PathInfo{}, fmt.Errorf("path.inspect result: %w", err)
	}
	return info, nil
}

// PathError is a directory the relay refused; State is one of the Path*
// states other than PathOK.
type PathError struct {
	Args  PathArgs
	State string
}

func (e *PathError) Error() string {
	return fmt.Sprintf("remote directory %s%s: %s", e.Args.Base, "/"+e.Args.Rel, e.State)
}

// ValidateDir returns the canonical working directory of a, or a *PathError
// saying why it is not usable.
func ValidateDir(ctx context.Context, c Caller, a PathArgs) (string, error) {
	info, err := Inspect(ctx, c, a)
	if err != nil {
		return "", err
	}
	if info.State != PathOK || info.Canonical == "" {
		return "", &PathError{Args: a, State: info.State}
	}
	return info.Canonical, nil
}

// SuggestDeadline is the total time allowed from the user's input to a
// suggestion being shown, including debounce and transport.
const SuggestDeadline = 200 * time.Millisecond

var (
	// ErrSuperseded means a newer request or Cancel replaced this one.
	ErrSuperseded = errors.New("suggestion superseded")
	// ErrTooLate means the answer did not arrive strictly before the
	// deadline, so it must not be shown.
	ErrTooLate = errors.New("suggestion arrived after the deadline")
)

// Suggester asks an already connected relay for directory suggestions. At
// most one request is live: a new Suggest, or Cancel, cancels the previous.
// It never opens a connection of its own.
type Suggester struct {
	Caller Caller
	// Debounce delays the request after input; it counts against Deadline.
	Debounce time.Duration
	// Deadline is the total budget from the input time; zero means
	// SuggestDeadline. It can only shorten the budget: SuggestDeadline is a
	// hard upper bound.
	Deadline time.Duration
	// Limit bounds suggestions; zero leaves the relay's default.
	Limit int
	// Now is the clock; nil means time.Now. Tests inject latency through it.
	// With Now set the real-time context deadline is not applied, so the
	// injected clock alone decides lateness.
	Now func() time.Time
	// Wait waits d for the debounce; nil means a real timer. Tests use it to
	// advance an injected clock.
	Wait func(ctx context.Context, d time.Duration) error

	// decode replaces json.Unmarshal; tests use it to make decoding take time.
	decode func([]byte, any) error

	mu     sync.Mutex
	gen    uint64
	cancel context.CancelFunc
}

func (s *Suggester) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Cancel abandons the live request, if any.
func (s *Suggester) Cancel() {
	s.mu.Lock()
	s.gen++
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.mu.Unlock()
}

func (s *Suggester) current(gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen == gen
}

// Suggest returns suggestions for a typed at the time typed. It returns
// ErrSuperseded when replaced or cancelled, and ErrTooLate when the answer
// came at or after typed+Deadline; in neither case are names returned.
// A consumer must still compare the input it shows against the input the
// answer was for, and its age at display time: the result is only as fresh
// as this return.
func (s *Suggester) Suggest(ctx context.Context, typed time.Time, a PathArgs) (PathSuggestions, error) {
	deadline := s.Deadline
	if deadline <= 0 || deadline > SuggestDeadline {
		deadline = SuggestDeadline
	}
	limit := typed.Add(deadline)
	s.mu.Lock()
	s.gen++
	gen := s.gen
	if s.cancel != nil {
		s.cancel()
	}
	var cancel context.CancelFunc
	if s.Now == nil {
		ctx, cancel = context.WithDeadline(ctx, limit)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	s.cancel = cancel
	s.mu.Unlock()
	defer cancel()

	if s.Debounce > 0 {
		if err := s.wait(ctx, s.Debounce); err != nil {
			return PathSuggestions{}, s.fail(ctx, gen)
		}
	}
	if !s.current(gen) {
		return PathSuggestions{}, ErrSuperseded
	}
	if !s.now().Before(limit) {
		return PathSuggestions{}, ErrTooLate
	}
	a.Limit = s.Limit
	args, err := json.Marshal(a)
	if err != nil {
		return PathSuggestions{}, err
	}
	r, err := s.Caller.Call(ctx, Call{Op: OpPathComplete, Args: args})
	if !s.current(gen) {
		return PathSuggestions{}, ErrSuperseded
	}
	if err != nil {
		return PathSuggestions{}, s.fail(ctx, gen, err)
	}
	var out PathSuggestions
	decode := s.decode
	if decode == nil {
		decode = json.Unmarshal
	}
	if err := decode(r.Result, &out); err != nil {
		return PathSuggestions{}, fmt.Errorf("path.complete result: %w", err)
	}
	// Check identity, cancellation and age last, after decoding, immediately
	// before handing names over: a Caller may return a ready result after its
	// context ended, and decoding itself takes time.
	if !s.current(gen) {
		return PathSuggestions{}, ErrSuperseded
	}
	if ctx.Err() != nil {
		return PathSuggestions{}, s.fail(ctx, gen)
	}
	if !s.now().Before(limit) {
		return PathSuggestions{}, ErrTooLate
	}
	return out, nil
}

func (s *Suggester) wait(ctx context.Context, d time.Duration) error {
	if s.Wait != nil {
		return s.Wait(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// fail names why a request ended without an answer.
func (s *Suggester) fail(ctx context.Context, gen uint64, err ...error) error {
	switch {
	case !s.current(gen):
		return ErrSuperseded
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return ErrTooLate
	case len(err) > 0:
		return err[0]
	}
	return ctx.Err()
}
