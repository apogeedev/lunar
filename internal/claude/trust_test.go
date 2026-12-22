package claude

import (
	"slices"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/launch"
)

// The compact startup dialog captured from Linux Claude Code 2.1.354 in tmux.
func compactTrust(dir, warning string, yes bool) string {
	no, accept := " ❯ No, exit", "   Yes, I trust this folder"
	if yes {
		no, accept = "   No, exit", " ❯ Yes, I trust this folder"
	}
	return rule + "\n Trust this folder?\n\n" + dir + "\n\n" + warning +
		"\n\n" + no + "\n" + accept + "\n\n enter to confirm · esc to cancel\n\n"
}

func TestCompactTrustPrompt(t *testing.T) {
	const dir = "/tmp/repo with spaces"
	const warning = " Files here can run code without asking. Learn more"
	r := newRig(t)
	r.a.opts.Settle = 0
	no := r.observe(compactTrust(" "+dir, warning, false))
	yes := r.observe(compactTrust(" "+dir, warning, true))
	if no.Phase != launch.Trust || yes.Phase != launch.Trust {
		t.Fatalf("phases = %v, %v, want Trust", no.Phase, yes.Phase)
	}
	if no.Trust.Dir != dir || no.Trust.Selected || !yes.Trust.Selected ||
		no.Trust.Text != yes.Trust.Text || no.Trust.Highlighted != " ❯ No, exit" ||
		yes.Trust.Highlighted != " ❯ Yes, I trust this folder" ||
		!slices.Equal(no.Trust.Move, []string{"Down"}) ||
		!slices.Equal(yes.Trust.Confirm, []string{"Enter"}) {
		t.Fatalf("prompts = %+v, %+v", no.Trust, yes.Trust)
	}

	wrapped := compactTrust(" /tmp/repo with spaces", " Files here can run code without asking.\n Learn more", false)
	if s := parseScreen(wrapped); s.kind != trustScreen || s.dir != dir {
		t.Fatalf("wrapped warning: %+v", s)
	}

	frame := compactTrust(" "+dir, warning, false)
	for name, partial := range map[string]string{
		"missing rule":    strings.TrimPrefix(frame, rule+"\n"),
		"transcript":      "⏺ Here is an example dialog:\n\n" + frame,
		"stale dialog":    frame + "\n" + composer("", "claude"),
		"no path":         strings.Replace(frame, dir, "", 1),
		"relative path":   strings.Replace(frame, dir, "repo with spaces", 1),
		"wrapped path":    strings.Replace(frame, " "+dir, " │ /tmp/repo with\n │ spaces", 1),
		"missing warning": strings.Replace(frame, warning, "", 1),
		"extra warning":   strings.Replace(frame, warning, warning+"\n Other text", 1),
		"legacy quote":    strings.Replace(frame, warning, " Accessing workspace:\n\n "+dir+"\n\n"+warning, 1),
		"missing option":  strings.Replace(frame, "   Yes, I trust this folder\n", "", 1),
		"generic choices": strings.NewReplacer("No, exit", "No", "Yes, I trust this folder", "Yes").Replace(frame),
		"no cursor":       strings.ReplaceAll(frame, "❯", " "),
		"two cursors":     strings.Replace(frame, "   Yes", " ❯ Yes", 1),
		"no footer":       strings.Replace(frame, " enter to confirm · esc to cancel", "", 1),
		"bypass":          strings.Replace(frame, "Trust this folder?", "Bypass Permissions mode", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if s := parseScreen(partial); s.kind == trustScreen {
				t.Fatalf("offered trust: %+v", s)
			}
		})
	}
}
