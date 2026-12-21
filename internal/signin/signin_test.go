package signin

import (
	"slices"
	"testing"
)

func TestHeadlessOpensNoBrowserThere(t *testing.T) {
	env := []string{"HOME=/h", "DISPLAY=:0", "WAYLAND_DISPLAY=w", "BROWSER=firefox", "PATH=/bin"}
	opts := Headless(env)
	if !slices.Equal(opts.Env, []string{"HOME=/h", "PATH=/bin", "BROWSER=true"}) || !opts.Headless {
		t.Errorf("%+v", opts.Env)
	}
	if env[1] != "DISPLAY=:0" {
		t.Error("the caller's environment was changed")
	}
}
