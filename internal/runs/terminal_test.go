package runs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSolidBlanksFaintText(t *testing.T) {
	for styled, want := range map[string]string{
		"\x1b[1m\x1b[39m›\x1b[0m \x1b[2mhint\x1b[0m!":  "›     !",
		"\x1b[2mfaint\n still\x1b[22m not":             "     \n       not",
		"\x1b[38;2;2;2;2mcolor\x1b[48;5;2m too\x1b[0m": "color too",
		"\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\":     "link",
	} {
		if got := solid(styled); got != want {
			t.Errorf("%q: %q, want %q", styled, got, want)
		}
	}
}

func TestPairedGeneration(t *testing.T) {
	if _, legacy, err := pairedGeneration("", ""); err != nil || !legacy {
		t.Fatalf("older tmux: legacy=%v err=%v", legacy, err)
	}
	if _, _, err := pairedGeneration("", "12"); !errors.Is(err, ErrGenerationUnavailable) {
		t.Fatalf("partial format read: %v", err)
	}
	if _, _, err := pairedGeneration("12", "13"); !errors.Is(err, ErrNotSent) {
		t.Fatalf("redraw: %v", err)
	}
}

func TestSolidWithoutPaneOutputGeneration(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	script := "stty -echo; printf '\\033[1;1H\\033[2mhint\\033[0m'; read x; " +
		"printf '\\033[1;1H\\033[0mhint'; read y; sleep 60"
	run, err := f.m.Start(ctx, f.spec("c"), "", func(Run) (Command, error) {
		return Command{Argv: []string{"/bin/sh", "-c", script}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	term, err := f.m.Terminal(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.m.Terminal(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		frame, err := term.Frame(ctx)
		if err == nil && strings.Contains(frame, "hint") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no initial frame: ", frame, err)
		}
	}
	// Simulate tmux 3.2-3.7, where unknown formats expand to empty strings.
	wrapper := filepath.Join(t.TempDir(), "tmux")
	body := "#!/bin/sh\nif [ \"$6\" = source-file ]; then\n" +
		"  sed 's/pane_output_generation/lunar_unknown_generation/g' | " + quoted(f.opts.Tmux) + " \"$@\"\n" +
		"else\n  exec " + quoted(f.opts.Tmux) + " \"$@\"\nfi\n"
	if err := os.WriteFile(wrapper, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	term.tmux.bin = wrapper
	got, err := term.Solid(ctx)
	if err != nil || strings.Contains(got, "hint") || term.generation != "" || term.styled == "" {
		t.Fatalf("legacy solid: %q, generation=%q, err=%v", got, term.generation, err)
	}
	if err := term.Paste(ctx, "safe input"); err != nil {
		t.Fatalf("legacy paste on unchanged pane: %v", err)
	}
	if err := other.Keys(ctx, "Enter"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if frame, err := other.Frame(ctx); err == nil && strings.Contains(frame, "hint") {
			if styled, err := other.Solid(ctx); err == nil && strings.Contains(styled, "hint") {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no style replacement")
		}
	}
	if err := term.Paste(ctx, "DO-NOT-APPEND"); !errors.Is(err, ErrNotSent) {
		t.Fatalf("paste reached replaced style: %v", err)
	}
}

func TestSolidDescribesOnlyTheLastFrame(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	script := `printf '> \033[2mhint\033[0m typed\n'; read x; printf 'more\n'; sleep 60`
	run, err := f.m.Start(ctx, f.spec("c"), "", func(Run) (Command, error) {
		return Command{Argv: []string{"/bin/sh", "-c", script}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	term, err := f.m.Terminal(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := term.Solid(ctx); !errors.Is(err, ErrNotSent) {
		t.Fatal("before a frame: ", err)
	}
	read := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			frame, err := term.Frame(ctx)
			if err == nil && strings.Contains(frame, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("no ", want, ": ", frame, err)
			}
		}
	}
	read("hint typed")
	got, err := term.Solid(ctx)
	if first, _, _ := strings.Cut(got, "\n"); err != nil || first != ">      typed" {
		t.Fatalf("%q %v", got, err)
	}
	other, err := f.m.Terminal(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Keys(ctx, "Enter"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := term.Solid(ctx); errors.Is(err, ErrNotSent) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("described a screen that had changed")
		}
	}
}

func TestSolidGuardRejectsStyleOnlyReplacement(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
	}{
		{"hint becomes draft", "\033[2mhint\033[0m", "\033[0mhint"},
		{"draft becomes hint", "\033[0mhint", "\033[2mhint\033[0m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			script := "stty -echo; printf '\\033[1;1H" + tc.first +
				"'; read x; printf '\\033[1;1H" + tc.second + "'; read y; sleep 60"
			run, err := f.m.Start(ctx, f.spec("c"), "", func(Run) (Command, error) {
				return Command{Argv: []string{"/bin/sh", "-c", script}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			term, err := f.m.Terminal(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			other, err := f.m.Terminal(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				frame, err := term.Frame(ctx)
				if err == nil && strings.Contains(frame, "hint") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no initial frame: ", frame, err)
				}
			}
			if _, err := term.Solid(ctx); err != nil {
				t.Fatal(err)
			}
			if err := other.Keys(ctx, "Enter"); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if _, err := other.Frame(ctx); err == nil {
					styled, err := other.Solid(ctx)
					if err == nil && strings.Contains(styled, "hint") == !strings.Contains(tc.second, "[2m") {
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("no replacement frame")
				}
			}
			if err := term.Paste(ctx, "DO-NOT-APPEND"); !errors.Is(err, ErrNotSent) {
				t.Fatal("paste reached replacement: ", err)
			}
			if err := term.Keys(ctx, "Enter"); !errors.Is(err, ErrNotSent) {
				t.Fatal("enter reached replacement: ", err)
			}
		})
	}
}

func TestSolidGuardRejectsIdenticalRedraw(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	script := "stty -echo; printf '\\033[1;1H\\033[2mhint\\033[0m'; read x; " +
		"printf '\\033[1;1H\\033[2mhint\\033[0m'; read y; sleep 60"
	run, err := f.m.Start(ctx, f.spec("c"), "", func(Run) (Command, error) {
		return Command{Argv: []string{"/bin/sh", "-c", script}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	term, err := f.m.Terminal(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.m.Terminal(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		frame, err := term.Frame(ctx)
		if err == nil && strings.Contains(frame, "hint") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no initial frame: ", frame, err)
		}
	}
	if _, err := term.Solid(ctx); err != nil {
		t.Fatal(err)
	}
	before := term.generation
	if err := other.Keys(ctx, "Enter"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		frame, err := other.Frame(ctx)
		if err == nil && strings.Contains(frame, "hint") {
			if _, err := other.Solid(ctx); err == nil && other.generation != before {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no redraw")
		}
	}
	if err := term.Paste(ctx, "DO-NOT-APPEND"); !errors.Is(err, ErrNotSent) {
		t.Fatal("paste reached redrawn pane: ", err)
	}
	if err := term.Keys(ctx, "Enter"); !errors.Is(err, ErrNotSent) {
		t.Fatal("enter reached redrawn pane: ", err)
	}
}

func TestSolidGuardRejectsRedrawDuringWrite(t *testing.T) {
	for _, tc := range []struct{ name, second string }{
		{"text", "DRAFT"},
		{"style", "\\033[0mhint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			script := "stty -echo; printf '\\033[1;1H\\033[2mhint\\033[0m'; read x; " +
				"printf '\\033[1;1H" + tc.second + "'; read y; sleep 60"
			run, err := f.m.Start(ctx, f.spec("c"), "", func(Run) (Command, error) {
				return Command{Argv: []string{"/bin/sh", "-c", script}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			term, err := f.m.Terminal(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				frame, err := term.Frame(ctx)
				if err == nil && strings.Contains(frame, "hint") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no initial frame: ", frame, err)
				}
			}
			if _, err := term.Solid(ctx); err != nil {
				t.Fatal(err)
			}
			// Insert a blocking shell command between row capture and the final
			// tmux format check. The pane redraws while that shell is running.
			// The old guard checked style before this wait and then sent input.
			wrapper := filepath.Join(t.TempDir(), "tmux")
			injection := "run-shell " + quoted(quoted(f.opts.Tmux)+" -S "+quoted(f.m.socket)+
				" send-keys -t "+term.pane.PaneID+" Enter; sleep 0.2")
			body := "#!/bin/sh\nif [ \"$6\" = source-file ]; then\n" +
				"  awk -v inject=" + quoted(injection) + " '" +
				"/^[[:space:]]*if-shell -F/ { n++; if (n == 2) print inject } { print }' | " +
				quoted(f.opts.Tmux) + " \"$@\"\nelse\n  exec " + quoted(f.opts.Tmux) + " \"$@\"\nfi\n"
			if err := os.WriteFile(wrapper, []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			term.tmux.bin = wrapper
			if err := term.Paste(ctx, "DO-NOT-APPEND"); !errors.Is(err, ErrNotSent) {
				t.Fatal("paste reached pane redrawn during guard: ", err)
			}
			other, err := f.m.Terminal(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			frame, err := other.Frame(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(frame, "DO-NOT-APPEND") ||
				(tc.name == "text" && !strings.Contains(frame, "DRAFT")) {
				t.Fatalf("unexpected pane after guarded write: %q", frame)
			}
			if tc.name == "style" {
				styled, err := other.Solid(ctx)
				if err != nil || !strings.Contains(styled, "hint") {
					t.Fatalf("pane did not change styling: %q, %v", styled, err)
				}
			}
		})
	}
}
