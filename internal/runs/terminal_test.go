package runs

import (
	"context"
	"errors"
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
