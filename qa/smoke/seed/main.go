// Command seed drives runs of a disposable data root for the browser checks,
// standing in for the runtime adapters: real tmux sessions running sleep, with
// scripted events.
//
//	seed <data> start <card> [model]  prints the new, ready run's ID
//	seed <data> append <run>          appends events read from stdin as [[kind, payload], …]
//	seed <data> end <run>
//	seed <data> folder <path>         registers a folder and prints its ID
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"

	"lunar/internal/board"
	"lunar/internal/runs"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) < 3 {
		return fmt.Errorf("usage: seed <data> start|append|end <id>")
	}
	if args[1] == "folder" {
		store, err := board.Open(ctx, args[0])
		if err != nil {
			return err
		}
		defer store.Close()
		folder, err := store.AddFolder(ctx, args[2])
		if err == nil {
			fmt.Println(folder.ID)
		}
		return err
	}
	m, err := runs.Open(ctx, args[0], runs.Options{})
	if err != nil {
		return err
	}
	defer m.Close()
	switch args[1] {
	case "start":
		spec := runs.Spec{CardID: args[2], Cwd: args[0], Runtime: "claude", Model: "fixture-model", Effort: "high", Mode: "auto"}
		// Lunar offers a request only once the run's adapter has observed it,
		// which takes an interaction record. The kickoff is never delivered.
		store, err := board.Open(ctx, args[0])
		if err != nil {
			return err
		}
		folder, err := store.AddFolder(ctx, args[0])
		store.Close()
		if err != nil {
			return err
		}
		first := runs.Kickstart{FolderID: folder.ID, Input: runs.Input{Text: "seeded", Wire: "seeded"}}
		started, err := m.StartWithKickoff(ctx, spec, "", first, func(runs.Run) (runs.Command, error) {
			return runs.Command{Argv: []string{"/bin/sleep", "600"}}, nil
		})
		if err != nil {
			return err
		}
		fmt.Println(started.ID)
		return m.MarkReady(ctx, started.ID)
	case "append":
		var events [][2]json.RawMessage
		if err := json.NewDecoder(os.Stdin).Decode(&events); err != nil {
			return err
		}
		for _, event := range events {
			var kind string
			if err := json.Unmarshal(event[0], &kind); err != nil {
				return err
			}
			if _, _, err := m.Append(ctx, args[2], rand.Text(), kind, event[1]); err != nil {
				return err
			}
		}
		return nil
	case "end":
		_, err := m.End(ctx, args[2])
		return err
	}
	return fmt.Errorf("unknown command %q", args[1])
}
