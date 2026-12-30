package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const testSecret = "fixture-private-value"

func TestMain(m *testing.M) {
	if os.Getenv("LUNAR_FAKE_OPENCODE2") == "1" {
		fakeServe()
		return
	}
	os.Exit(m.Run())
}

func fakeEnv(t *testing.T, mode string) (Env, string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	observation := filepath.Join(home, "child")
	return Env{Path: executable, Env: []string{
		"HOME=" + home, "XDG_DATA_HOME=" + filepath.Join(home, "data"),
		"LUNAR_FAKE_OPENCODE2=1", "FAKE_MODE=" + mode, "FAKE_OBSERVATION=" + observation,
		"OPENCODE_PASSWORD=inherited", "OPENCODE_SERVER_PASSWORD=legacy", "OPENCODE_SERVER_USERNAME=legacy",
	}}, observation
}

func fakeServe() {
	if !slices.Equal(os.Args[1:], []string{"serve", "--hostname", "127.0.0.1", "--port", "0"}) {
		os.Exit(2)
	}
	cwd, err := os.Getwd()
	if err != nil || os.WriteFile(os.Getenv("FAKE_OBSERVATION"), fmt.Appendf(nil, "%d\n%s\n", os.Getpid(), cwd), 0o600) != nil {
		os.Exit(2)
	}
	mode := os.Getenv("FAKE_MODE")
	fmt.Fprintln(os.Stderr, testSecret)
	if mode == "early exit" {
		os.Exit(4)
	}
	pass := os.Getenv("OPENCODE_PASSWORD")
	if len(pass) != 48 || os.Getenv("OPENCODE_SERVER_PASSWORD") != "" || os.Getenv("OPENCODE_SERVER_USERNAME") != "" {
		os.Exit(2)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/experimental/migration/v1", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"status":"completed"}`)
	})
	if strings.HasPrefix(mode, "login-") {
		fakeLoginRoutes(mux, strings.TrimPrefix(mode, "login-"), os.Getenv("FAKE_OBSERVATION"))
	} else if strings.HasPrefix(mode, "discovery-") {
		fakeDiscoveryRoutes(mux, strings.TrimPrefix(mode, "discovery-"))
	} else {
		fakeInspectRoutes(mux, mode)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		os.Exit(2)
	}
	fmt.Printf("server listening on http://%s\n", listener.Addr())
	http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != "opencode" || password != pass {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}

