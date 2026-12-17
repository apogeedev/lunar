package desktop

import (
	"context"
	"time"

	"github.com/apogeedev/lunar/internal/folderpick"
)

const (
	dismissEvery = 100 * time.Millisecond
	dismissWait  = 2 * time.Second
)

// folderPanel is the native folder chooser, apart from macOS for the tests.
type folderPanel struct {
	show    func() (string, error) // waits for the answer, empty if cancelled
	dismiss func()                 // cancels an open panel, and may come before it opens
}

// choose is a folderpick.Choose.
func (p folderPanel) choose(ctx context.Context) (string, error) {
	type answer struct {
		path string
		err  error
	}
	answered := make(chan answer, 1)
	go func() {
		path, err := p.show()
		answered <- answer{path, err}
	}()
	select {
	case a := <-answered:
		if a.err == nil && a.path == "" {
			a.err = folderpick.ErrCancelled
		}
		return a.path, a.err
	case <-ctx.Done():
	}
	// Repeated, as the panel may still be about to open. The limit keeps a panel
	// that does not react from holding up Quit.
	limit := time.After(dismissWait)
	for {
		p.dismiss()
		select {
		case <-answered:
			return "", ctx.Err()
		case <-limit:
			return "", ctx.Err()
		case <-time.After(dismissEvery):
		}
	}
}
