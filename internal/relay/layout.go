// Package relay runs Lunar's relay on a Linux machine: one long-lived
// supervisor per profile installation and SSH machine record, which outlives
// the SSH connection that started it, and the attach path that joins an SSH
// session's stdin and stdout to it.
//
// The supervisor listens on a private Unix socket and holds a process lock in
// a private state directory, both named by a short key derived from the
// identity. It speaks the protocol of package remote on every connection.
// Attaching connects to the socket, starting the supervisor first when none
// is running, then copies bytes both ways; the handshake is between the
// controller and the supervisor. Nothing in this package runs a command a peer
// sends. See docs/SSH_RELAY_SUPERVISOR.md.
package relay

import (
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/apogeedev/lunar/internal/remote"
	"golang.org/x/sys/unix"
)

// KeyLen is the length of a relay's key.
const KeyLen = 16

// MaxHintLen is the longest sanitized profile hint kept, in bytes.
const MaxHintLen = 24

// keyDomain separates relay keys from any other hash of the same IDs. It
// changes only if the layout does.
const keyDomain = "lunar-relay-key/1"

// Key derives the short, stable name of the relay of id: 16 lowercase base32
// characters (80 bits) of a SHA-256 of the installation and machine IDs. It
// depends on nothing else, so renaming a profile or an SSH alias never starts
// a second relay; the state directory records the full identity, so a
// collision is refused rather than shared.
func Key(id remote.Identity) string {
	sum := sha256.Sum256([]byte(keyDomain + "\x00" + id.Installation + "\x00" + id.Machine))
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])
	return strings.ToLower(enc[:KeyLen])
}

// SanitizeHint turns a profile name into a readable hint: lowercase ASCII
// letters and digits, other runs of characters folded to one '-', trimmed, at
// most MaxHintLen bytes. It may be empty. A hint is display text only, for
// process listings and logs; it never names a path or decides which relay is
// reached.
func SanitizeHint(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
			if b.Len() >= MaxHintLen {
				break
			}
			continue
		}
		dash = true
	}
	return strings.TrimRight(b.String()[:min(b.Len(), MaxHintLen)], "-")
}

// Name is how the relay of key shows itself in a process listing: the key,
// after the hint when there is one.
func Name(key, hint string) string {
	if hint = SanitizeHint(hint); hint != "" {
		return hint + "-" + key
	}
	return key
}

// MaxSocketPath is the longest Unix socket path this system accepts, in bytes,
// leaving room for the terminating NUL (107 on Linux, 103 on macOS).
var MaxSocketPath = len(unix.RawSockaddrUnix{}.Path) - 1

// ErrPathTooLong means no socket path within the system's limit could be made.
var ErrPathTooLong = errors.New("relay socket path is longer than this system allows")

// Layout is where one relay keeps its state and sockets. Every directory in it
// belongs to the user and is open to nobody else.
//
//	<home>/.local/state/lunar-relay/          Root
//	  <key>/                                  Dir
//	    lock                                  Lock: held by the live supervisor
//	    identity.json                         Identity: installation and machine
//	    relay.log                             Log: the supervisor's output
//	    journal.db                            Journal: events and command outcomes
//	    runs/                                 Runs: the run store and its claims
//	    bdd/<run>/                            Bdd: the bdd command of each run
//	    relay.sock                            Socket, when short enough
//	    link.sock                             AttachSocket: attach metadata and relay protocol
//	    lunar-auth                            AgentSocket: remote tools
//	    bdd.sock                              BoardSocket: where that command asks
//	    tmux/                                 TmuxDir: the tmux namespace's state
//	      tmux.sock                           TmuxSocket, when short enough
//
// When a socket path would pass MaxSocketPath, all sockets move to
// <tmp>/lunar-relay-<uid>/<key>/ (SocketDir), a private directory of the user.
type Layout struct {
	Identity remote.Identity
	Key      string
	UID      int

	Root     string
	Dir      string
	Lock     string
	IDFile   string
	Log      string
	Journal  string
	Runs     string
	Bdd      string
	TmuxDir  string
	Fallback bool
	// SocketBase is the per-user directory holding SocketDir when sockets
	// fall back to tmp; empty otherwise.
	SocketBase   string
	SocketDir    string
	Socket       string
	AttachSocket string
	AgentSocket  string
	BoardSocket  string // shorter than Socket
	TmuxSocket   string
}

// StateRoot is the directory, under the home directory, that holds every
// relay's state on a machine.
func StateRoot(home string) string {
	return filepath.Join(home, ".local", "state", "lunar-relay")
}

// NewLayout places the relay of id for the user uid with home directory home.
// tmp is the system's temporary directory ("/tmp" in production), used only
// when home is too long for socket paths. Both must be absolute.
func NewLayout(id remote.Identity, home, tmp string, uid int) (Layout, error) {
	if err := remote.ValidID(id.Installation); err != nil {
		return Layout{}, fmt.Errorf("installation: %w", err)
	}
	if err := remote.ValidID(id.Machine); err != nil {
		return Layout{}, fmt.Errorf("machine: %w", err)
	}
	if !filepath.IsAbs(home) {
		return Layout{}, fmt.Errorf("home directory %q is not absolute", home)
	}
	if !filepath.IsAbs(tmp) {
		return Layout{}, fmt.Errorf("temporary directory %q is not absolute", tmp)
	}
	key := Key(id)
	l := Layout{Identity: id, Key: key, UID: uid, Root: StateRoot(filepath.Clean(home))}
	l.Dir = filepath.Join(l.Root, key)
	l.Lock = filepath.Join(l.Dir, "lock")
	l.IDFile = filepath.Join(l.Dir, "identity.json")
	l.Log = filepath.Join(l.Dir, "relay.log")
	l.Journal = filepath.Join(l.Dir, "journal.db")
	l.Runs = filepath.Join(l.Dir, "runs")
	l.Bdd = filepath.Join(l.Dir, "bdd")
	l.TmuxDir = filepath.Join(l.Dir, "tmux")
	l.SocketDir = l.Dir
	l.Socket = filepath.Join(l.Dir, "relay.sock")
	l.TmuxSocket = filepath.Join(l.TmuxDir, "tmux.sock")
	if len(l.Socket) > MaxSocketPath || len(l.TmuxSocket) > MaxSocketPath {
		l.Fallback = true
		l.SocketBase = filepath.Join(filepath.Clean(tmp), "lunar-relay-"+strconv.Itoa(uid))
		l.SocketDir = filepath.Join(l.SocketBase, key)
		l.Socket = filepath.Join(l.SocketDir, "relay.sock")
		l.TmuxSocket = filepath.Join(l.SocketDir, "tmux.sock")
		if len(l.Socket) > MaxSocketPath || len(l.TmuxSocket) > MaxSocketPath {
			return Layout{}, fmt.Errorf("%w: %s", ErrPathTooLong, l.TmuxSocket)
		}
	}
	l.BoardSocket = filepath.Join(l.SocketDir, "bdd.sock")
	l.AttachSocket = filepath.Join(l.SocketDir, "link.sock")
	l.AgentSocket = filepath.Join(l.SocketDir, agentSocketName)
	return l, nil
}
