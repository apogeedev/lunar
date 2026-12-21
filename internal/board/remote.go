package board

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Remote targets are directories on SSH machines that agents can be launched
// in. They are kept apart from local folders: their IDs are strings of their own
// types, so they can never be mistaken for a folder ID or DataFolder, and their
// paths are never looked at on this machine.
//
// What the board stores of them is safe to copy with a profile: the
// destination as the user typed it, display text and paths. Trust decisions,
// keys and other device-bound secrets, relay sessions, agent credentials and
// connection bookkeeping such as the last check time belong elsewhere, outside
// the databases that a profile transfer copies.

// Installation is the persistent identity of one data root, whether an app
// profile or a command line root. It names the root's relay and tmux namespace
// on every machine, so two roots never share one, even with the same SSH alias.
// It depends neither on the profile's name nor on where the root is, and a
// transferred copy gets a new one.
type Installation string

// MachineID is the stable identity of a remote machine within one board.
type MachineID string

// TargetID is the stable identity of a remote directory within one board.
type TargetID string

const (
	installationKey = "installation"
	// MaxDestination is the longest destination token accepted, in bytes.
	MaxDestination = 255
	// MaxRemotePath is the longest remote path accepted, in bytes.
	MaxRemotePath = 4096
	// MaxRemoteLabel is the longest display label accepted, in runes.
	MaxRemoteLabel = 80
)

var (
	ErrMachineNotFound = errors.New("remote machine is not registered")
	ErrTargetNotFound  = errors.New("remote directory is not registered")
	// ErrMachineExists means that the destination is registered under another ID.
	ErrMachineExists = errors.New("remote machine is already registered")
)

const remoteSchema = `CREATE TABLE IF NOT EXISTS remote_machines(
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	uid TEXT NOT NULL UNIQUE,
	destination TEXT NOT NULL UNIQUE,
	label TEXT NOT NULL DEFAULT '',
	removed INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS remote_targets(
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	uid TEXT NOT NULL UNIQUE,
	machine INTEGER NOT NULL REFERENCES remote_machines(id),
	path TEXT NOT NULL,
	original TEXT NOT NULL,
	label TEXT NOT NULL DEFAULT '',
	removed INTEGER NOT NULL DEFAULT 0,
	UNIQUE(machine, path)
);
INSERT OR IGNORE INTO settings(key, value) VALUES ('installation', 'i' || lower(hex(randomblob(16))))`

// RemoteMachine is a registered SSH machine. Its destination is the trimmed
// token given to ssh, such as an alias from the user's SSH configuration or
// user@host; it identifies the machine within the board. Label is display text
// only.
type RemoteMachine struct {
	ID          MachineID      `json:"id"`
	Destination string         `json:"destination"`
	Label       string         `json:"label"`
	Removed     bool           `json:"removed,omitempty"`
	Targets     []RemoteTarget `json:"targets"`
}

// RemoteTarget is a registered directory on a remote machine. Path is its
// canonical form, Original the text it was registered with.
type RemoteTarget struct {
	ID       TargetID  `json:"id"`
	Machine  MachineID `json:"machine"`
	Path     string    `json:"path"`
	Original string    `json:"original"`
	Label    string    `json:"label"`
	Removed  bool      `json:"removed,omitempty"`
}

// RemoteLaunch is what a remote launch starts with, as PrepareLaunch is for a
// local one: a snapshot of the target and the permission mode.
type RemoteLaunch struct {
	Installation Installation
	Machine      MachineID
	Destination  string
	// Identity names the machine and account that the user agreed to for the
	// destination, as deploy.Remote.ID does. The board does not know it: whoever
	// checks that agreement sets it.
	Identity       string
	Target         TargetID
	Label          string // the directory's display text, for the run's history
	Dir            string
	PermissionMode PermissionMode
	// BoardTrust is the user's trust in the machine that the run is started under,
	// for runs.RemoteTarget. The board does not know of it and leaves it empty.
	BoardTrust string
}

