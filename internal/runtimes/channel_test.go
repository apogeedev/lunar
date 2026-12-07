package runtimes

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveChannelPrefersConcreteOwnership(t *testing.T) {
	cases := []struct {
		name   string
		target string
		want   Channel
	}{
		{"custom npm prefix", "home/u/npm/bin/opencode", ChannelNPM},
		{"npm under a Homebrew prefix", "opt/homebrew/lib/node_modules/@openai/codex/bin/codex.js", ChannelNPM},
		{"formula", "opt/homebrew/Cellar/codex/1.0.0/bin/codex", ChannelBrew},
		{"cask", "opt/homebrew/Caskroom/codex/1.0.0/codex", ChannelBrew},
		{"npm package inside a formula", "opt/homebrew/Cellar/codex/1.0.0/libexec/lib/node_modules/@openai/codex/bin/codex.js", ChannelBrew},
		{"bare Homebrew prefix", "opt/homebrew/bin/real-codex", ChannelBrew},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, c.target)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(root, "opt/homebrew/bin")
			os.MkdirAll(bin, 0o755)
			link := filepath.Join(bin, "codex")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if got := ResolveChannel(link); got != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
		})
	}
}
