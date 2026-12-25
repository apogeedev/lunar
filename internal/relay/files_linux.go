package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	if json.Unmarshal(call.Args, &args) != nil {
		return remote.Reply{}, fileError(remote.CodeInvalidArgs, "a run and its launch are required")
	}
	run, err := c.fileRun(ctx, call, args.Launch)
	if err != nil {
		return remote.Reply{}, err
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

func (c *session) fileRun(ctx context.Context, call remote.Call, launch string) (runs.Run, error) {
	if call.Operation != "" || call.Run == nil || remote.ValidID(call.Run.Run) != nil || remote.ValidID(launch) != nil {
		return runs.Run{}, fileError(remote.CodeInvalidArgs, "a run and its launch are required")
	}
	if *call.Run != refOf(call.Run.Run) {
		return runs.Run{}, fileError(remote.CodeStaleGeneration, "this relay does not have that run generation")
	}
	if err := c.s.agents.ready(); err != nil {
		return runs.Run{}, fileError(remote.CodeStorage, "the relay could not open its run store")
	}
	run, err := c.s.agents.runs.ByKey(ctx, call.Run.Run, launch)
	if errors.Is(err, runs.ErrNotFound) || err == nil && run.ID != call.Run.Run {
		return runs.Run{}, fileError(remote.CodeNotFound, "this relay does not have that launch")
	}
	if err != nil {
		return runs.Run{}, fileError(remote.CodeStorage, "the relay could not look up the run")
	}
	select {
	case <-c.ready:
	case <-ctx.Done():
		return runs.Run{}, ctx.Err()
	}
	return run, nil
}

func (c *session) downloadFile(ctx context.Context, call remote.Call) (remote.Reply, error) {
	var args remote.FileDownloadArgs
	if json.Unmarshal(call.Args, &args) != nil || args.Offset < 0 || args.Offset > 0 && args.Version == "" {
		return remote.Reply{}, fileError(remote.CodeInvalidArgs, "a valid offset and a version for nonzero offsets are required")
	}
	run, err := c.fileRun(ctx, call, args.Launch)
	if err != nil {
		return remote.Reply{}, err
	}
	paths, err := fileopen.LinkPaths(args.Target)
	if err != nil || len(args.Target) > remote.MaxLinkBytes {
		return remote.Reply{}, fileError(remote.CodeInvalidArgs, "invalid file link")
	}
	for _, candidate := range paths {
		if err := ctx.Err(); err != nil {
			return remote.Reply{}, err
		}
		if path.IsAbs(candidate) != path.IsAbs(args.Target) || strings.HasPrefix(candidate, "//") ||
			strings.ContainsFunc(candidate, unicode.IsControl) {
			return remote.Reply{}, fileError(remote.CodeFileNotAllowed, "unsafe file path")
		}
		if !path.IsAbs(candidate) {
			if !path.IsAbs(run.Cwd) || strings.ContainsFunc(run.Cwd, unicode.IsControl) {
				return remote.Reply{}, fileError(remote.CodeFileNotAllowed, "invalid run working directory")
			}
			// Let the kernel resolve symlinks and .. in order.
			candidate = strings.TrimSuffix(run.Cwd, "/") + "/" + candidate
		}
		reply, err := downloadChunk(candidate, args, c.conn.Limits().MaxFrame)
		var refusal *remote.Error
		if !errors.As(err, &refusal) || refusal.Code != remote.CodeFileNotFound {
			if err == nil {
				err = ctx.Err()
			}
			return reply, err
		}
	}
	return remote.Reply{}, fileError(remote.CodeFileNotFound, "the file does not exist")
}

func downloadChunk(candidate string, args remote.FileDownloadArgs, maxFrame int) (remote.Reply, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, candidate, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		switch {
		case errors.Is(err, unix.ELOOP), errors.Is(err, unix.EXDEV), errors.Is(err, unix.EAGAIN):
			return remote.Reply{}, fileError(remote.CodeFileNotAllowed, "the path could not be safely resolved")
		case errors.Is(err, unix.ENOSYS):
			return remote.Reply{}, fileError(remote.CodeFileUnsupported, "the Linux kernel does not support safe file downloads")
		default:
			return remote.Reply{}, fileOpenError(err)
		}
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	var fs unix.Statfs_t
	if err := unix.Fstat(fd, &st); err != nil {
		return remote.Reply{}, fileOpenError(err)
	}
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return remote.Reply{}, fileOpenError(err)
	}
	if fs.Type == unix.PROC_SUPER_MAGIC || fs.Type == unix.SYSFS_MAGIC {
		return remote.Reply{}, fileError(remote.CodeFileNotAllowed, "procfs and sysfs files cannot be downloaded")
	}
	version := downloadVersion(st)
	if st.Nlink == 0 || args.Version != "" && args.Version != version {
		return remote.Reply{}, fileError(remote.CodeFileChanged, "the file changed during download")
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return remote.Reply{}, fileError(remote.CodeFileNotRegular, "only regular files can be downloaded")
	}
	if st.Size > remote.MaxDownloadBytes {
		return remote.Reply{}, fileError(remote.CodeFileTooLarge, "the file exceeds the download size limit")
	}
	if args.Offset > st.Size {
		return remote.Reply{}, fileError(remote.CodeInvalidArgs, "the offset exceeds the file size")
	}
	procPath := "/proc/self/fd/" + strconv.Itoa(fd)
	resolved, err := os.Readlink(procPath)
	if err != nil {
		return remote.Reply{}, fileError(remote.CodeFileInaccessible, "the resolved path could not be read")
	}
	if !path.IsAbs(resolved) || !utf8.ValidString(resolved) || strings.ContainsFunc(resolved, unicode.IsControl) {
		return remote.Reply{}, fileError(remote.CodeFileNotAllowed, "unsafe resolved file path")
	}
	outside := true
	for _, root := range args.Roots {
		if path.IsAbs(root) && path.Clean(root) == root && !unsafePath(root) &&
			(resolved == root || strings.HasPrefix(resolved, strings.TrimSuffix(root, "/")+"/")) {
			outside = false
			break
		}
	}

	// Only open the pinned object for reading after checking its type and filesystem.
	f, err := os.OpenFile(procPath, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return remote.Reply{}, fileError(remote.CodeFileInaccessible, "the file could not be opened for reading")
	}
	defer f.Close()

	result := remote.FileDownload{Path: resolved, Size: st.Size, Version: version, Outside: outside}
	metadata, err := marshalReply(result)
	if err != nil {
		return remote.Reply{}, err
	}
	// Reserve space for the envelope as in file.read. Each group of four
	// base64 bytes encodes up to three raw bytes, including final padding.
	budget := maxFrame - 512 - len(metadata.Result)
	if budget < 0 {
		return remote.Reply{}, fileError(remote.CodeFileTooLarge, "file metadata exceeds the connection's reply limit")
	}
	var readErr error
	if !args.Inspect && args.Offset < st.Size {
		rawBudget := (budget - len(`,"data":""`)) / 4 * 3
		if rawBudget <= 0 {
			return remote.Reply{}, fileError(remote.CodeFileTooLarge, "file data exceeds the connection's reply limit")
		}
		result.Data = make([]byte, min(int(st.Size-args.Offset), remote.MaxDownloadChunkBytes, rawBudget))
		_, readErr = f.ReadAt(result.Data, args.Offset)
	}
	if err := unix.Fstat(fd, &st); err != nil {
		return remote.Reply{}, fileOpenError(err)
	}
	if downloadVersion(st) != version {
		return remote.Reply{}, fileError(remote.CodeFileChanged, "the file changed during download")
	}
	if readErr != nil {
		return remote.Reply{}, fileError(remote.CodeFileInaccessible, "the file could not be read")
	}
	if len(result.Data) == 0 {
		return metadata, nil
	}
	return marshalReply(result)
}

func downloadVersion(st unix.Stat_t) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x-%x-%x", st.Dev, st.Ino, st.Size,
		st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec)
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