// newID returns prefix and 32 random hex digits.
func newID(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

// CanonicalDestination trims an SSH destination and checks that it has one of
// the forms ssh takes, [user@]host or ssh://[user@]host[:port], so that ssh
// takes it as one destination and never as an option. A destination carrying
// a password, such as ssh://user:secret@host or user:secret@host, is refused,
// as the destination is kept in the board and copied with a profile. Errors
// never repeat the input, which may hold a credential.
func CanonicalDestination(dest string) (string, error) {
	fail := func(why string) (string, error) {
		return "", fmt.Errorf("SSH destination %s: %w", why, ErrInvalid)
	}
	trimmed := strings.TrimSpace(dest)
	switch {
	case trimmed == "":
		return fail("is empty")
	case len(trimmed) > MaxDestination:
		return fail("is too long")
	case !utf8.ValidString(trimmed) || strings.ContainsFunc(trimmed, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }):
		return fail("must be one token")
	case strings.HasPrefix(trimmed, "-"):
		return fail("must not start with '-'")
	}
	rest, uri := strings.CutPrefix(trimmed, "ssh://")
	if uri && strings.HasSuffix(rest, "/") {
		rest = strings.TrimSuffix(rest, "/")
	}
	if i := strings.LastIndexByte(rest, '@'); i >= 0 {
		user := rest[:i]
		if strings.ContainsAny(user, ":@") {
			return fail("must not contain a password")
		}
		if !validSSHUser(user) {
			return fail("has an unsupported user name")
		}
		rest = rest[i+1:]
	}
	host := rest
	if uri {
		// OpenSSH takes no IPv6 address in the URI form, bracketed or not;
		// such an address is given in the plain form instead.
		if strings.HasPrefix(rest, "[") {
			return fail("has an unsupported host")
		}
		if h, port, ok := strings.Cut(rest, ":"); ok {
			host = h
			if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strings.HasPrefix(port, "+") {
				return fail("has an unsupported port")
			}
		}
	}
	if !validSSHHost(host) {
		return fail("has an unsupported host")
	}
	return trimmed, nil
}

// validSSHUser accepts portable user names.
func validSSHUser(user string) bool {
	if user == "" || strings.HasPrefix(user, "-") {
		return false
	}
	for _, r := range user {
		if !isASCIIAlnum(r) && !strings.ContainsRune("._-", r) {
			return false
		}
	}
	return true
}

// validSSHHost accepts a host name, an ssh_config alias, an IPv4 address or an
// IPv6 address, which the plain form takes without brackets.
func validSSHHost(host string) bool {
	if host == "" || strings.HasPrefix(host, "-") {
		return false
	}
	if strings.Contains(host, ":") {
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is6()
	}
	for _, r := range host {
		if !isASCIIAlnum(r) && !strings.ContainsRune("._-", r) {
			return false
		}
	}
	return true
}

func isASCIIAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// CanonicalRemotePath returns the canonical form of an absolute POSIX path on
// a remote machine, by its text alone: nothing on this machine is looked at.
// Parent components are refused, as removing them by text could name another
// directory than the remote machine would.
func CanonicalRemotePath(p string) (string, error) {
	fail := func() (string, error) { return "", fmt.Errorf("remote directory %q: %w", p, ErrInvalid) }
	if !strings.HasPrefix(p, "/") || len(p) > MaxRemotePath || !utf8.ValidString(p) {
		return fail()
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return fail()
		}
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return fail()
		}
	}
	return path.Clean(p), nil
}

func checkLabel(label string) (string, error) {
	label = strings.TrimSpace(label)
	if !utf8.ValidString(label) || utf8.RuneCountInString(label) > MaxRemoteLabel || strings.ContainsFunc(label, unicode.IsControl) {
		return "", fmt.Errorf("label %q: %w", label, ErrInvalid)
	}
	return label, nil
}

func (c catalog) installation(ctx context.Context) (Installation, error) {
	var id string
	if err := c.tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, installationKey).Scan(&id); err != nil {
		return "", fmt.Errorf("read installation: %w", err)
	}
	return Installation(id), nil
}

