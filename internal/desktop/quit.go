package desktop

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	saveTimeout  = 5 * time.Second
	requestGrace = 2 * time.Second // as the command line gives its connections
	stopTimeout  = 15 * time.Second
)

// quit is what happens between asking the app to quit and the end of the
// process: save, which may fail and be repeated, then shutDown, which happens
// once and cannot be taken back.
type quit struct {
	saves  []func(context.Context) error
	cancel func() // ends what waits for the person, such as dialogs
	drain  func() // ends the requests
	stop   func() error
	report func(error) // of what went wrong in shutDown

	once sync.Once
	done chan struct{}
}

func newQuit() *quit {
	return &quit{cancel: func() {}, drain: func() {}, stop: func() error { return nil },
		report: func(error) {}, done: make(chan struct{})}
}

// save runs the save functions in order, all of them even if one fails. It
// returns after saveTimeout at the latest, also if one ignores its context.
func (q *quit) save() error {
	ctx, cancel := context.WithTimeout(context.Background(), saveTimeout)
	defer cancel()
	// Read by this goroutine only once the other is done with it.
	var errs []error
	saved := make(chan struct{})
	go func() {
		defer close(saved)
		for _, fn := range q.saves {
			errs = append(errs, fn(ctx))
		}
	}()
	select {
	case <-saved:
		return errors.Join(errs...)
	case <-ctx.Done():
	}
	// Those that do watch the context get to say what they were at.
	select {
	case <-saved:
		return errors.Join(errs...)
	case <-time.After(100 * time.Millisecond):
		return errors.New("Saving took too long.")
	}
}

// shutDown starts the shutdown, unless it has, and returns a channel that is
// closed at its end. Agents go on in tmux.
func (q *quit) shutDown() <-chan struct{} {
	q.once.Do(func() {
		go func() {
			defer close(q.done)
			// First, as requests may be waiting for a dialog. What it waits for
			// must not hold up the rest.
			go q.cancel()
			q.drain()
			stopped := make(chan error, 1)
			go func() { stopped <- q.stop() }()
			select {
			case err := <-stopped:
				if err != nil {
					q.report(fmt.Errorf("stop: %w", err))
				}
			case <-time.After(stopTimeout):
				// The end of the process releases the lock and the databases.
				q.report(errors.New("stop: took too long, exiting anyway"))
			}
		}()
	})
	return q.done
}
