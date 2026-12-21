// Command completion serves a local QA bridge to one warmed fixture relay.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/openssh"
	"github.com/apogeedev/lunar/internal/sshtarget"
)

// The independent SSH session owns the root. EOF also invokes cleanup if the
// local process exits. Only the lock and sockets in this private tree are checked.
const controlScript = `set -eu; umask 077; root=$(mktemp -d /tmp/lcp.XXXXXXXXXX); cleanup() { for lock in "$root"/home/.local/state/lunar-relay/*/lock; do if test -f "$lock"; then flock -w 12 "$lock" true || return 1; fi; done; sockets=$(find "$root" -type s) || return 1; test -z "$sockets" || return 1; rm -rf -- "$root" || return 1; if test -e "$root"; then return 1; fi; }; trap cleanup EXIT; mkdir -p "$root/home/work/alpha" "$root/home/work/alpha two" "$root/home/work/beta"; touch "$root/home/work/alpha-file"; uname -m; echo "$root"; cat >/dev/null; trap - EXIT; cleanup && echo cleaned`

var rootPattern = regexp.MustCompile(`^/tmp/lcp\.[A-Za-z0-9]{10}$`)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		stop()
	}()
	if err := run(ctx); err != nil {
		// Errors crossing this boundary must only describe a benchmark stage.
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context) (result error) {
	dest := os.Getenv("LUNAR_COMPLETION_TARGET")
	_ = os.Unsetenv("LUNAR_COMPLETION_TARGET")
	if err := sshtarget.ValidateDestination(dest); err != nil {
		return errors.New("invalid SSH destination")
	}
	base := os.Getenv("LUNAR_COMPLETION_LOCAL")
	wrapper := filepath.Join(base, "ssh")
	const script = "#!/bin/sh\nexec /usr/bin/ssh -o StrictHostKeyChecking=yes -o UpdateHostKeys=no -o ControlMaster=no -o ControlPath=none -o ConnectTimeout=5 -o ForwardAgent=no \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		return errors.New("cannot prepare SSH invocation")
	}
	client := openssh.Client{Program: wrapper, ConfigFile: os.Getenv("LUNAR_COMPLETION_CONFIG")}
	sshCommand := func(ctx context.Context, command string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, wrapper, "-T", "-x", "-o", "BatchMode=yes", "-o", "ClearAllForwardings=yes")
		if client.ConfigFile != "" {
			cmd.Args = append(cmd.Args, "-F", client.ConfigFile)
		}
		cmd.Args = append(cmd.Args, "--", dest, command)
		return cmd
	}
	fresh := func(ctx context.Context) bool {
		return sshCommand(ctx, `test "$(uname -s)" = Linux && command -v flock >/dev/null`).Run() == nil
	}
	pre, cancel := context.WithTimeout(ctx, 10*time.Second)
	ok := fresh(pre)
	cancel()
	if !ok {
		return errors.New("fresh SSH preflight failed or Linux flock unavailable")
	}
	defer func() {
		post, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if !fresh(post) {
			result = errors.Join(result, errors.New("fresh SSH postflight failed"))
			return
		}
		fmt.Println("fresh SSH before and after: passed")
	}()

	start, cancel := context.WithTimeout(ctx, 10*time.Second)
	control, err := client.OpenScript(start, dest, controlScript)
	cancel()
	if err != nil {
		return errors.New("independent SSH control could not start")
	}
	defer control.Close()
	reader := bufio.NewReader(control)
	defer func() {
		_ = control.CloseWrite()
		done := make(chan bool, 1)
		go func() {
			line, err := reader.ReadString('\n')
			done <- err == nil && line == "cleaned\n" && control.ExitStatus() == 0
		}()
		select {
		case ok := <-done:
			if ok {
				fmt.Println("independent control confirmed relay lock released, no sockets and private tree removed")
				return
			}
		case <-time.After(16 * time.Second):
		}
		result = errors.Join(result, errors.New("independent control did not confirm cleanup"))
	}()
	// Bound startup reads without shortening the lifetime of the control session.
	ready := make(chan [2]string, 1)
	go func() {
		arch, _ := reader.ReadString('\n')
		root, _ := reader.ReadString('\n')
		ready <- [2]string{strings.TrimSpace(arch), strings.TrimSpace(root)}
	}()
	var values [2]string
	select {
	case values = <-ready:
	case <-ctx.Done():
		control.Close()
		<-ready
		return errors.New("interrupted while starting control session")
	case <-time.After(10 * time.Second):
		control.Close()
		<-ready
		return errors.New("control readiness timed out")
	}
	arch := map[string]string{"aarch64": "arm64", "x86_64": "amd64"}[values[0]]
	root := values[1]
	if arch == "" || !rootPattern.MatchString(root) {
		return errors.New("unsupported fixture platform or invalid temporary root")
	}

	ctx, controlLost := context.WithCancel(ctx)
	defer controlLost()
	go func() {
		select {
		case <-control.Done():
			controlLost()
		case <-ctx.Done():
		}
	}()
	binary := filepath.Join(base, "relay")
	build, cancel := context.WithTimeout(ctx, 5*time.Minute)
	cmd := exec.CommandContext(build, "go", "build", "-tags", "fixture", "-trimpath", "-buildvcs=false",
		"-ldflags", "-X main.testRoot="+root, "-o", binary, "./cmd/lunar-relay")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	err = cmd.Run()
	cancel()
	if err != nil {
		return errors.New("fixture relay build failed")
	}
	file, err := os.Open(binary)
	if err != nil {
		return errors.New("cannot open built fixture")
	}
	defer file.Close()

	uploadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	upload := sshCommand(uploadCtx, "umask 077; cat > "+root+"/relay && chmod 700 "+root+"/relay")
	upload.Stdin = file
	err = upload.Run()
	cancel()
	if err != nil {
		return errors.New("fixture upload failed")
	}

	id := remote.Identity{Installation: "completion-qa", Machine: "fixture"}
	cold := time.Now()
	attach, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stream, err := client.Open(attach, dest, []string{root + "/relay", "attach",
		"--installation", id.Installation, "--machine", id.Machine, "--idle", "2s"})
	if err != nil {
		return errors.New("fixture attach failed")
	}
	conn, err := remote.Dial(attach, stream, remote.Config{Identity: id})
	if err != nil {
		return errors.New("fixture handshake failed")
	}
	defer conn.Close()
	fmt.Printf("Linux %s; cold SSH + fixture startup + relay handshake: %.2f ms\n", arch, millis(time.Since(cold)))
	err = serve(ctx, conn)
	if controlEnded(control) {
		return errors.Join(err, errors.New("independent SSH control ended during measurement"))
	}
	return err
}

