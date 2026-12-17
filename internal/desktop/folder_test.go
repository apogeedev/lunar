package desktop

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apogeedev/lunar/internal/folderpick"
)

func TestFolderPanelAnswers(t *testing.T) {
	failure := errors.New("no panel")
	for _, tc := range []struct {
		path string
		err  error
		want error
	}{
		{"/Users/x/Über uns ", nil, nil},
		{"", nil, folderpick.ErrCancelled},
		{"", failure, failure},
	} {
		p := folderpick.NewWith(folderPanel{
			show:    func() (string, error) { return tc.path, tc.err },
			dismiss: func() { t.Error("dismissed an answered panel") },
		}.choose)
		if got, err := p.Pick(context.Background()); got != tc.path || !errors.Is(err, tc.want) {
			t.Errorf("%q, %v: got %q, %v", tc.path, tc.err, got, err)
		}
		p.Close()
	}
}

// Quitting, or a page that goes away, dismisses the panel, also one that opens
// only after that was asked.
func TestFolderPanelDismissed(t *testing.T) {
	for name, end := range map[string]func(p *folderpick.Picker, cancel func()){
		"quit":    func(p *folderpick.Picker, _ func()) { p.Close() },
		"request": func(_ *folderpick.Picker, cancel func()) { cancel() },
	} {
		t.Run(name, func(t *testing.T) {
			shown, closed := make(chan struct{}), make(chan struct{})
			dismissals := 0
			p := folderpick.NewWith(folderPanel{
				show: func() (string, error) { close(shown); <-closed; return "", nil },
				dismiss: func() {
					if dismissals++; dismissals == 3 {
						close(closed)
					}
				},
			}.choose)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := p.Pick(ctx); done <- err }()
			<-shown
			if _, err := p.Pick(context.Background()); !errors.Is(err, folderpick.ErrBusy) {
				t.Errorf("second panel: %v", err)
			}
			end(p, cancel)
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("dismissed panel: %v", err)
			}
			if dismissals != 3 {
				t.Errorf("dismissed %d times", dismissals)
			}
		})
	}
}

func TestStuckFolderPanelDoesNotHoldUpQuit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stuck := make(chan struct{})
		p := folderpick.NewWith(folderPanel{
			show: func() (string, error) { <-stuck; return "/late", nil }, dismiss: func() {},
		}.choose)
		// Not Close, which waits on a mutex, where the clock of synctest stands still.
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := p.Pick(ctx); done <- err }()
		synctest.Wait()
		start := time.Now()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || time.Since(start) > dismissWait {
			t.Errorf("after %v: %v", time.Since(start), err)
		}
		close(stuck)
	})
}
