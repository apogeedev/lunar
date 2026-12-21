package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/apogeedev/lunar/internal/remote"
)

// TestSetupInTheLaunchEnvironment installs a runtime through a real relay
// process, next to a live agent, and has the relay then find it for the next.
// curl is a fake, so that nothing is fetched. It needs the machine to be a
// supported one.
func TestSetupInTheLaunchEnvironment(t *testing.T) {
	m := newMachine(t)
	for name, text := range map[string]string{
		"sys/curl": `#!/bin/sh
while [ $# -gt 1 ]; do [ "$1" = -o ] && out=$2; shift; done
cat > "$out" <<'END'
#!/bin/sh
mkdir -p "$HOME/.opencode/bin"
printf '#!/bin/sh\necho 1.19.6\n' > "$HOME/.opencode/bin/opencode"
chmod +x "$HOME/.opencode/bin/opencode"
END
`,
	} {
		file := filepath.Join(m.home, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m.env = append(m.env, "PATH="+m.home+"/sys:"+os.Getenv("PATH"))
	l := m.connect()
	plan, err := remote.PlanSetup(t.Context(), l, "opencode")
	if err != nil {
		t.Fatal(err)
	}
	if !plan.System.Supported {
		if plan.Automatic {
			t.Errorf("would change an unsupported machine: %+v", plan)
		}
		t.Skipf("not an Ubuntu or Debian: %+v", plan.System)
	}
	if plan.Action != remote.SetupInstall || !plan.Automatic {
		t.Skipf("opencode is installed here, or cannot be: %+v", plan)
	}
	run := m.reserve("card")
	if _, err := l.launch(run, argsOf(run, "hello")); err != nil {
		t.Fatal(err)
	}
	l.waitRun(run.ID, "a ready run", func(st remote.RunStatus) bool { return st.State == remote.RunReady })

	reply, err := l.call(remote.OpSetupApply, "setup-1", nil, remote.SetupApplyArgs{Tool: plan.Tool, Digest: plan.Digest})
	var r remote.SetupResult
	if err != nil || reply.Pending || json.Unmarshal(reply.Result, &r) != nil || r.Outcome != remote.SetupChanged {
		t.Fatalf("applied: %s, %v", reply.Result, err)
	}
	found, err := remote.CheckReadiness(t.Context(), l, "opencode")
	if err != nil {
		t.Fatal(err)
	}
	if o := found.Runtimes[0]; o.Path != filepath.Join(m.home, ".opencode/bin/opencode") || o.Version != "1.19.6" || o.State == remote.StateMissing {
		t.Errorf("agents would get %+v", o)
	}
	if st := l.of(run.ID); st == nil || st.EndReason != "" || st.State != remote.RunReady {
		t.Errorf("the live run is %+v", st)
	}
	if _, err := l.stop(run, "stop-1"); err != nil {
		t.Fatal(err)
	}
}
