package relay

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
	"golang.org/x/sys/unix"
)

func TestFileDownload(t *testing.T) {
	l, work := agentLayout(t)
	s, _ := agentRelay(t, l, Options{})
	ctx := t.Context()
	launch := launchCall(t, "op-download", "run-download", work, "fixture:stay")
	reply, err := s.agents.launch(ctx, launch)
	ok(t, reply, err)

	dial := func(t *testing.T, limit int) *remote.Conn {
		t.Helper()
		socket, err := dialSupervisor(l.Socket, os.Getuid())
		must(t, err)
		conn, err := remote.Dial(ctx, socket, remote.Config{
			Identity: l.Identity,
			Limits:   remote.Limits{MaxFrame: limit},
		})
		must(t, err)
		t.Cleanup(func() { conn.Close() })
		for _, capability := range []string{remote.CapabilityFileRead, remote.CapabilityFileDownload} {
			if !conn.Peer().Has(capability) {
				t.Fatalf("missing capability %s", capability)
			}
		}
		return conn
	}
	conn := dial(t, remote.DefaultMaxFrame)
	call := func(t *testing.T, conn *remote.Conn, args remote.FileDownloadArgs, ref remote.RunRef) (remote.FileDownload, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		must(t, err)
		reply, err := conn.Call(t.Context(), remote.Call{Op: remote.OpFileDownload, Run: &ref, Args: raw})
		var result remote.FileDownload
		if err == nil {
			must(t, json.Unmarshal(reply.Result, &result))
		}
		return result, err
	}
	argsFor := func(target string) remote.FileDownloadArgs {
		return remote.FileDownloadArgs{Target: target, Roots: []string{work}, Launch: launch.Operation}
	}
	ref := *launch.Run
	binary := bytes.Repeat([]byte{0, 0xff, 0xc0, 'a'}, remote.MaxDownloadChunkBytes/2+1)
	for _, tc := range []struct {
		name  string
		data  []byte
		limit int
	}{
		{"empty", nil, remote.DefaultMaxFrame},
		{"exact", binary[:2*remote.MaxDownloadChunkBytes], remote.DefaultMaxFrame},
		{"binary", binary, remote.DefaultMaxFrame},
		{"small-frame", binary[:96<<10], remote.MinFrameLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunkConn := conn
			if tc.limit != remote.DefaultMaxFrame {
				chunkConn = dial(t, tc.limit)
			}
			path := filepath.Join(work, tc.name)
			must(t, os.WriteFile(path, tc.data, 0o600))
			args := argsFor(tc.name)
			var data []byte
			for {
				got, err := call(t, chunkConn, args, ref)
				must(t, err)
				if got.Path != path || got.Size != int64(len(tc.data)) || got.Version == "" || got.Outside {
					t.Fatalf("unexpected metadata for %q: path=%q size=%d version=%q outside=%t", tc.name, got.Path, got.Size, got.Version, got.Outside)
				}
				if args.Version != "" && args.Version != got.Version {
					t.Fatal("version changed during download of a stable file")
				}
				if len(got.Data) > remote.MaxDownloadChunkBytes || tc.limit == remote.DefaultMaxFrame &&
					int64(len(got.Data)) != min(got.Size-args.Offset, remote.MaxDownloadChunkBytes) {
					t.Fatalf("unexpected chunk size %d at offset %d", len(got.Data), args.Offset)
				}
				data = append(data, got.Data...)
				args.Offset += int64(len(got.Data))
				if args.Offset == got.Size {
					break
				}
				if len(got.Data) == 0 || args.Offset > got.Size {
					t.Fatalf("invalid chunk size %d at offset %d", len(got.Data), args.Offset)
				}
				args.Version = got.Version
			}
			if !bytes.Equal(data, tc.data) {
				t.Fatal("download bytes differ")
			}
		})
	}

	const name = "a b.wav"
	inside := filepath.Join(work, name)
	outside := filepath.Join(t.TempDir(), name)
	must(t, os.WriteFile(inside, []byte("inside"), 0o600))
	must(t, os.WriteFile(inside+":42", []byte("literal"), 0o600))
	must(t, os.WriteFile(outside, []byte("outside"), 0o600))
	must(t, os.Symlink(outside, filepath.Join(work, "external")))
	// Resolving .. after the symlink must reach the external directory's parent.
	must(t, os.Symlink(filepath.Dir(outside), filepath.Join(work, "external-dir")))
	for _, tc := range []struct {
		link, resolved, data string
		outside              bool
	}{
		{"./" + name + ":2:1", inside, "inside", false},
		{"a%20b.wav#L2C1", inside, "inside", false},
		{name + ":42", inside + ":42", "literal", false},
		{outside, outside, "outside", true},
		{"external", outside, "outside", true},
		{"external-dir/../" + filepath.Base(filepath.Dir(outside)) + "/" + name, outside, "outside", true},
	} {
		args := argsFor(tc.link)
		got, err := call(t, conn, args, ref)
		must(t, err)
		if got.Path != tc.resolved || got.Outside != tc.outside || string(got.Data) != tc.data {
			t.Fatalf("download of %q returned %+v", tc.link, got)
		}
		args.Inspect = true
		metadata, err := call(t, conn, args, ref)
		must(t, err)
		if metadata.Path != got.Path || metadata.Outside != got.Outside || metadata.Size != got.Size ||
			metadata.Version != got.Version || metadata.Data != nil {
			t.Fatalf("inspect of %q returned %+v", tc.link, metadata)
		}
	}

	mutable := filepath.Join(work, "mutable")
	must(t, os.WriteFile(mutable, binary, 0o600))
	for _, replace := range []bool{false, true} {
		args := argsFor("mutable")
		chunk, err := call(t, conn, args, ref)
		must(t, err)
		args.Offset, args.Version = int64(len(chunk.Data)), chunk.Version
		if replace {
			must(t, os.WriteFile(mutable+".next", binary, 0o600))
			must(t, os.Rename(mutable+".next", mutable))
		} else {
			// Change the contents without changing size, and restore mtime.
			st, err := os.Stat(mutable)
			must(t, err)
			f, err := os.OpenFile(mutable, os.O_WRONLY, 0)
			must(t, err)
			_, err = f.WriteAt([]byte("changed"), 0)
			must(t, err)
			must(t, f.Close())
			must(t, os.Chtimes(mutable, time.Now(), st.ModTime()))
		}
		_, err = call(t, conn, args, ref)
		refused(t, err, remote.CodeFileChanged, remote.NotApplied)
	}

	must(t, unix.Mkfifo(filepath.Join(work, "pipe"), 0o600))
	must(t, os.WriteFile(filepath.Join(work, "private"), nil, 0))
	must(t, os.WriteFile(filepath.Join(work, "large"), nil, 0o600))
	must(t, os.Truncate(filepath.Join(work, "large"), remote.MaxDownloadBytes+1))
	must(t, os.WriteFile(filepath.Join(work, "control\n"), nil, 0o600))
	must(t, os.Symlink("control\n", filepath.Join(work, "control")))
	for _, tc := range []struct{ target, code string }{
		{".", remote.CodeFileNotRegular},
		{"pipe", remote.CodeFileNotRegular},
		{"missing", remote.CodeFileNotFound},
		{"large", remote.CodeFileTooLarge},
		{"control", remote.CodeFileNotAllowed},
		{"/proc/self/status", remote.CodeFileNotAllowed},
		{"/proc/self/exe", remote.CodeFileNotAllowed},
		{"/sys/kernel/uevent_seqnum", remote.CodeFileNotAllowed},
	} {
		_, err := call(t, conn, argsFor(tc.target), ref)
		refused(t, err, tc.code, remote.NotApplied)
	}
	if os.Geteuid() != 0 {
		_, err := call(t, conn, argsFor("private"), ref)
		refused(t, err, remote.CodeFileInaccessible, remote.NotApplied)
	}
	args := argsFor(name)
	args.Launch = "wrong-launch"
	_, err = call(t, conn, args, ref)
	refused(t, err, remote.CodeNotFound, remote.NotApplied)
	stale := ref
	stale.Generation++
	_, err = call(t, conn, argsFor(name), stale)
	refused(t, err, remote.CodeStaleGeneration, remote.NotApplied)
	args = argsFor(name)
	args.Offset = 1
	_, err = call(t, conn, args, ref)
	refused(t, err, remote.CodeInvalidArgs, remote.NotApplied)
}