func fakeInspectRoutes(mux *http.ServeMux, mode string) {
	start := time.Now()
	mux.HandleFunc("GET /api/plugin", func(w http.ResponseWriter, _ *http.Request) {
		if mode == "no plugins" || (mode == "delayed" && time.Since(start) < 150*time.Millisecond) {
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"test-plugin"}]}`)
	})
	mux.HandleFunc("GET /api/provider", func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "non-2xx":
			http.Error(w, testSecret, http.StatusBadGateway)
			return
		case "malformed":
			fmt.Fprintf(w, `{"data":[{"settings":{"apiKey":%q}`, testSecret)
			return
		case "wrong type":
			fmt.Fprintf(w, `{"data":[{"id":"custom","integrationID": ["%s"]}]}`, testSecret)
			return
		case "trailing":
			fmt.Fprintf(w, `{"data":[]} "%s"`, testSecret)
			return
		case "missing envelope":
			fmt.Fprint(w, `{"providers":[]}`)
			return
		case "timeout":
			fmt.Fprint(w, `{"data":[`)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		case "redirect":
			http.Redirect(w, r, "/api/integration", http.StatusFound)
			return
		case "delayed":
			if time.Since(start) < 150*time.Millisecond {
				http.Error(w, "catalog was read before plugin activation", http.StatusConflict)
				return
			}
		}
		fmt.Fprintf(w, `{"data":[
			{"id":"custom","name":"Custom Display","integrationID":"gateway","settings":{"apiKey":%q},"headers":{"Authorization":%q},"body":{"secret":%q}},
			{"id":"local","name":"Local Display"},
			{"id":"env","name":"Shared Name"},
			{"id":"rejected","name":"Shared Name"},
			{"id":"opencode","name":"OpenCode"}
		]}`, testSecret, testSecret, testSecret)
	})
	mux.HandleFunc("GET /api/model", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[
			{"providerID":"custom","id":"z","enabled":true,"time":{"released":20}},
			{"providerID":"custom","id":"org/model","enabled":true,"time":{"released":20},"variants":[{"id":"custom"},{"id":"high"},{"id":"minimal"}]},
			{"providerID":"custom","id":"recent-preview","status":"alpha","enabled":true,"time":{"released":30}},
			{"providerID":"custom","id":"deprecated","status":"deprecated","enabled":true,"time":{"released":40}},
			{"providerID":"custom","id":"disabled","enabled":false},
			{"providerID":"rejected","id":"model","enabled":true},
			{"providerID":"opencode","id":"missing","enabled":true},
			{"providerID":"opencode","id":"incomplete","enabled":true,"cost":[{"input":0}]},
			{"providerID":"opencode","id":"paid","enabled":true,"cost":[{"input":1,"output":1}]},
			{"providerID":"opencode","id":"tiered","enabled":true,"cost":[{"input":0,"output":0,"tier":{"type":"context","size":50}}]},
			{"providerID":"opencode","id":"disabled-free","enabled":false,"cost":[{"input":0,"output":0}]},
			{"providerID":"opencode","id":"free","enabled":true,"cost":[{"input":1,"output":1,"tier":{"type":"context","size":50}},{"input":0,"output":0}]}
		]}`)
	})
	mux.HandleFunc("GET /api/integration", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[
			{"id":"gateway","name":"Different Integration Name","connections":[{"type":"credential"},{"type":"env"}]},
			{"id":"env","name":"Shared Name","connections":[{"type":"env"}]},
			{"id":"opencode","name":"OpenCode","connections":[]}
		]}`)
	})
}

func fakeDiscoveryRoutes(mux *http.ServeMux, mode string) {
	var firstRead sync.Once
	var start time.Time
	elapsed := func() time.Duration {
		firstRead.Do(func() { start = time.Now() })
		return time.Since(start)
	}
	var reads atomic.Int32
	mux.HandleFunc("GET /api/plugin", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{}]}`)
	})
	mux.HandleFunc("GET /api/provider", func(w http.ResponseWriter, _ *http.Request) {
		if reads.Add(1) > 1 && mode == "error" {
			http.Error(w, "catalog unavailable", http.StatusBadGateway)
			return
		}
		providers := []provider{{ID: FreeProvider}}
		if mode == "mixed" || mode == "stalled" || mode == "static" {
			providers = append(providers, provider{ID: "static"})
		}
		if age := elapsed(); mode == "empty" || mode == "stalled" ||
			(mode == "hidden" && age >= time.Second) || (mode == "mixed" && age >= 350*time.Millisecond) {
			providers = append(providers, provider{ID: "dynamic"})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": providers})
	})
	mux.HandleFunc("GET /api/model", func(w http.ResponseWriter, _ *http.Request) {
		models := []model{{ProviderID: FreeProvider, ID: "built-in", Enabled: true}}
		if mode == "mixed" || mode == "stalled" || mode == "static" {
			models = append(models, model{ProviderID: "static", ID: "existing", Enabled: true})
		}
		if age := elapsed(); ((mode == "hidden" || mode == "empty") && age >= time.Second) ||
			(mode == "mixed" && age >= 350*time.Millisecond) {
			models = append(models, model{ProviderID: "dynamic", ID: "discovered", Enabled: true})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": models})
	})
	mux.HandleFunc("GET /api/integration", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[]}`)
	})
}

func TestInspectBackgroundModels(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want []string
	}{
		{mode: "hidden", want: []string{"dynamic/discovered"}},
		{mode: "empty", want: []string{"dynamic/discovered"}},
		{mode: "mixed", want: []string{"dynamic/discovered", "static/existing"}},
		{mode: "stalled", want: []string{"static/existing"}},
		{mode: "signed out"},
		{mode: "static", want: []string{"static/existing"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			env, observation := fakeEnv(t, "discovery-"+tc.mode)
			limit := 7 * time.Second
			if tc.mode == "static" {
				limit = 3 * time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			start := time.Now()
			st, err := Inspect(ctx, env, nil)
			assertChildCleanedUp(t, observation)
			if err != nil {
				t.Fatal(err)
			}
			if (tc.mode == "stalled" || tc.mode == "signed out") && time.Since(start) < 4*time.Second {
				t.Fatal("inspection returned before the discovery window elapsed")
			}
			var keys []string
			for _, group := range st.Models.Groups {
				for _, pill := range group.Models {
					keys = append(keys, pill.Key)
				}
			}
			if !slices.Equal(keys, tc.want) || st.SignedIn != (len(tc.want) > 0) {
				t.Fatalf("catalog: %+v, want model keys %v", st, tc.want)
			}
		})
	}
}

func TestInspectBackgroundReadError(t *testing.T) {
	t.Parallel()
	env, observation := fakeEnv(t, "discovery-error")
	_, err := Inspect(t.Context(), env, nil)
	assertChildCleanedUp(t, observation)
	var api *APIError
	if !errors.As(err, &api) || api.Status != http.StatusBadGateway {
		t.Fatalf("expected a catalog request error, got %v", err)
	}
}

func TestInspect(t *testing.T) {
	t.Parallel()
	env, observation := fakeEnv(t, "delayed")
	rejections := &Rejections{}
	rejections.Set("rejected", ReasonRejected)
	rejections.Set("missing", ReasonNotConnected)
	rejections.Set("custom", ReasonRejected)
	rejections.Clear("custom")
	st, err := Inspect(t.Context(), env, rejections)
	assertChildCleanedUp(t, observation)
	if err != nil {
		t.Fatal(err)
	}
	want := Status{
		SignedIn: true,
		Providers: []ProviderRef{
			{ID: "custom", Name: "Custom Display", Source: "stored"},
			{ID: "local", Name: "Local Display", Source: "config"},
			{ID: "env", Name: "Shared Name", Source: "environment"},
		},
		Rejected: []Rejection{
			{ID: "missing", Name: "missing", Reason: ReasonNotConnected},
			{ID: "rejected", Name: "Shared Name", Reason: ReasonRejected},
		},
		Free: true,
		Models: Models{
			Groups: []ModelGroup{
				{Provider: "custom", Name: "Custom Display", Models: []ModelPill{
					{Key: "custom/recent-preview", Name: "recent-preview"},
					{Key: "custom/org/model", Name: "org/model", Efforts: []string{"minimal", "high", "custom"}},
					{Key: "custom/z", Name: "z"},
				}},
			},
			More:  []ModelGroup{},
			Free:  []ModelPill{{Key: "opencode/free", Name: "free"}},
			Shown: 3, Total: 3,
		},
	}
	if !reflect.DeepEqual(st, want) {
		t.Errorf("got %+v, want %+v", st, want)
	}
	if !st.Has("local") || st.Has("opencode") || st.Has("rejected") {
		t.Error("unexpected signed-in providers")
	}
	b, err := json.Marshal(st)
	if err != nil || strings.Contains(string(b), testSecret) {
		t.Error("unexpected JSON result or fixture secret leaked")
	}
}

func TestInspectWithoutPlugins(t *testing.T) {
	t.Parallel()
	env, observation := fakeEnv(t, "no plugins")
	start := time.Now()
	st, err := Inspect(t.Context(), env, nil)
	assertChildCleanedUp(t, observation)
	if err != nil || !st.SignedIn || time.Since(start) < 5*time.Second {
		t.Fatalf("inspection without plugins returned early or failed: %+v, %v", st, err)
	}
}

func TestInspectErrors(t *testing.T) {
	for _, mode := range []string{"non-2xx", "malformed", "wrong type", "trailing", "missing envelope", "early exit", "timeout", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			env, observation := fakeEnv(t, mode)
			ctx := t.Context()
			if mode == "timeout" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			}
			st, err := Inspect(ctx, env, nil)
			assertChildCleanedUp(t, observation)
			if err == nil || !reflect.DeepEqual(st, Status{}) {
				t.Fatalf("expected only an error, got %+v, %v", st, err)
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Error("error exposed the fixture secret")
			}
			if mode == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("expected a deadline error, got %v", err)
			}
			if mode == "redirect" || mode == "non-2xx" {
				want := map[string]int{"redirect": http.StatusFound, "non-2xx": http.StatusBadGateway}[mode]
				var api *APIError
				if !errors.As(err, &api) || api.Status != want {
					t.Errorf("expected HTTP %d, got %v", want, err)
				}
			}
		})
	}
}

func TestModelCutoffAndConnectedFreeProvider(t *testing.T) {
	providers := []provider{{ID: "first", Name: "First"}, {ID: "opencode", Name: "OpenCode"}}
	var integrations []integration
	err := json.Unmarshal([]byte(`[{"id":"opencode","connections":[{"type":"env"}]}]`), &integrations)
	if err != nil {
		t.Fatal(err)
	}
	var models []model
	err = json.Unmarshal([]byte(`[
		{"id":"free","providerID":"opencode","enabled":true,"cost":[{"input":0,"output":0}]},
		{"id":"paid","providerID":"opencode","enabled":true,"cost":[{"input":1,"output":1}]}
	]`), &models)
	if err != nil {
		t.Fatal(err)
	}
	for i := range MaxModels + 1 {
		models = append(models, model{ID: fmt.Sprintf("model-%02d", i), ProviderID: "first", Enabled: true})
	}
	st := classify(providers, models, integrations, nil)
	if !st.Free || !st.Has("opencode") || st.Providers[1].Source != "environment" {
		t.Fatalf("connected built-in provider: %+v", st)
	}
	if st.Models.Total != MaxModels+2 || st.Models.Shown != MaxModels || len(st.Models.Groups) != 1 || len(st.Models.Free) != 1 {
		t.Fatalf("model totals or grouping: %+v", st.Models)
	}
	want := []ModelGroup{
		{Provider: "first", Name: "First", Models: []ModelPill{{Key: "first/model-09", Name: "model-09"}}},
		{Provider: "opencode", Name: "OpenCode", Models: []ModelPill{{Key: "opencode/paid", Name: "paid"}}},
	}
	if !reflect.DeepEqual(st.Models.More, want) {
		t.Errorf("overflow groups: got %+v, want %+v", st.Models.More, want)
	}
}

func assertChildCleanedUp(t *testing.T, observation string) {
	t.Helper()
	b, err := os.ReadFile(observation)
	if err != nil {
		t.Fatal(err)
	}
	pidLine, dir, _ := strings.Cut(strings.TrimSuffix(string(b), "\n"), "\n")
	var pid int
	if _, err := fmt.Sscan(pidLine, &pid); err != nil || pid <= 0 {
		t.Fatalf("invalid child PID: %q", pidLine)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("process %d still exists: %v", pid, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("server directory still exists: %v", err)
	}
}
