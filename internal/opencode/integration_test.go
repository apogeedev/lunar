//go:build integration

package opencode

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestIntegrationRealOpenCode runs the installed OpenCode against empty
// temporary XDG directories and a private authenticated loopback server. It
// makes no model request, opens no browser and needs no credentials.
func TestIntegrationRealOpenCode(t *testing.T) {
	path, err := exec.LookPath("opencode")
	if err != nil {
		t.Fatalf("opencode is not on PATH: %v", err)
	}
	home := t.TempDir()
	env := []string{
		"HOME=" + home, "PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(),
		"XDG_CONFIG_HOME=" + home + "/.config", "XDG_DATA_HOME=" + home + "/.local/share",
		"XDG_CACHE_HOME=" + home + "/.cache", "XDG_STATE_HOME=" + home + "/.local/state",
		"CI=1", "NO_COLOR=1",
	}
	e := Env{Path: path, Env: env}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	creds, err := AuthList(ctx, e)
	if err != nil || len(creds) != 0 {
		t.Fatalf("fresh profile credentials: %+v %v", creds, err)
	}
	srv, err := StartServer(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if (&Server{base: srv.base, user: srv.user, pass: "wrong", client: srv.client}).call(ctx, "GET", "/provider", nil, nil) == nil {
		t.Fatal("server accepted a wrong password")
	}
	prov, err := srv.Providers(ctx)
	if err != nil || len(prov.All) == 0 {
		t.Fatalf("providers: %v", err)
	}
	st := Classify(creds, prov, nil)
	if st.SignedIn || len(st.Providers) != 0 {
		t.Fatalf("a fresh profile must not count as signed in: %+v", st)
	}
	methods, err := srv.AuthMethods(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var openai []string
	for _, m := range methods["openai"] {
		openai = append(openai, m.Type+":"+m.Label)
	}
	if len(openai) < 3 {
		t.Fatalf("openai methods: %v", strings.Join(openai, ", "))
	}
	// Providers without an advertised method still have the standard API key
	// path through the catalog's credential variables.
	for _, id := range []string{"openrouter", "anthropic"} {
		var found bool
		for _, p := range prov.All {
			found = found || (p.ID == id && len(p.Env) > 0 && len(methods[id]) == 0)
		}
		if !found {
			t.Errorf("%s: expected a catalog provider with an env variable and no method", id)
		}
	}
	var models int
	for _, p := range prov.All {
		models += len(p.Models)
	}
	if models == 0 {
		t.Fatal("no model metadata")
	}
	srv.Close()
	select {
	case <-srv.done:
	default:
		t.Fatal("server not reaped")
	}
}