func controlEnded(control *openssh.Stream) bool {
	select {
	case <-control.Done():
		return true
	default:
		return false
	}
}

func millis(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func serve(ctx context.Context, conn *remote.Conn) error {
	mux := http.NewServeMux()
	mux.Handle("GET /web/", http.StripPrefix("/web/", http.FileServer(http.Dir("cmd/lunar/web"))))
	mux.HandleFunc("POST /complete", func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		defer r.Body.Close()
		var input struct{ Prefix string }
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&input) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		dir, err := sshtarget.ParseDir(input.Prefix)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		suggester := remote.Suggester{Caller: conn}
		rel := dir.Rel
		if rel != "" && strings.HasSuffix(input.Prefix, "/") {
			rel += "/"
		}
		out, err := suggester.Suggest(r.Context(), started, remote.PathArgs{Base: string(dir.Base), Rel: rel})
		reply := struct {
			Names     []string `json:"names"`
			ElapsedMS float64  `json:"elapsedMS"`
			Dropped   bool     `json:"dropped"`
		}{out.Names, millis(time.Since(started)), errors.Is(err, remote.ErrTooLate)}
		if err != nil && !reply.Dropped {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply)
	})
	mux.HandleFunc("GET /missing", func(w http.ResponseWriter, r *http.Request) {
		check, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		_, err := remote.ValidateDir(check, conn, remote.PathArgs{Base: "~", Rel: "missing"})
		var missing *remote.PathError
		if !errors.As(err, &missing) || missing.State != remote.PathAbsent {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return errors.New("cannot listen on local QA bridge")
	}
	server := http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	defer server.Close()
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	fmt.Println("bridge http://" + listener.Addr().String())
	select {
	case <-ctx.Done():
		return nil
	case <-done:
		return errors.New("local QA bridge stopped unexpectedly")
	}
}
