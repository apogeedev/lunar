package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
	"golang.org/x/sys/unix"
)

func (c *session) readFile(ctx context.Context, call remote.Call) (remote.Reply, error) {
	var args remote.FileReadArgs
	if call.Operation != "" || call.Run == nil || remote.ValidID(call.Run.Run) != nil ||
		json.Unmarshal(call.Args, &args) != nil || remote.ValidID(args.Launch) != nil {
		return remote.Reply{}, fileError(remote.CodeInvalidArgs, "a run and its launch are required")
	}
	if *call.Run != refOf(call.Run.Run) {
		return remote.Reply{}, fileError(remote.CodeStaleGeneration, "this relay does not have that run generation")
	}
	if err := c.s.agents.ready(); err != nil {
		return remote.Reply{}, fileError(remote.CodeStorage, "the relay could not open its run store")
	}
	run, err := c.s.agents.runs.ByKey(ctx, call.Run.Run, args.Launch)
	if errors.Is(err, runs.ErrNotFound) || err == nil && run.ID != call.Run.Run {
		return remote.Reply{}, fileError(remote.CodeNotFound, "this relay does not have that launch")
	}
	if err != nil {
		return remote.Reply{}, fileError(remote.CodeStorage, "the relay could not look up the run")
	}
	select {
	case <-c.ready:
	case <-ctx.Done():
		return remote.Reply{}, ctx.Err()
	}

	result, err := readLinkedText(ctx, args.Target, run.Cwd, args.Roots)
	if err != nil {
		return remote.Reply{}, err
	}
	reply, err := marshalReply(result)
	// Leave space for the reply envelope, including the call ID.
	if len(reply.Result)+512 > c.conn.Limits().MaxFrame {
		return remote.Reply{}, fileError(remote.CodeFileTooLarge, "text exceeds the connection's reply limit")
	}
	return reply, err
}

func readLinkedText(ctx context.Context, target, cwd string, roots []string) (remote.FileText, error) {
	var result remote.FileText
	paths, err := fileopen.LinkPaths(target)
	if err != nil || len(target) > remote.MaxLinkBytes {
		return result, fileError(remote.CodeInvalidArgs, "invalid file link")
	}
	for _, candidate := range paths {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if path.IsAbs(candidate) != path.IsAbs(target) || unsafePath(candidate) {
			return result, fileError(remote.CodeFileNotAllowed, "unsafe file path")
		}
		display := path.Clean(candidate)
		root := cwd
		if path.IsAbs(candidate) {
			root = ""
			for _, allowed := range roots {
				if path.IsAbs(allowed) && path.Clean(allowed) == allowed && !unsafePath(allowed) &&
					(display == allowed || strings.HasPrefix(display, strings.TrimSuffix(allowed, "/")+"/")) && len(allowed) > len(root) {
					root = allowed
				}
			}
		} else if slices.Contains(roots, cwd) {
			display = path.Join(cwd, candidate)
		} else {
			root = ""
		}
		if root == "" || !path.IsAbs(root) || path.Clean(root) != root || unsafePath(root) {
			return result, fileError(remote.CodeFileNotAllowed, "file is outside the allowed working directories")
		}
		rel := candidate
		if path.IsAbs(candidate) {
			rel = strings.TrimPrefix(strings.TrimPrefix(display, root), "/")
			if rel == "" {
				rel = "."
			}
			// Preserve directory lookup semantics for a trailing slash or dot.
			if strings.HasSuffix(candidate, "/") || strings.HasSuffix(candidate, "/.") {
				rel += "/"
			}
		}
		content, err := readTextBeneath(root, rel)
		if err == nil {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			return remote.FileText{Path: display, Text: content}, nil
		}
		var refusal *remote.Error
		if !errors.As(err, &refusal) || refusal.Code != remote.CodeFileNotFound {
			return result, err
		}
	}
	return result, fileError(remote.CodeFileNotFound, "the file does not exist")
}

func unsafePath(p string) bool {
	return strings.HasPrefix(p, "//") || strings.Contains("/"+p+"/", "/../") ||
		strings.ContainsFunc(p, unicode.IsControl)
}

func openWorkingRoot(root string) (int, error) {
	return unix.Openat2(unix.AT_FDCWD, root, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
}

func openLinkedPath(dir int, rel string) (int, error) {
	return unix.Openat2(dir, rel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV,
	})
}

func readTextBeneath(root, rel string) (string, error) {
	dir, err := openWorkingRoot(root)
	if err != nil {
		return "", fileOpenError(err)
	}
	defer unix.Close(dir)
	// O_PATH pins the object without opening a device or waiting for a FIFO.
	// The kernel resolves any relative symlinks strictly beneath this directory.
	fd, err := openLinkedPath(dir, rel)
	if err != nil {
		return "", fileOpenError(err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return "", fileOpenError(err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return "", fileError(remote.CodeFileNotRegular, "only regular files can be read")
	}
	if st.Size > remote.MaxFileBytes {
		return "", fileError(remote.CodeFileTooLarge, "the file exceeds the text size limit")
	}
	// Open the pinned regular file even if the link path changed after lookup.
	f, err := os.OpenFile("/proc/self/fd/"+strconv.Itoa(fd), os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", fileError(remote.CodeFileInaccessible, "the file could not be opened for reading")
	}
	defer f.Close()
	// Check that the registered directory and the resolved file still name
	// the pinned objects when the read descriptor has been opened.
	if !sameLinkedPath(root, rel, dir, st) {
		return "", fileError(remote.CodeFileNotAllowed, "the working directory or file path changed")
	}
	data, err := io.ReadAll(io.LimitReader(f, remote.MaxFileBytes+1))
	if err != nil {
		return "", fileError(remote.CodeFileInaccessible, "the file could not be read")
	}
	if len(data) > remote.MaxFileBytes {
		return "", fileError(remote.CodeFileTooLarge, "the file exceeds the text size limit")
	}
	text := string(data)
	if !utf8.ValidString(text) || strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r'
	}) {
		return "", fileError(remote.CodeFileNotText, "the file is not plain UTF-8 text")
	}
	return text, nil
}

func sameLinkedPath(root, rel string, dir int, file unix.Stat_t) bool {
	current, err := openWorkingRoot(root)
	if err != nil {
		return false
	}
	defer unix.Close(current)
	var before, after unix.Stat_t
	if unix.Fstat(dir, &before) != nil || unix.Fstat(current, &after) != nil ||
		before.Dev != after.Dev || before.Ino != after.Ino {
		return false
	}
	fd, err := openLinkedPath(current, rel)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	return unix.Fstat(fd, &after) == nil && file.Dev == after.Dev && file.Ino == after.Ino
}

func fileOpenError(err error) error {
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
		return fileError(remote.CodeFileNotFound, "the file or its directory does not exist")
	case errors.Is(err, unix.EXDEV), errors.Is(err, unix.ELOOP), errors.Is(err, unix.EAGAIN):
		return fileError(remote.CodeFileNotAllowed, "the path could not be safely resolved within the working directory")
	case errors.Is(err, unix.ENOSYS):
		return fileError(remote.CodeFileUnsupported, "the Linux kernel does not support confined file reads")
	default:
		return fileError(remote.CodeFileInaccessible, "the path could not be opened")
	}
}

func fileError(code, message string) *remote.Error {
	return remote.Errorf(code, remote.NotApplied, "%s", message)
}