// Installation returns the persistent identity of this data root.
func (s *Store) Installation(ctx context.Context) (Installation, error) {
	var id Installation
	err := s.locked(ctx, func(c catalog) (err error) {
		id, err = c.installation(ctx)
		return err
	})
	return id, err
}

const machineColumns = `uid, destination, label, removed`

func scanMachine(row interface{ Scan(...any) error }) (RemoteMachine, error) {
	var m RemoteMachine
	err := row.Scan(&m.ID, &m.Destination, &m.Label, &m.Removed)
	if m.Label == "" {
		m.Label = m.Destination
	}
	return m, err
}

const targetColumns = `t.uid, m.uid, t.path, t.original, t.label, t.removed OR m.removed`

func scanTarget(row interface{ Scan(...any) error }) (RemoteTarget, error) {
	var t RemoteTarget
	err := row.Scan(&t.ID, &t.Machine, &t.Path, &t.Original, &t.Label, &t.Removed)
	if t.Label == "" {
		t.Label = path.Base(t.Path)
	}
	return t, err
}

// remoteMachines reads the machines, oldest first, with their targets. Removed
// ones are left out unless all is set.
func (c catalog) remoteMachines(ctx context.Context, all bool) ([]RemoteMachine, error) {
	rows, err := c.tx.QueryContext(ctx, `SELECT `+machineColumns+` FROM remote_machines
		WHERE ? OR NOT removed ORDER BY id`, all)
	if err != nil {
		return nil, fmt.Errorf("read remote machines: %w", err)
	}
	machines := []RemoteMachine{}
	index := map[MachineID]int{}
	for rows.Next() {
		m, err := scanMachine(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("read remote machines: %w", err)
		}
		m.Targets = []RemoteTarget{}
		index[m.ID] = len(machines)
		machines = append(machines, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("read remote machines: %w", err)
	}
	rows, err = c.tx.QueryContext(ctx, `SELECT `+targetColumns+` FROM remote_targets t
		JOIN remote_machines m ON m.id = t.machine WHERE ? OR NOT (t.removed OR m.removed) ORDER BY t.id`, all)
	if err != nil {
		return nil, fmt.Errorf("read remote directories: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		t, err := scanTarget(rows)
		if err != nil {
			return nil, fmt.Errorf("read remote directories: %w", err)
		}
		if i, ok := index[t.Machine]; ok {
			machines[i].Targets = append(machines[i].Targets, t)
		}
	}
	return machines, rows.Err()
}

// RemoteMachines lists the registered machines and their directories, oldest
// first. Removed ones are left out.
func (s *Store) RemoteMachines(ctx context.Context) ([]RemoteMachine, error) {
	var out []RemoteMachine
	err := s.locked(ctx, func(c catalog) (err error) {
		out, err = c.remoteMachines(ctx, false)
		return err
	})
	return out, err
}

// RemoteTarget returns a directory by its ID, removed or not, so that history
// can still name where a run took place.
func (s *Store) RemoteTarget(ctx context.Context, id TargetID) (RemoteTarget, RemoteMachine, error) {
	var t RemoteTarget
	var m RemoteMachine
	err := s.locked(ctx, func(c catalog) (err error) {
		t, m, err = c.remoteTarget(ctx, id)
		return err
	})
	return t, m, err
}

func (c catalog) remoteTarget(ctx context.Context, id TargetID) (RemoteTarget, RemoteMachine, error) {
	t, err := scanTarget(c.tx.QueryRowContext(ctx, `SELECT `+targetColumns+` FROM remote_targets t
		JOIN remote_machines m ON m.id = t.machine WHERE t.uid = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, RemoteMachine{}, fmt.Errorf("remote directory %q: %w", id, ErrTargetNotFound)
	}
	if err != nil {
		return t, RemoteMachine{}, err
	}
	m, err := scanMachine(c.tx.QueryRowContext(ctx, `SELECT `+machineColumns+` FROM remote_machines WHERE uid = ?`, t.Machine))
	return t, m, err
}

// NewMachineID returns an ID for a machine that is yet to be registered, so
// that a relay can be set up under it first. See AddRemoteMachine.
func NewMachineID() (MachineID, error) {
	id, err := newID("m")
	return MachineID(id), err
}

// MachineByDestination returns the machine registered with an SSH destination,
// removed or not and without its directories, or ErrMachineNotFound.
func (s *Store) MachineByDestination(ctx context.Context, destination string) (RemoteMachine, error) {
	dest, err := CanonicalDestination(destination)
	if err != nil {
		return RemoteMachine{}, err
	}
	var m RemoteMachine
	err = s.locked(ctx, func(c catalog) (err error) {
		m, err = scanMachine(c.tx.QueryRowContext(ctx, `SELECT `+machineColumns+` FROM remote_machines WHERE destination = ?`, dest))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMachineNotFound
		}
		return err
	})
	return m, err
}

// AddRemoteMachine registers a machine with an SSH destination under id, which
// NewMachineID gave, or returns a removed one of that ID to the list, without
// its directories. A destination registered under another ID is
// ErrMachineExists. Nothing is checked on either machine.
func (s *Store) AddRemoteMachine(ctx context.Context, id MachineID, destination string) error {
	dest, err := CanonicalDestination(destination)
	if err != nil {
		return err
	}
	if len(id) < 2 || id[0] != 'm' {
		return fmt.Errorf("remote machine %q: %w", id, ErrInvalid)
	}
	return s.locked(ctx, func(c catalog) error {
		var known MachineID
		err := c.tx.QueryRowContext(ctx, `SELECT uid FROM remote_machines WHERE destination = ?`, dest).Scan(&known)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = c.tx.ExecContext(ctx, `INSERT INTO remote_machines (uid, destination) VALUES (?, ?)`, id, dest)
			return err
		case err != nil:
			return err
		case known != id:
			return ErrMachineExists
		}
		_, err = c.tx.ExecContext(ctx, `UPDATE remote_machines SET removed = 0 WHERE uid = ?`, id)
		return err
	})
}

// AddRemoteTarget registers a directory on the machine with an SSH
// destination, registering the machine first if it is new. A destination is
// one machine however many directories it has, and a directory already
// registered on it is returned as it is. A removed machine or directory
// returns with the identity it had. Nothing is checked on either machine.
func (s *Store) AddRemoteTarget(ctx context.Context, destination, dir string) (RemoteTarget, error) {
	return s.AddRemoteTargetAs(ctx, destination, dir, dir)
}

// AddRemoteTargetAs is AddRemoteTarget for a directory that the user named as
// original, such as "~/work", and that the machine says is dir.
func (s *Store) AddRemoteTargetAs(ctx context.Context, destination, dir, original string) (RemoteTarget, error) {
	dest, err := CanonicalDestination(destination)
	if err != nil {
		return RemoteTarget{}, err
	}
	canonical, err := CanonicalRemotePath(dir)
	if err != nil {
		return RemoteTarget{}, err
	}
	var target RemoteTarget
	err = s.locked(ctx, func(c catalog) error {
		var machine int64
		var removed bool
		err := c.tx.QueryRowContext(ctx, `SELECT id, removed FROM remote_machines WHERE destination = ?`, dest).Scan(&machine, &removed)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			uid, err := newID("m")
			if err != nil {
				return err
			}
			if err := c.tx.QueryRowContext(ctx, `INSERT INTO remote_machines (uid, destination) VALUES (?, ?) RETURNING id`,
				uid, dest).Scan(&machine); err != nil {
				return err
			}
		case err != nil:
			return err
		case removed:
			if _, err := c.tx.ExecContext(ctx, `UPDATE remote_machines SET removed = 0 WHERE id = ?`, machine); err != nil {
				return err
			}
		}
		var uid string
		err = c.tx.QueryRowContext(ctx, `SELECT uid FROM remote_targets WHERE machine = ? AND path = ?`, machine, canonical).Scan(&uid)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if uid, err = newID("t"); err != nil {
				return err
			}
			if _, err := c.tx.ExecContext(ctx, `INSERT INTO remote_targets (uid, machine, path, original) VALUES (?, ?, ?, ?)`,
				uid, machine, canonical, original); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if _, err := c.tx.ExecContext(ctx, `UPDATE remote_targets SET removed = 0 WHERE uid = ?`, uid); err != nil {
				return err
			}
		}
		target, _, err = c.remoteTarget(ctx, TargetID(uid))
		return err
	})
	if err != nil {
		return RemoteTarget{}, err
	}
	return target, nil
}

// SetRemoteMachineLabel changes the display text of a machine; empty shows its
// destination. Its identity and directories are unchanged.
func (s *Store) SetRemoteMachineLabel(ctx context.Context, id MachineID, label string) error {
	label, err := checkLabel(label)
	if err != nil {
		return err
	}
	return s.locked(ctx, func(c catalog) error {
		result, err := c.tx.ExecContext(ctx, `UPDATE remote_machines SET label = ? WHERE uid = ?`, label, id)
		return affected(result, err, fmt.Errorf("remote machine %q: %w", id, ErrMachineNotFound))
	})
}

// SetRemoteTargetLabel changes the display text of a directory; empty shows
// the last component of its path. Its identity and path are unchanged.
func (s *Store) SetRemoteTargetLabel(ctx context.Context, id TargetID, label string) error {
	label, err := checkLabel(label)
	if err != nil {
		return err
	}
	return s.locked(ctx, func(c catalog) error {
		result, err := c.tx.ExecContext(ctx, `UPDATE remote_targets SET label = ? WHERE uid = ?`, label, id)
		return affected(result, err, fmt.Errorf("remote directory %q: %w", id, ErrTargetNotFound))
	})
}

func affected(result sql.Result, err, missing error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return missing
	}
	return nil
}

// RemoveRemoteTarget takes a directory off the list. Its record is kept, so
// that history can still name it, and it can no longer be launched in.
// Removing one already removed, or unknown, succeeds.
func (s *Store) RemoveRemoteTarget(ctx context.Context, id TargetID) error {
	return s.locked(ctx, func(c catalog) error {
		_, err := c.tx.ExecContext(ctx, `UPDATE remote_targets SET removed = 1 WHERE uid = ?`, id)
		return err
	})
}

// RemoveRemoteMachine takes a machine and all of its directories off the list,
// keeping their records as RemoveRemoteTarget does.
func (s *Store) RemoveRemoteMachine(ctx context.Context, id MachineID) error {
	return s.locked(ctx, func(c catalog) error {
		if _, err := c.tx.ExecContext(ctx, `UPDATE remote_targets SET removed = 1
			WHERE machine = (SELECT id FROM remote_machines WHERE uid = ?)`, id); err != nil {
			return err
		}
		_, err := c.tx.ExecContext(ctx, `UPDATE remote_machines SET removed = 1 WHERE uid = ?`, id)
		return err
	})
}

// PrepareRemoteLaunch snapshots a registered remote directory, the
// installation and the permission mode. A removed directory, or one of a
// removed machine, is refused with ErrTargetNotFound. Whether the directory
// exists is for the remote machine to say.
func (s *Store) PrepareRemoteLaunch(ctx context.Context, id TargetID) (RemoteLaunch, error) {
	var launch RemoteLaunch
	err := s.locked(ctx, func(c catalog) error {
		t, m, err := c.remoteTarget(ctx, id)
		if err != nil {
			return err
		}
		if t.Removed {
			return fmt.Errorf("remote directory %q: %w", id, ErrTargetNotFound)
		}
		if launch.Installation, err = c.installation(ctx); err != nil {
			return err
		}
		if launch.PermissionMode, err = c.permissionMode(ctx); err != nil {
			return err
		}
		launch.Machine, launch.Destination, launch.Target, launch.Label, launch.Dir = m.ID, m.Destination, t.ID, t.Label, t.Path
		return nil
	})
	if err != nil {
		return RemoteLaunch{}, err
	}
	return launch, nil
}
