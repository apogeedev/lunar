package main

import (
	"context"
	"encoding/json"

	"github.com/apogeedev/lunar/internal/board"
)

// # The switch command
//
// POST /api/desktop/profiles/commands/switch {"id": "<profile id>"}
//
// The one trusted path by which the window changes board: the page's controller
// (web/profiles.js) calls it for the menu, Settings, an imported profile and a
// click on a notification alike, once it has saved what the page holds. It runs
// on the board of the page that asks, with that page's generation, so a page
// that has fallen behind changes nothing.
//
//	200 {"id", "changed", "generation"}   the board is shown; changed is false,
//	                                      and nothing was done, if it was shown
//	400 invalid                           no id
//	404 profile_not_found                 no such board
//	409 profile_unavailable               the board is not running: it is opening,
//	                                      busy, damaged or in maintenance
//	409 stale_profile                     the board shown changed meanwhile
//	503 shutting_down                     the app is quitting
//
// The target is committed only if it runs now; the selection is stored before
// the window shows it, and on any failure the board shown and the stored last
// selection are as they were. Nothing stops: the board left goes on in the
// background. The page then loads "/" afresh, which is served with the binding
// of the new generation.
func (c *coordinator) switchCommand(ctx context.Context, call ProfileCall) (int, any, error) {
	var in struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(call.Body, &in); err != nil || in.ID == "" {
		return 0, nil, board.ErrInvalid
	}
	if in.ID == call.Binding.Board {
		return 200, map[string]any{"id": in.ID, "changed": false, "generation": call.Binding.Generation}, nil
	}
	gen, err := c.Activate(in.ID, call.Binding.Generation)
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"id": in.ID, "changed": true, "generation": gen}, nil
}
