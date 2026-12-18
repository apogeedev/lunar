//go:build darwin && desktop

// A stand-in for the system's notification center, for the checks of qa/desktop
// only: their harness adds this file to internal/desktop with "go build -overlay",
// in the fixture app it builds for itself, and turns Host.Notifier to it. It
// lives in testdata so that no other Go command compiles it.
//
// With LUNAR_QA_NOTIFY naming a directory, no question is put to the person and
// nothing is shown: the file "permission" there holds what the system allows
// (absent: not asked yet), "answer" what the person would answer when asked
// (absent: allow), and "log.jsonl" gets a line for each question and each
// notification: op "deliver" with id (the profile's ID, a colon and the run's),
// title, subtitle (the profile's name), body, profile (its ID), card and run. Whether Lunar is in front is still asked of AppKit.

package desktop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/apogeedev/lunar/internal/notify"
)

func qaNotifier(system notify.Notifier) notify.Notifier {
	dir := os.Getenv("LUNAR_QA_NOTIFY")
	if dir == "" {
		return system
	}
	return &qaCenter{system: system, dir: dir}
}

type qaCenter struct {
	system notify.Notifier
	dir    string
	mu     sync.Mutex
}

func (c *qaCenter) read(name string, otherwise notify.Permission) notify.Permission {
	data, err := os.ReadFile(filepath.Join(c.dir, name))
	if err != nil {
		return otherwise
	}
	return notify.Permission(strings.TrimSpace(string(data)))
}

func (c *qaCenter) log(entry map[string]string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, err := os.OpenFile(filepath.Join(c.dir, "log.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(entry)
}

func (c *qaCenter) Permission(context.Context) (notify.Permission, error) {
	return c.read("permission", notify.Undecided), nil
}

func (c *qaCenter) Request(context.Context) (notify.Permission, error) {
	if err := c.log(map[string]string{"op": "request"}); err != nil {
		return "", err
	}
	p := c.read("permission", notify.Undecided)
	if p == notify.Undecided {
		p = c.read("answer", notify.Granted)
		if err := os.WriteFile(filepath.Join(c.dir, "permission"), []byte(p), 0o600); err != nil {
			return "", err
		}
	}
	return p, nil
}

func (c *qaCenter) Deliver(_ context.Context, n notify.Notice) error {
	return c.log(map[string]string{"op": "deliver", "id": n.ID, "title": n.Title, "subtitle": n.Subtitle, "body": n.Body,
		"profile": n.Profile, "card": n.CardID, "run": n.RunID})
}

func (c *qaCenter) Foreground(ctx context.Context) bool { return c.system.Foreground(ctx) }
